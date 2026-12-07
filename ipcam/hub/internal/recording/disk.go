package recording

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rules"
)

// The alerts of the local disk (§13.1, §13.3, §13.8).
const (
	AlertDiskCleanup = "disk_cleanup" // the emergency cleanup deletes recordings
	AlertDiskFull    = "disk_full"    // recording stopped: the disk is full
	AlertDiskFaulty  = "disk_faulty"  // 3 I/O errors on rec/ in 60 s
	AlertSDCard      = "sd_card"      // the SD card under rec/ failed
)

const (
	// diskTick paces the disk's checks: the mount table each tick, the SD
	// card's probe every probeTicks, the free space every spaceTicks.
	diskTick   = 5 * time.Second
	probeTicks = 2
	spaceTicks = 6
	// reserveSize is state/reserve.bin's size (§13.8).
	reserveSize = 512 << 20
	// reserveRebuild is the free space above which the reserve is made
	// again.
	reserveRebuild = 15 << 30
	// rateWindow is how far back the free space's trend reaches.
	rateWindow = time.Hour
	// ioErrorBurst and ioErrorWindow: that many I/O errors on rec/ within
	// the window raise disk_faulty; it clears after ioErrorQuiet without.
	ioErrorBurst  = 3
	ioErrorWindow = 60 * time.Second
	ioErrorQuiet  = 10 * time.Minute
)

// probePath is the SD card's probe file, under rec/ (as the c1 sampler's).
var probePath = filepath.Join(".health", "probe")

// probeData is what each probe writes: one page.
var probeData = make([]byte, 4096)

// Storage are the hub's local storage settings.
type Storage struct {
	Retention rules.LocalRetention
	WhenFull  rules.WhenFull
	// SDCardAck: the owner accepted recording on an SD card (T40).
	SDCardAck bool
}

// DiskStatus is the local disk's state (GetStorageStatus).
type DiskStatus struct {
	Total, Free   int64
	HoursToFull   int // 0 while unknown
	OnSDCard      bool
	CleanupActive bool
	Stopped       bool // recording stopped: the disk is full or the card failed
}

// freeSample is the free space at a time.
type freeSample struct {
	at   time.Time
	free int64
}

// diskState is the manager's view of the local disk.
type diskState struct {
	total, free int64
	samples     []freeSample
	active      bool // the emergency cleanup runs
	full        bool // recording stopped for a full disk
	onCard      bool
	card        *health.CardMonitor
	cardFailed  bool
	ioErrors    []time.Time
	faulty      bool
	reserved    bool // the reserve was made once since the start
}

// storage reads the storage settings; their defaults without Deps.Storage.
func (m *Manager) storage(ctx context.Context) (Storage, error) {
	if m.d.Storage == nil {
		return Storage{}, nil
	}
	return m.d.Storage(ctx)
}

// diskAllows is what the disk allows now, with st's acknowledgement.
func (m *Manager) diskAllows(st Storage) rules.DiskState {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	return rules.DiskState{SDCardGateClosed: m.disk.onCard && !st.SDCardAck, Stopped: m.disk.full || m.disk.cardFailed}
}

// DiskStatus is the local disk's state now.
func (m *Manager) DiskStatus() DiskStatus {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	return DiskStatus{Total: m.disk.total, Free: m.disk.free, HoursToFull: hoursToFull(m.disk.samples), OnSDCard: m.disk.onCard,
		CleanupActive: m.disk.active, Stopped: m.disk.full || m.disk.cardFailed}
}

// diskLoop watches the disk until ctx is done.
func (m *Manager) diskLoop(ctx context.Context) {
	t := time.NewTicker(diskTick)
	defer t.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.checkMount(ctx)
		if n%probeTicks == 0 {
			m.probeCard(ctx)
		}
		if n%spaceTicks == 0 {
			m.checkSpace(ctx)
		}
	}
}

