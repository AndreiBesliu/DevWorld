package recording

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/events"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// AlertEventsLost is the alert of a motion camera whose events are lost
// (FLW-16).
const AlertEventsLost = "events_lost"

const (
	// eventsRefresh is how often the cameras that need events are looked
	// up again without a Changed.
	eventsRefresh = time.Minute
	// fallbackKeep is how long an ended fallback span is kept to mark the
	// segments that close after it.
	fallbackKeep = time.Hour
	// closeTimeout bounds the Unsubscribe of a stopped subscription.
	closeTimeout = 5 * time.Second
)

// camEvents is the events state of one motion camera.
type camEvents struct {
	ref    onvif.CameraRef
	cancel func()
	done   chan struct{}
	ok     bool
	lost   bool
	spans  []span // the fallback spans, the last open while lost
}

// span is a fallback span in Unix ms; to is 0 while open.
type span struct{ from, to int64 }

// eventTimings are the subscription's unhealthy and lost delays, with the
// events package's defaults.
func (m *Manager) eventTimings() (unhealthy, lost time.Duration) {
	unhealthy, lost = m.d.EventOptions.UnhealthyAfter, m.d.EventOptions.LostAfter
	if unhealthy <= 0 {
		unhealthy = time.Minute
	}
	if lost <= 0 {
		lost = 5 * time.Minute
	}
	return unhealthy, lost
}

// syncEvents starts a subscription for each enabled MOTION camera that has
// events and stops the others' (§8.4 step 4). Only the cameras' rows are
// read when force is false and eventsRefresh has not passed.
func (m *Manager) syncEvents(ctx context.Context, cams map[string]catalog.CameraRecording, force bool) {
	if m.d.EventSources == nil {
		return
	}
	now := m.d.Now()
	m.evMu.Lock()
	stale := force || now.Sub(m.refsAt) >= eventsRefresh
	m.evMu.Unlock()
	if stale {
		refs, err := m.d.EventSources(ctx)
		if err != nil {
			m.d.Log.Warn("recording event sources", slog.String("error", err.Error()))
			return
		}
		byID := map[string]onvif.CameraRef{}
		for _, r := range refs {
			byID[r.ID] = r
		}
		m.evMu.Lock()
		m.refs, m.refsAt = byID, now
		m.evMu.Unlock()
	}
	m.evMu.Lock()
	defer m.evMu.Unlock()
	for id, ce := range m.events {
		c, wanted := cams[id]
		ref, has := m.refs[id]
		if !wanted || !c.Enabled || c.Mode != catalog.ModeMotion || !has || ref != ce.ref {
			ce.cancel()
			delete(m.events, id)
			m.stopping[id] = true
			m.evWG.Go(func() {
				m.stopped(ctx, id, ce)
				m.evMu.Lock()
				delete(m.stopping, id)
				m.evMu.Unlock()
				m.Changed()
			})
		}
	}
	for id, c := range cams {
		ref, has := m.refs[id]
		if _, running := m.events[id]; running || m.stopping[id] || !has || !c.Enabled || c.Mode != catalog.ModeMotion {
			continue
		}
		sctx, cancel := context.WithCancel(ctx)
		ce := &camEvents{ref: ref, cancel: cancel, done: make(chan struct{})}
		m.events[id] = ce
		go func() {
			defer close(ce.done)
			m.runEvents(sctx, ce)
		}()
	}
}

// stopped tidies a camera whose subscription stopped: its open motion ends,
// its alert clears.
func (m *Manager) stopped(ctx context.Context, id string, ce *camEvents) {
	<-ce.done
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	at := m.d.Now().UnixMilli()
	if err := m.d.Catalog.EndMotion(ctx, id, at); err != nil {
		m.d.Log.Warn("recording end motion", slog.String("camera_id", id), slog.String("error", err.Error()))
	}
	if err := m.d.Catalog.ClearAlert(ctx, AlertEventsLost, id, at); err != nil {
		m.d.Log.Warn("recording clear alert", slog.String("camera_id", id), slog.String("error", err.Error()))
	}
}

