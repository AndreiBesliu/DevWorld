package health

import (
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
)

// Components holds the state of each of the hub's components (§13.1), as
// HubService.GetHubInfo reports it. It is safe for concurrent use.
type Components struct {
	mu   sync.Mutex
	now  func() time.Time
	byID map[string]*hubv1.ComponentHealth
}

// NewComponents returns an empty set whose since times come from now.
func NewComponents(now func() time.Time) *Components {
	return &Components{now: now, byID: map[string]*hubv1.ComponentHealth{}}
}

// Set records component's state and detail. Its since time moves only when
// the state changes, so a new detail in the same state keeps it.
func (c *Components) Set(component string, state hubv1.ComponentState, detail string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.byID[component]
	if ok && cur.GetState() == state {
		cur.Detail = detail
		return
	}
	c.byID[component] = &hubv1.ComponentHealth{Component: component, State: state, Detail: detail, Since: timestamppb.New(c.now())}
}

// Snapshot returns a copy of every component's state, sorted by name.
func (c *Components) Snapshot() []*hubv1.ComponentHealth {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*hubv1.ComponentHealth, 0, len(c.byID))
	for _, h := range c.byID {
		out = append(out, &hubv1.ComponentHealth{Component: h.GetComponent(), State: h.GetState(), Detail: h.GetDetail(),
			Since: timestamppb.New(h.GetSince().AsTime())})
	}
	slices.SortFunc(out, func(a, b *hubv1.ComponentHealth) int { return strings.Compare(a.GetComponent(), b.GetComponent()) })
	return out
}
