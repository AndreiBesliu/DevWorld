package session

import (
	"context"
	"sync"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
)

// The refused-session audit (P5, §7.2): each refused Hello, or call before
// Hello, is a "session.refused" row with its reason, never a key or a
// signature. At most refusedPerMinute rows a minute come from one remote
// address; the rest are counted in the next row of that address, or in a
// summary row once its minute is over. The address itself is never
// written.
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
}

type refusalWindow struct {
	start      time.Time
	rows       int
	suppressed int64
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
	now := m.o.Now()
	var rows []*hubv1.SessionRefused
	m.ref.mu.Lock()
	if m.ref.by == nil {
		m.ref.by = map[string]*refusalWindow{}
	}
	for a, w := range m.ref.by {
		if a != addr && now.Sub(w.start) >= refusedWindow {
			if w.suppressed > 0 {
				rows = append(rows, &hubv1.SessionRefused{Reason: refusedSuppressed, Suppressed: w.suppressed})
			}
			delete(m.ref.by, a)
		}
	}
	w := m.ref.by[addr]
	switch {
	case w == nil || now.Sub(w.start) >= refusedWindow:
		var carried int64
		if w != nil {
			carried = w.suppressed
		}
		m.ref.by[addr] = &refusalWindow{start: now, rows: 1}
		rows = append(rows, &hubv1.SessionRefused{Reason: reason, Suppressed: carried})
	case w.rows < refusedPerMinute:
		w.rows++
		rows = append(rows, &hubv1.SessionRefused{Reason: reason})
	default:
		w.suppressed++
	}
	m.ref.mu.Unlock()
	m.writeRefused(now, rows)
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
		if w.suppressed > 0 {
			rows = append(rows, &hubv1.SessionRefused{Reason: refusedSuppressed, Suppressed: w.suppressed})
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