// runEvents keeps a subscription to the camera until ctx ends, created
// again when it stops or fails.
func (m *Manager) runEvents(ctx context.Context, ce *camEvents) {
	id := ce.ref.ID
	comp := "events/" + id
	_, lostAfter := m.eventTimings()
	lastOK := m.d.Now()
	wait := time.Second
	for ctx.Err() == nil {
		sub, err := m.d.Subscribe(ctx, ce.ref)
		if err != nil {
			reason := onvif.Reason(err)
			m.setOK(id, false)
			if m.d.Now().Sub(lastOK) >= lostAfter {
				m.health(comp, hubv1.ComponentState_COMPONENT_STATE_DOWN, reason)
				m.eventsLost(ctx, id, lastOK.UnixMilli())
			} else {
				m.health(comp, hubv1.ComponentState_COMPONENT_STATE_DEGRADED, reason)
			}
			m.d.Log.Info("camera events subscribe failed", slog.String("camera_id", id), slog.String("reason", reason))
			if !sleepCtx(ctx, wait) {
				return
			}
			wait = min(wait*2, lostAfter/10+time.Second)
			continue
		}
		wait = time.Second
		lastOK = m.d.Now()
		m.setOK(id, true)
		m.health(comp, hubv1.ComponentState_COMPONENT_STATE_OK, "")
		m.eventsBack(ctx, id, lastOK.UnixMilli())
		lastOK = m.pump(ctx, ce, sub, comp, lastOK)
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		_ = sub.Close(cctx)
		cancel()
	}
}

// pump reads the subscription until it stops or ctx ends, and returns the
// time of its last known success.
func (m *Manager) pump(ctx context.Context, ce *camEvents, sub events.Subscription, comp string, lastOK time.Time) time.Time {
	id := ce.ref.ID
	evs, sigs := sub.Events(), sub.Signals()
	_, lostAfter := m.eventTimings()
	for evs != nil || sigs != nil {
		select {
		case <-ctx.Done():
			return lastOK
		case e, ok := <-evs:
			if !ok {
				evs = nil
				continue
			}
			m.onEvent(ctx, id, e)
		case s, ok := <-sigs:
			if !ok {
				sigs = nil
				continue
			}
			switch s.Kind {
			case events.SignalUnhealthy:
				m.setOK(id, false)
				m.health(comp, hubv1.ComponentState_COMPONENT_STATE_DEGRADED, "unhealthy")
			case events.SignalLost:
				m.health(comp, hubv1.ComponentState_COMPONENT_STATE_DOWN, "lost")
				m.eventsLost(ctx, id, s.AtMs-lostAfter.Milliseconds())
			case events.SignalHealthy:
				lastOK = time.UnixMilli(s.AtMs)
				m.setOK(id, true)
				m.health(comp, hubv1.ComponentState_COMPONENT_STATE_OK, "")
				m.eventsBack(ctx, id, s.AtMs)
			}
		}
	}
	if !sub.Healthy() {
		return lastOK
	}
	return m.d.Now()
}

// onEvent records a motion notification. Its time is the hub's receipt
// (events.Event), so a camera clock that is off moves nothing.
func (m *Manager) onEvent(ctx context.Context, id string, e events.Event) {
	if !strings.Contains(strings.ToLower(e.Topic), "motion") {
		return
	}
	c := m.camera(id)
	pre, post := int64(c.PreRollS)*1000, int64(c.PostRollS)*1000
	if !e.Motion {
		if err := m.d.Catalog.EndMotion(ctx, id, e.AtMs); err != nil {
			m.d.Log.Warn("recording end motion", slog.String("camera_id", id), slog.String("error", err.Error()))
		}
		return
	}
	if _, err := m.d.Catalog.StartMotion(ctx, id, e.AtMs, e.AtMs, post, m.d.NewID()); err != nil {
		m.d.Log.Warn("recording start motion", slog.String("camera_id", id), slog.String("error", err.Error()))
		return
	}
	m.thumb(ctx, id, "event")
	// The segments already closed within the pre-roll keep the event too.
	if err := m.d.Catalog.MarkEventSegments(ctx, id, pre, post, e.AtMs-pre); err != nil {
		m.d.Log.Warn("recording mark segments", slog.String("camera_id", id), slog.String("error", err.Error()))
	}
}

// eventsLost starts the camera's fallback from fromMs: its segments from
// then on are kept with the continuous retention, and the alert is raised
// (FLW-16).
func (m *Manager) eventsLost(ctx context.Context, id string, fromMs int64) {
	m.evMu.Lock()
	ce := m.events[id]
	if ce == nil || ce.lost {
		m.evMu.Unlock()
		return
	}
	ce.lost = true
	ce.spans = append(ce.spans, span{from: fromMs})
	m.evMu.Unlock()
	if err := m.d.Catalog.MarkFallback(ctx, id, fromMs, 0); err != nil {
		m.d.Log.Warn("recording fallback", slog.String("camera_id", id), slog.String("error", err.Error()))
	}
	if _, err := m.d.Catalog.RaiseAlert(ctx, m.d.NewID(), AlertEventsLost, id, m.d.Now().UnixMilli()); err != nil {
		m.d.Log.Warn("recording raise alert", slog.String("camera_id", id), slog.String("error", err.Error()))
	}
	m.d.Log.Warn("camera events lost", slog.String("camera_id", id))
}

