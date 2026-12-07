package recording

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/events"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
)

// minute is one minute of §8.2's event timings in these tests.
const minute = 200 * time.Millisecond

const motionTopic = "tns1:RuleEngine/CellMotionDetector/Motion"

type healthLog struct {
	mu    sync.Mutex
	state map[string]hubv1.ComponentState
}

func (h *healthLog) set(c string, s hubv1.ComponentState, _ string) {
	h.mu.Lock()
	h.state[c] = s
	h.mu.Unlock()
}

func (h *healthLog) get(c string) hubv1.ComponentState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state[c]
}

// eventEnv is a manager with a MOTION camera on the ONVIF simulator.
type eventEnv struct {
	m      *Manager
	rec    *fakeRecorder
	db     *catalog.DB
	sim    *onviftest.Sim
	health *healthLog
}

func newEventEnv(t *testing.T, cfg onviftest.Config) *eventEnv {
	t.Helper()
	m, rec, lv, db := newTestManager(t)
	cfg.User, cfg.Pass = "u", "p"
	sim := onviftest.New(cfg)
	t.Cleanup(sim.Close)
	addCamera(t, db, cam1, catalog.ModeMotion)
	lv.set(cam1, "live")
	ref := onvif.CameraRef{ID: cam1, XAddr: sim.XAddr(), User: "u", Pass: "p"}
	h := &healthLog{state: map[string]hubv1.ComponentState{}}
	opts := events.Options{Term: 10 * minute, RenewAt: 8 * minute, UnhealthyAfter: minute, LostAfter: 5 * minute, AuthPause: minute}
	m.d.EventSources = func(context.Context) ([]onvif.CameraRef, error) { return []onvif.CameraRef{ref}, nil }
	m.d.EventOptions = opts
	m.d.Subscribe = func(ctx context.Context, cam onvif.CameraRef) (events.Subscription, error) {
		return events.Subscribe(ctx, cam, opts)
	}
	m.d.Health = h.set
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		close(rec.closed)
		<-done
	})
	e := &eventEnv{m: m, rec: rec, db: db, sim: sim, health: h}
	waitFor(t, 5*time.Second, "the subscription", func() bool { return m.EventsOK(cam1) && sim.Subscriptions() == 1 })
	return e
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *eventEnv) events(t *testing.T) []catalog.Event {
	t.Helper()
	evs, err := e.db.Events(t.Context(), cam1)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// TestEvents_RowsAndClamp: a motion event of a camera whose clock is 300 s
// off starts within 10 s of its receipt, and ends when motion stops.
func TestEvents_RowsAndClamp(t *testing.T) {
	e := newEventEnv(t, onviftest.Config{ClockSkew: 300 * time.Second})
	before := time.Now().UnixMilli()
	e.sim.Emit(motionTopic, true)
	waitFor(t, 5*time.Second, "the event row", func() bool { return len(e.events(t)) == 1 })
	after := time.Now().UnixMilli()
	ev := e.events(t)[0]
	if ev.StartMs < before-10_000 || ev.StartMs > after || ev.Source != "onvif" || ev.Kind != "motion" || ev.EndMs != 0 {
		t.Fatalf("event %+v; want a start in [%d, %d]", ev, before-10_000, after)
	}
	e.sim.Emit("tns1:Device/Trigger/DigitalInput", false)
	e.sim.Emit(motionTopic, false)
	waitFor(t, 5*time.Second, "the event's end", func() bool { return e.events(t)[0].EndMs != 0 })
}

// TestEvents_MergeWithinPostRoll: motion again within the post-roll is the
// same event.
func TestEvents_MergeWithinPostRoll(t *testing.T) {
	e := newEventEnv(t, onviftest.Config{})
	e.sim.Emit(motionTopic, true)
	e.sim.Emit(motionTopic, false)
	waitFor(t, 5*time.Second, "the first event's end", func() bool { evs := e.events(t); return len(evs) == 1 && evs[0].EndMs != 0 })
	e.sim.Emit(motionTopic, true)
	waitFor(t, 5*time.Second, "the event open again", func() bool { evs := e.events(t); return len(evs) == 1 && evs[0].EndMs == 0 })
}

// TestEvents_UnhealthyIn60s: a camera that stops answering makes its events
// not OK within the unhealthy delay, its health DEGRADED (HUB-11), and OK
// again once it answers.
func TestEvents_UnhealthyIn60s(t *testing.T) {
	e := newEventEnv(t, onviftest.Config{})
	comp := "events/" + cam1
	if s := e.health.get(comp); s != hubv1.ComponentState_COMPONENT_STATE_OK {
		t.Fatalf("health %v; want OK", s)
	}
	e.sim.SetSilent(true)
	start := time.Now()
	waitFor(t, 4*minute, "events not OK", func() bool { return !e.m.EventsOK(cam1) })
	if d := time.Since(start); d > minute+minute/2 {
		t.Fatalf("events not OK after %v; want within %v", d, minute)
	}
	if s := e.health.get(comp); s != hubv1.ComponentState_COMPONENT_STATE_DEGRADED {
		t.Fatalf("health %v; want DEGRADED", s)
	}
	e.sim.SetSilent(false)
	waitFor(t, 4*minute, "events OK again", func() bool { return e.m.EventsOK(cam1) })
}

// TestEvents_LostKeepsSegments: events lost for the lost delay mark the
// segments from the last success on as motion_fallback and raise the
// events_lost alert; once healthy the marking stops and the alert clears
// (FLW-16).
func TestEvents_LostKeepsSegments(t *testing.T) {
	e := newEventEnv(t, onviftest.Config{})
	ctx := t.Context()
	e.sim.SetSilent(true)
	silentAt := time.Now().UnixMilli()
	// A segment that closed during the outage, before the loss is known.
	seg := func(name string, startMs, endMs int64) {
		t.Helper()
		if err := e.db.PutSegment(ctx, catalog.Segment{Cam: cam1, Profile: "main", Path: name, StartMs: startMs, EndMs: endMs, Bytes: 1, State: catalog.StateComplete}); err != nil {
			t.Fatal(err)
		}
	}
	seg("old", silentAt-60_000, silentAt-30_000)
	seg("during", silentAt-1000, silentAt+500)
	waitFor(t, 20*minute, "the events_lost alert", func() bool {
		open, err := e.db.OpenAlert(ctx, AlertEventsLost, cam1)
		return err == nil && open
	})
	if s := e.health.get("events/" + cam1); s != hubv1.ComponentState_COMPONENT_STATE_DOWN {
		t.Fatalf("health %v; want DOWN", s)
	}
	// A segment that closes while lost is marked too.
	now := time.Now().UnixMilli()
	seg("after", now-100, now)
	e.rec.closed <- recorder.SegmentClosed{Cam: cam1, Profile: recorder.ProfileMain, Path: filepath.Join(e.m.d.RecDir, "after"), StartMs: now - 100, EndMs: now}
	waitFor(t, 5*time.Second, "the fallback marks", func() bool {
		f := fallbacks(t, e.db)
		return f["during"] && f["after"] && !f["old"]
	})
	e.sim.SetSilent(false)
	waitFor(t, 20*minute, "the alert cleared", func() bool {
		open, err := e.db.OpenAlert(ctx, AlertEventsLost, cam1)
		return err == nil && !open
	})
	later := time.Now().UnixMilli() + 1000
	seg("later", later, later+100)
	e.rec.closed <- recorder.SegmentClosed{Cam: cam1, Profile: recorder.ProfileMain, Path: filepath.Join(e.m.d.RecDir, "later"), StartMs: later, EndMs: later + 100}
	time.Sleep(200 * time.Millisecond)
	if fallbacks(t, e.db)["later"] {
		t.Fatal("a segment after the recovery was marked")
	}
}

// TestEvents_HasEventMarksOverlap: a closed segment within an event's
// post-roll is marked has_event, one after it is not.
func TestEvents_HasEventMarksOverlap(t *testing.T) {
	e := newEventEnv(t, onviftest.Config{})
	ctx := t.Context()
	e.sim.Emit(motionTopic, true)
	e.sim.Emit(motionTopic, false)
	waitFor(t, 5*time.Second, "the event", func() bool { evs := e.events(t); return len(evs) == 1 && evs[0].EndMs != 0 })
	end := e.events(t)[0].EndMs
	for _, s := range []struct {
		name       string
		start, end int64
	}{{"in", end + 5_000, end + 10_000}, {"out", end + 25_000, end + 30_000}} {
		if err := e.db.PutSegment(ctx, catalog.Segment{Cam: cam1, Profile: "main", Path: s.name, StartMs: s.start, EndMs: s.end, Bytes: 1, State: catalog.StateComplete}); err != nil {
			t.Fatal(err)
		}
		e.rec.closed <- recorder.SegmentClosed{Cam: cam1, Profile: recorder.ProfileMain, Path: filepath.Join(e.m.d.RecDir, s.name), StartMs: s.start, EndMs: s.end}
	}
	waitFor(t, 5*time.Second, "has_event on the segment in the post-roll", func() bool { return hasEvent(t, e.db)["in"] })
	if hasEvent(t, e.db)["out"] {
		t.Fatal("a segment after the post-roll was marked")
	}
	// Both were closed in motion mode: the ring's (HUB-25). A segment that
	// was never closed in motion mode, as one recorded continuously before
	// the switch, is not.
	if err := e.db.PutSegment(ctx, catalog.Segment{Cam: cam1, Profile: "main", Path: "before", StartMs: end - 600_000, EndMs: end - 300_000,
		Bytes: 1, State: catalog.StateComplete}); err != nil {
		t.Fatal(err)
	}
	segs, err := e.db.Segments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range segs {
		if want := s.Path != "before"; s.InRing != want {
			t.Errorf("%s: in_ring %v; want %v", s.Path, s.InRing, want)
		}
	}
}

func fallbacks(t *testing.T, db *catalog.DB) map[string]bool {
	t.Helper()
	segs, err := db.Segments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, s := range segs {
		out[s.Path] = s.MotionFallback
	}
	return out
}

func hasEvent(t *testing.T, db *catalog.DB) map[string]bool {
	t.Helper()
	segs, err := db.Segments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, s := range segs {
		out[s.Path] = s.HasEvent
	}
	return out
}
