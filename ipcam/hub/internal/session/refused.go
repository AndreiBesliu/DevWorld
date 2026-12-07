package session

import (
	"context"
	"net/netip"
	"sync"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
)

// The refused-session audit (P5, §7.2): each refused Hello, or call before
// Hello, is a "session.refused" row with its reason, never a key or a
// signature. At most refusedPerMinute rows a minute come from one remote
// address (an IPv6 address counts by its /64); the rest are counted in a
// summary row when its minute is over, or in its next row if that comes
// first. The address itself is never written.
const (
	refusedPerMinute = 10
	refusedWindow    = time.Minute
	// refusedSuppressed is the reason of a summary row.
	refusedSuppressed = "suppressed"
)

// refusals are the refusals of the current minute, by remote address.
type refusals struct {
	mu sync.Mutex
	by map[string]*refusalWindow
	// after schedules f after d and returns its stop; time.AfterFunc's
	// when nil (tests set it).
	after func(d time.Duration, f func()) (stop func() bool)
}

type refusalWindow struct {
	start      time.Time
	rows       int
	suppressed int64
	// stop cancels the summary scheduled when the window's first refusal
	// was suppressed.
	stop func() bool
}

// refusalKey is the key of addr's refusals: an IPv6 address's /64, so
// that one client cannot dodge the limit by its interface identifiers.
func refusalKey(addr string) string {
	a, err := netip.ParseAddr(addr)
	if err != nil || !a.Is6() || a.Is4In6() {
		return addr
	}
	p, err := a.Prefix(64)
	if err != nil {
		return addr
	}
	return p.String()
}

// summary is the summary row of w, if it suppressed any; its timer stops.
func (w *refusalWindow) summary() *hubv1.SessionRefused {
	if w.stop != nil {
		w.stop()
	}
	if w.suppressed == 0 {
		return nil
	}
	return &hubv1.SessionRefused{Reason: refusedSuppressed, Suppressed: w.suppressed}
}

// refused audits a refusal of s for reason.
func (m *Manager) refused(s *Session, reason string) {
	if m.o.Audit == nil {
		return
	}
	m.refusedFrom(s.remoteHost(), reason)
}

// refusedFrom is refused for a refusal from addr.
func (m *Manager) refusedFrom(addr, reason string) {
	addr = refusalKey(addr)
	now := m.o.Now()
	var rows []*hubv1.SessionRefused
	m.ref.mu.Lock()
	if m.ref.by == nil {
		m.ref.by = map[string]*refusalWindow{}
	}
	for a, w := range m.ref.by {
		if a != addr && now.Sub(w.start) >= refusedWindow {
			if r := w.summary(); r != nil {
				rows = append(rows, r)
			}
			delete(m.ref.by, a)
		}
	}
	w := m.ref.by[addr]
	switch {
	case w == nil || now.Sub(w.start) >= refusedWindow:
		var carried int64
		if w != nil {
			w.summary() // its timer stops: the new row carries the count
			carried = w.suppressed
		}
		m.ref.by[addr] = &refusalWindow{start: now, rows: 1}
		rows = append(rows, &hubv1.SessionRefused{Reason: reason, Suppressed: carried})
	case w.rows < refusedPerMinute:
		w.rows++
		rows = append(rows, &hubv1.SessionRefused{Reason: reason})
	default:
		w.suppressed++
		if w.suppressed == 1 {
			after := m.ref.after
			if after == nil {
				after = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
			}
			w.stop = after(refusedWindow-now.Sub(w.start), func() { m.refusedWindowEnded(addr, w) })
		}
	}
	m.ref.mu.Unlock()
	m.writeRefused(now, rows)
}

// refusedWindowEnded writes the summary of addr's window w when its minute
// is over, if w is still addr's window.
func (m *Manager) refusedWindowEnded(addr string, w *refusalWindow) {
	m.ref.mu.Lock()
	if m.ref.by[addr] != w {
		m.ref.mu.Unlock()
		return
	}
	delete(m.ref.by, addr)
	w.stop = nil
	r := w.summary()
	m.ref.mu.Unlock()
	if r != nil {
		m.writeRefused(m.o.Now(), []*hubv1.SessionRefused{r})
	}
}

// flushRefused writes the summary rows of every address with suppressed
// refusals, at shutdown.
func (m *Manager) flushRefused() {
	if m.o.Audit == nil {
		return
	}
	var rows []*hubv1.SessionRefused
	m.ref.mu.Lock()
	for a, w := range m.ref.by {
		if r := w.summary(); r != nil {
			rows = append(rows, r)
		}
		delete(m.ref.by, a)
	}
	m.ref.mu.Unlock()
	m.writeRefused(m.o.Now(), rows)
}

func (m *Manager) writeRefused(now time.Time, rows []*hubv1.SessionRefused) {
	for _, r := range rows {
		e := audit.Event{AtMs: now.UnixMilli(), Action: "session.refused", Details: r}
		if err := m.o.Audit(context.Background(), e); err != nil {
			m.o.Log.Warn("audit of a refused session failed", "error", err.Error())
		}
	}
}

// remoteHost is the session's remote ICE address, the key of its
// refusals; "" when it is not known.
func (s *Session) remoteHost() string {
	if s.pc == nil {
		return ""
	}
	sctp := s.pc.SCTP()
	if sctp == nil {
		return ""
	}
	pair, err := sctp.Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Remote == nil {
		return ""
	}
	return pair.Remote.Address
}
