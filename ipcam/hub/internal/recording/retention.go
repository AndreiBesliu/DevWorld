package recording

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rules"
)

// AlertRetentionPaused is the alert of a retention pass that waits for
// ConfirmRetention (§9.8 steps 2 and 3).
const AlertRetentionPaused = "retention_paused"

const (
	// retentionInterval is how often the retention runs (§9.8 step 1).
	retentionInterval = 10 * time.Minute
	// clockJumpLimit is how far the wall clock may run ahead of the
	// monotonic clock before retention stops (§9.8 step 3).
	clockJumpLimit = 24 * time.Hour
)

// ErrUnknownPass is ConfirmRetention's error for a pass that does not wait.
var ErrUnknownPass = errors.New("recording: no such retention pass waits")

// pendingPass is a retention pass that waits for the owner.
type pendingPass struct {
	id     string
	reason rules.StopReason
	delete []string
}

// retentionLoop runs a retention pass every retentionInterval and on
// RetentionNow.
func (m *Manager) retentionLoop(ctx context.Context) {
	t := time.NewTicker(retentionInterval)
	defer t.Stop()
	for {
		m.RunRetention(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.retKick:
		}
	}
}

// RetentionNow asks for a retention pass at once, as space pressure does.
func (m *Manager) RetentionNow() {
	select {
	case m.retKick <- struct{}{}:
	default:
	}
}

// RunRetention runs one retention pass: it deletes the files of segments
// evicted before, then, unless a pass waits for the owner or the clock
// jumped, what rules.Retention gives.
func (m *Manager) RunRetention(ctx context.Context) {
	m.retMu.Lock()
	defer m.retMu.Unlock()
	m.removeEvicted(ctx)
	if m.pending != nil {
		return
	}
	now := m.d.Now()
	// Round(0) drops Go's monotonic reading: the jump is the wall clock's.
	if jump := now.Round(0).Sub(m.wall0) - m.d.Monotonic(); jump > clockJumpLimit {
		m.pause(ctx, rules.StopClockJump, nil)
		return
	}
	p, ok := m.retentionPass(ctx, now)
	if !ok {
		return
	}
	if p.Stopped != rules.StopNone {
		m.pause(ctx, p.Stopped, p.Delete)
		return
	}
	m.evict(ctx, p.Delete, "retention")
}

// retentionPass is rules.Retention over the catalog and the settings now.
func (m *Manager) retentionPass(ctx context.Context, now time.Time) (rules.Pass, bool) {
	segs, err := m.d.Catalog.Segments(ctx)
	if err != nil {
		m.d.Log.Warn("retention segments", slog.String("error", err.Error()))
		return rules.Pass{}, false
	}
	st, err := m.storage(ctx)
	if err != nil {
		m.d.Log.Warn("retention settings", slog.String("error", err.Error()))
		return rules.Pass{}, false
	}
	return rules.Retention(segs, st.Retention, now), true
}

// pause holds a pass for ConfirmRetention and raises its alert.
func (m *Manager) pause(ctx context.Context, reason rules.StopReason, del []string) {
	m.pending = &pendingPass{id: m.d.NewID(), reason: reason, delete: del}
	if _, err := m.d.Catalog.RaiseAlert(ctx, m.d.NewID(), AlertRetentionPaused, "", m.d.Now().UnixMilli()); err != nil {
		m.d.Log.Warn("retention alert", slog.String("error", err.Error()))
	}
	m.d.Log.Warn("retention paused", slog.String("reason", string(reason)), slog.Int("segments", len(del)))
}

// PendingRetention is the id of the pass that waits for ConfirmRetention,
// and why; "" when none does.
func (m *Manager) PendingRetention() (string, rules.StopReason) {
	m.retMu.Lock()
	defer m.retMu.Unlock()
	if m.pending == nil {
		return "", rules.StopNone
	}
	return m.pending.id, m.pending.reason
}

// ConfirmRetention lets the waiting pass id go on: a braked pass deletes
// what it held and the settings now still delete (they may have changed
// while it waited), a clock jump takes the new time as the clock's.
func (m *Manager) ConfirmRetention(ctx context.Context, id string) error {
	m.retMu.Lock()
	p := m.pending
	if p == nil || p.id != id {
		m.retMu.Unlock()
		return ErrUnknownPass
	}
	m.pending = nil
	if p.reason == rules.StopClockJump {
		m.wall0 = m.d.Now().Round(0).Add(-m.d.Monotonic())
	}
	if len(p.delete) > 0 {
		if now, ok := m.retentionPass(ctx, m.d.Now()); ok {
			held := map[string]bool{}
			for _, id := range p.delete {
				held[id] = true
			}
			var del []string
			for _, id := range now.Delete {
				if held[id] {
					del = append(del, id)
				}
			}
			m.evict(ctx, del, "confirmed")
		}
	}
	m.retMu.Unlock()
	if err := m.d.Catalog.ClearAlert(ctx, AlertRetentionPaused, "", m.d.Now().UnixMilli()); err != nil {
		return err
	}
	m.RetentionNow()
	return nil
}

// evict marks the segments of ids evicted, then deletes their files and
// rows.
func (m *Manager) evict(ctx context.Context, ids []string, why string) int64 {
	if len(ids) == 0 {
		return 0
	}
	segs, err := m.d.Catalog.EvictSegments(ctx, ids)
	if err != nil {
		m.d.Log.Warn("evict segments", slog.String("error", err.Error()))
		return 0
	}
	var freed int64
	for _, s := range segs {
		freed += m.removeSegment(ctx, s.Path)
		if s.Profile == string(recorder.ProfileMain) {
			m.deleteThumbs(ctx, s.Cam, s.StartMs, s.EndMs)
		}
	}
	m.d.Log.Info("segments deleted", slog.String("by", why), slog.Int("segments", len(segs)), slog.Int64("bytes", freed))
	return freed
}

// removeEvicted deletes the files and rows of the segments evicted before,
// whose deletion a crash or an error cut short.
func (m *Manager) removeEvicted(ctx context.Context) {
	paths, err := m.d.Catalog.EvictedPaths(ctx)
	if err != nil {
		m.d.Log.Warn("evicted segments", slog.String("error", err.Error()))
		return
	}
	for _, p := range paths {
		m.removeSegment(ctx, p)
	}
}

// removeSegment deletes an evicted segment's file, then its row, and
// returns the bytes freed.
func (m *Manager) removeSegment(ctx context.Context, rel string) int64 {
	abs := filepath.Join(m.d.RecDir, filepath.FromSlash(rel))
	var size int64
	if info, err := os.Stat(abs); err == nil {
		size = info.Size()
	}
	if err := os.Remove(abs); err != nil && !errors.Is(err, fs.ErrNotExist) {
		m.d.Log.Warn("delete segment", slog.String("segment", rel), slog.String("error", err.Error()))
		return 0
	}
	if err := m.d.Catalog.ForgetEvicted(ctx, rel); err != nil {
		m.d.Log.Warn("forget segment", slog.String("segment", rel), slog.String("error", err.Error()))
	}
	return size
}