// checkSpace reads the free space, runs the emergency cleanup (§9.8 step
// 6), stops or resumes recording for a full disk (§13.8), keeps the
// reserve file and sets component disk (§13.1).
func (m *Manager) checkSpace(ctx context.Context) {
	free, total, err := m.d.DiskSpace(m.d.RecDir)
	if err != nil {
		m.d.Log.Warn("disk space", slog.String("error", err.Error()))
		return
	}
	now := m.d.Now()
	st, err := m.storage(ctx)
	if err != nil {
		m.d.Log.Warn("storage settings", slog.String("error", err.Error()))
		return
	}
	segs, err := m.d.Catalog.Segments(ctx)
	if err != nil {
		m.d.Log.Warn("disk segments", slog.String("error", err.Error()))
		return
	}
	// The exports go first, before any recording.
	if m.d.FreeExports != nil {
		m.diskMu.Lock()
		active := m.disk.active
		m.diskMu.Unlock()
		if rules.Cleanup(segs, st.WhenFull, free, total, active).Active && m.d.FreeExports(ctx) > 0 {
			if f, t, err := m.d.DiskSpace(m.d.RecDir); err == nil {
				free, total = f, t
			}
		}
	}
	m.diskMu.Lock()
	m.disk.total, m.disk.free = total, free
	m.disk.samples = append(slices.DeleteFunc(m.disk.samples, func(s freeSample) bool { return now.Sub(s.at) > rateWindow }), freeSample{now, free})
	wasActive, wasFull := m.disk.active, m.disk.full
	step := rules.Cleanup(segs, st.WhenFull, free, total, wasActive)
	m.disk.active = step.Active
	m.diskMu.Unlock()
	nowMs := now.UnixMilli()
	switch {
	case step.Active && !wasActive:
		m.raise(ctx, AlertDiskCleanup, "", nowMs)
		m.RetentionNow() // space pressure: retention runs at once too
		m.d.Log.Warn("disk cleanup started", slog.Int64("free", free), slog.Int64("total", total))
	case !step.Active && wasActive:
		m.clear(ctx, AlertDiskCleanup, "", nowMs)
		m.d.Log.Info("disk cleanup ended", slog.Int64("free", free))
	}
	if len(step.Delete) > 0 {
		// Under retMu, so that a retention pass does not remove the same
		// evicted files at once.
		m.retMu.Lock()
		m.evict(ctx, step.Delete, "cleanup")
		m.retMu.Unlock()
	}
	switch {
	case step.Stop && !wasFull:
		m.diskMu.Lock()
		m.disk.full = true
		m.diskMu.Unlock()
		m.removeReserve()
		m.raise(ctx, AlertDiskFull, "", nowMs)
		m.stopRecording(ctx, catalog.GapDiskFull)
		m.d.Log.Error("recording stopped: the disk is full", slog.Int64("free", free))
	case wasFull && (free > rules.CleanupStop(total) || (st.WhenFull != rules.PauseKeepLocal && step.FreeAfter >= rules.ResumeFreeAfterCleanup)):
		m.diskMu.Lock()
		m.disk.full = false
		m.diskMu.Unlock()
		m.clear(ctx, AlertDiskFull, "", nowMs)
		m.d.Log.Info("recording resumes: the disk has room")
		m.Changed()
	}
	m.diskMu.Lock()
	full, reserved := m.disk.full, m.disk.reserved
	hours := hoursToFull(m.disk.samples)
	m.diskMu.Unlock()
	// At the start the reserve is made wherever it fits; once deleted for a
	// full disk, only above reserveRebuild free (§13.8).
	if !full && (free > reserveRebuild || (!reserved && free > m.d.ReserveBytes+rules.MinFreeAfterCleanup)) && m.makeReserve() {
		m.diskMu.Lock()
		m.disk.reserved = true
		m.diskMu.Unlock()
	}
	switch {
	case full || step.Active:
		m.health("disk", hubv1.ComponentState_COMPONENT_STATE_DOWN, "cleanup")
	case hours > 0 && hours < 24:
		m.health("disk", hubv1.ComponentState_COMPONENT_STATE_DEGRADED, "full_within_24h")
	default:
		m.health("disk", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	}
}

// hoursToFull is when the disk is full at the trend of samples, in whole
// hours; 0 while unknown or when the free space does not fall.
func hoursToFull(samples []freeSample) int {
	if len(samples) < 2 {
		return 0
	}
	first, last := samples[0], samples[len(samples)-1]
	dt := last.at.Sub(first.at)
	used := first.free - last.free
	if dt < 5*time.Minute || used <= 0 {
		return 0
	}
	h := int(time.Duration(float64(last.free)/float64(used)*float64(dt)) / time.Hour)
	return max(h, 1)
}

// stopRecording stops every recorded stream with a gap of reason, and
// applies the jobs again, which the disk now holds back.
func (m *Manager) stopRecording(ctx context.Context, reason catalog.GapReason) {
	m.mu.Lock()
	jobs := slices.Clone(m.applied)
	m.mu.Unlock()
	for _, j := range jobs {
		if err := m.d.Recorder.Stop(ctx, j.Cam, j.Profile, reason); err != nil {
			m.d.Log.Warn("recording stop", slog.String("camera_id", string(j.Cam)), slog.String("error", err.Error()))
		}
	}
	m.Changed()
}

// reservePath is state/reserve.bin; "" without Deps.StateDir.
func (m *Manager) reservePath() string {
	if m.d.StateDir == "" {
		return ""
	}
	return filepath.Join(m.d.StateDir, "reserve.bin")
}

// makeReserve makes the reserve file when it is missing (§13.8): space that
// a full disk gets back at once. It reports whether the reserve is there.
func (m *Manager) makeReserve() bool {
	path := m.reservePath()
	if path == "" {
		return false
	}
	if info, err := os.Stat(path); err == nil && info.Size() == m.d.ReserveBytes {
		return true
	}
	if err := writeReserve(path, m.d.ReserveBytes); err != nil {
		m.d.Log.Warn("reserve file", slog.String("error", err.Error()))
		return false
	}
	return true
}

func writeReserve(path string, size int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // under the hub's state directory
	if err != nil {
		return err
	}
	err = preallocate(f, size)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func (m *Manager) removeReserve() {
	path := m.reservePath()
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		m.d.Log.Warn("reserve file", slog.String("error", err.Error()))
	}
}

// IOError tells the manager of an I/O error on rec/: 3 within 60 s raise
// disk_faulty (§13.1), and on an SD card each counts toward its health.
func (m *Manager) IOError(ctx context.Context) {
	now := m.d.Now()
	m.diskMu.Lock()
	m.disk.ioErrors = append(slices.DeleteFunc(m.disk.ioErrors, func(at time.Time) bool { return now.Sub(at) > ioErrorWindow }), now)
	burst := len(m.disk.ioErrors) >= ioErrorBurst && !m.disk.faulty
	if burst {
		m.disk.faulty = true
	}
	onCard := m.disk.onCard
	m.diskMu.Unlock()
	if burst {
		m.raise(ctx, AlertDiskFaulty, "", now.UnixMilli())
		m.d.Log.Error("disk faulty: I/O errors on rec/")
	}
	if onCard {
		m.observeCard(ctx, health.IoEvent{Kind: health.IoEIO}, now)
	}
}

// checkMount reads whether rec/ is on an SD card, and whether its mount
// turned read-only; it clears disk_faulty after a quiet time.
func (m *Manager) checkMount(ctx context.Context) {
	now := m.d.Now()
	onCard := m.d.SDCard()
	m.diskMu.Lock()
	changed := onCard != m.disk.onCard
	m.disk.onCard = onCard
	quiet := m.disk.faulty && (len(m.disk.ioErrors) == 0 || now.Sub(m.disk.ioErrors[len(m.disk.ioErrors)-1]) > ioErrorQuiet)
	if quiet {
		m.disk.faulty = false
	}
	m.diskMu.Unlock()
	if quiet {
		m.clear(ctx, AlertDiskFaulty, "", now.UnixMilli())
	}
	if changed {
		m.Changed()
	}
	if onCard && m.d.ReadOnly() {
		m.observeCard(ctx, health.IoEvent{Kind: health.IoEROFS}, now)
	}
}

// probeCard writes and fsyncs the probe on the SD card and times it.
func (m *Manager) probeCard(ctx context.Context) {
	m.diskMu.Lock()
	onCard := m.disk.onCard
	m.diskMu.Unlock()
	if !onCard {
		return
	}
	d, err := m.d.ProbeFile(filepath.Join(m.d.RecDir, probePath))
	now := m.d.Now()
	if err != nil {
		m.observeCard(ctx, health.IoEvent{Kind: health.IoEIO}, now)
		return
	}
	m.observeCard(ctx, health.IoEvent{Kind: health.IoFsync, Latency: d}, now)
}

// observeCard feeds the SD card's monitor (§13.1): its state goes to
// component sdcard, and FAILED raises sd_card and stops recording with a
// card gap.
func (m *Manager) observeCard(ctx context.Context, ev health.IoEvent, now time.Time) {
	m.diskMu.Lock()
	state, raised := m.disk.card.Observe(ev, now)
	fail := state == health.CardFailed && !m.disk.cardFailed
	if fail {
		m.disk.cardFailed = true
	}
	m.diskMu.Unlock()
	switch state {
	case health.CardOK:
		m.health("sdcard", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	case health.CardDegraded:
		m.health("sdcard", hubv1.ComponentState_COMPONENT_STATE_DEGRADED, "")
	case health.CardFailed:
		m.health("sdcard", hubv1.ComponentState_COMPONENT_STATE_DOWN, "")
	}
	if raised {
		m.raise(ctx, AlertSDCard, "", now.UnixMilli())
	}
	if fail {
		m.d.Log.Error("recording stopped: the SD card failed")
		m.stopRecording(ctx, catalog.GapCard)
	}
}

func (m *Manager) raise(ctx context.Context, kind, cam string, atMs int64) {
	if _, err := m.d.Catalog.RaiseAlert(ctx, m.d.NewID(), kind, cam, atMs); err != nil {
		m.d.Log.Warn("raise alert", slog.String("kind", kind), slog.String("error", err.Error()))
	}
}

func (m *Manager) clear(ctx context.Context, kind, cam string, atMs int64) {
	if err := m.d.Catalog.ClearAlert(ctx, kind, cam, atMs); err != nil {
		m.d.Log.Warn("clear alert", slog.String("kind", kind), slog.String("error", err.Error()))
	}
}

// writeProbe writes and fsyncs the probe at path and returns how long it
// took.
func writeProbe(path string) (time.Duration, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return 0, err
	}
	start := time.Now()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the probe under rec/
	if err != nil {
		return 0, err
	}
	_, err = f.Write(probeData)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return time.Since(start), err
}
