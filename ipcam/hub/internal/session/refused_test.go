package session

import (
	"context"
	"sync"
	"testing"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
)

// TestSession_RefusedAuditRateLimited: one address gets at most 10 rows a
// minute; the refusals left out are counted in its next row, or in a
// summary row once another address is refused after its minute, or at
// shutdown.
func TestSession_RefusedAuditRateLimited(t *testing.T) {
	m := newManager(t, &gateway{}, "")
	var mu sync.Mutex
	var rows []*hubv1.SessionRefused
	m.o.Audit = func(_ context.Context, e audit.Event) error {
		mu.Lock()
		defer mu.Unlock()
		if e.Action != "session.refused" || e.DeviceID != "" {
			t.Errorf("event %+v", e)
		}
		rows = append(rows, e.Details.(*hubv1.SessionRefused)) //nolint:forcetypeassert // the test's
		return nil
	}
	now := time.Unix(1_796_000_000, 0)
	m.o.Now = func() time.Time { return now }
	count := func() (n int, suppressed int64) {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range rows {
			n++
			suppressed += r.GetSuppressed()
		}
		return n, suppressed
	}
	for range 25 {
		m.refusedFrom("a", "bad_signature")
	}
	m.refusedFrom("b", "not_trusted")
	if n, sup := count(); n != 11 || sup != 0 {
		t.Fatalf("%d rows, %d suppressed; want 11, 0", n, sup)
	}
	now = now.Add(61 * time.Second)
	m.refusedFrom("a", "bad_signature")
	if n, sup := count(); n != 12 || sup != 15 || rows[11].GetReason() != "bad_signature" {
		t.Fatalf("%d rows, %d suppressed; want 12, 15", n, sup)
	}
	for range 12 {
		m.refusedFrom("a", "call_before_hello")
	}
	if n, sup := count(); n != 21 || sup != 15 {
		t.Fatalf("%d rows, %d suppressed; want 21, 15", n, sup)
	}
	now = now.Add(61 * time.Second)
	m.refusedFrom("b", "not_trusted") // a's minute is over: its summary
	if n, sup := count(); n != 23 || sup != 18 || rows[21].GetReason() != refusedSuppressed {
		t.Fatalf("%d rows, %d suppressed; want 23, 18", n, sup)
	}
	for range 13 {
		m.refusedFrom("b", "not_trusted")
	}
	m.Shutdown()
	if n, sup := count(); n != 33 || sup != 22 {
		t.Fatalf("after shutdown: %d rows, %d suppressed; want 33, 22", n, sup)
	}
}