// eventsBack ends the camera's fallback at atMs and clears its alert.
func (m *Manager) eventsBack(ctx context.Context, id string, atMs int64) {
	m.evMu.Lock()
	ce := m.events[id]
	if ce == nil || !ce.lost {
		m.evMu.Unlock()
		return
	}
	ce.lost = false
	ce.spans[len(ce.spans)-1].to = atMs
	m.evMu.Unlock()
	if err := m.d.Catalog.ClearAlert(ctx, AlertEventsLost, id, atMs); err != nil {
		m.d.Log.Warn("recording clear alert", slog.String("camera_id", id), slog.String("error", err.Error()))
	}
	m.d.Log.Info("camera events back", slog.String("camera_id", id))
}

// markClosed marks a closed segment's has_event and motion_fallback.
func (m *Manager) markClosed(ctx context.Context, sc closedSegment) {
	c := m.camera(sc.cam)
	if c.Mode != catalog.ModeMotion {
		return
	}
	if err := m.d.Catalog.MarkRing(ctx, sc.cam, sc.startMs, sc.endMs); err != nil {
		m.d.Log.Warn("recording mark ring", slog.String("camera_id", sc.cam), slog.String("error", err.Error()))
	}
	pre, post := int64(c.PreRollS)*1000, int64(c.PostRollS)*1000
	if err := m.d.Catalog.MarkEventSegments(ctx, sc.cam, pre, post, sc.startMs-1); err != nil {
		m.d.Log.Warn("recording mark segments", slog.String("camera_id", sc.cam), slog.String("error", err.Error()))
	}
	var spans []span
	m.evMu.Lock()
	_, supported := m.refs[sc.cam]
	if ce := m.events[sc.cam]; ce != nil {
		keep := ce.spans[:0]
		for _, s := range ce.spans {
			if s.to != 0 && s.to < m.d.Now().Add(-fallbackKeep).UnixMilli() {
				continue
			}
			keep = append(keep, s)
			if (s.to == 0 || s.to > sc.startMs) && s.from < sc.endMs {
				spans = append(spans, s)
			}
		}
		ce.spans = keep
	}
	m.evMu.Unlock()
	if m.d.EventSources != nil && !supported {
		// A motion camera without events records continuously (FLW-16).
		spans = append(spans, span{from: sc.startMs, to: sc.endMs})
	}
	for _, s := range spans {
		if err := m.d.Catalog.MarkFallback(ctx, sc.cam, s.from, s.to); err != nil {
			m.d.Log.Warn("recording fallback", slog.String("camera_id", sc.cam), slog.String("error", err.Error()))
		}
	}
}

// EventsOK reports whether the camera's events are healthy now: false for
// a camera without a running subscription.
func (m *Manager) EventsOK(id string) bool {
	m.evMu.Lock()
	defer m.evMu.Unlock()
	ce := m.events[id]
	return ce != nil && ce.ok
}

// EventsSupported reports whether the camera's probe found events.
func (m *Manager) EventsSupported(id string) bool {
	m.evMu.Lock()
	defer m.evMu.Unlock()
	_, ok := m.refs[id]
	return ok
}

func (m *Manager) setOK(id string, ok bool) {
	m.evMu.Lock()
	if ce := m.events[id]; ce != nil {
		ce.ok = ok
	}
	m.evMu.Unlock()
}

func (m *Manager) health(component string, state hubv1.ComponentState, detail string) {
	if m.d.Health != nil {
		m.d.Health(component, state, detail)
	}
}

// stopEvents stops every subscription, ends its camera's open motion and
// waits for them.
func (m *Manager) stopEvents() {
	m.evMu.Lock()
	all := m.events
	m.events = map[string]*camEvents{}
	m.evMu.Unlock()
	for id, ce := range all {
		ce.cancel()
		<-ce.done
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		if err := m.d.Catalog.EndMotion(ctx, id, m.d.Now().UnixMilli()); err != nil {
			m.d.Log.Warn("recording end motion", slog.String("camera_id", id), slog.String("error", err.Error()))
		}
		cancel()
	}
	m.evWG.Wait()
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func newID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}
