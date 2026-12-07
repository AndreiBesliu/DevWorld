package health

import (
	"testing"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
)

func TestComponents_SnapshotSortedAndSinceOnStateChange(t *testing.T) {
	now := t0
	c := NewComponents(func() time.Time { return now })
	c.Set("config", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	c.Set("audit", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	now = now.Add(time.Minute)
	c.Set("audit", hubv1.ComponentState_COMPONENT_STATE_OK, "still ok") // same state: since stays
	now = now.Add(time.Minute)
	c.Set("config", hubv1.ComponentState_COMPONENT_STATE_DEGRADED, "x") // new state: since moves

	snap := c.Snapshot()
	if len(snap) != 2 || snap[0].GetComponent() != "audit" || snap[1].GetComponent() != "config" {
		t.Fatalf("Snapshot = %v; want audit, config", snap)
	}
	if got := snap[0].GetSince().AsTime(); !got.Equal(t0) || snap[0].GetDetail() != "still ok" {
		t.Errorf("audit since %v detail %q; want %v and the new detail", got, snap[0].GetDetail(), t0)
	}
	if got := snap[1].GetSince().AsTime(); !got.Equal(t0.Add(2*time.Minute)) || snap[1].GetState() != hubv1.ComponentState_COMPONENT_STATE_DEGRADED {
		t.Errorf("config = %v; want DEGRADED since t0+2m", snap[1])
	}
	// The snapshot is a copy.
	snap[0].Detail = "changed"
	if c.Snapshot()[0].GetDetail() != "still ok" {
		t.Error("changing a snapshot changed the set")
	}
}
