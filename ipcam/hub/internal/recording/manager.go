// Package recording runs the hub's local recording (§4.5, §8.4, F1-04): it
// turns the cameras' settings into the recorder's jobs, indexes each closed
// segment, and writes the camera_offline gaps. The decisions are package
// rules'; this package applies them.
package recording

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/events"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rules"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/storage/local"
)

// Recorder is what the manager uses of recorder.Recorder.
type Recorder interface {
	Apply(ctx context.Context, jobs []recorder.Job) error
	Closed(ctx context.Context) <-chan recorder.SegmentClosed
	Status(ctx context.Context, cam recorder.CameraID, p recorder.Profile) recorder.RecStatus
	Stop(ctx context.Context, cam recorder.CameraID, p recorder.Profile, reason catalog.GapReason) error
}

// Live is what the manager uses of live.Gateway.
type Live interface {
	Status(cam string, p live.Profile) live.StreamStatus
	Stream(cam string, p live.Profile) (live.Stream, error)
}

// Restream gives the URL that MediaMTX pulls a stream from.
type Restream interface {
	URL(cam string, p live.Profile) string
}

// Deps are what a Manager needs.
type Deps struct {
	Catalog  *catalog.DB
	Recorder Recorder
	Live     Live
	Restream Restream
	RecDir   string // <data>/rec, the root of the segments' catalog paths
	// SegmentSecs is the segments' length; 0 is the spec's 300 s. Tests
	// shorten it.
	SegmentSecs int
	// StateDir is <data>/state, which holds reserve.bin; "" keeps none.
	StateDir string
	// ReserveBytes is reserve.bin's size; 512 MiB by default.
	ReserveBytes int64
	// DiskSpace reads the free and total bytes of rec/'s filesystem;
	// local.DiskSpace by default.
	DiskSpace func(dir string) (free, total int64, err error)
	// SDCard reports whether rec/ is on an SD card, and ReadOnly whether its
	// mount is read-only; by default from /proc/self/mountinfo.
	SDCard, ReadOnly func() bool
	// ProbeFile writes and fsyncs the SD card's probe and times it.
	ProbeFile func(path string) (time.Duration, error)
	// Config is the revisioned configuration that the settings' changes go
	// through (CTR-17), and Audit what audits a confirmed retention pass;
	// both are needed only by the RecordingService methods.
	Config *config.Store
	Audit  Auditor
	// Storage gives the storage settings; nil keeps the defaults.
	Storage func(ctx context.Context) (Storage, error)
	// EventSources are the cameras with events and their logins
	// (cameras.Service.EventSources); nil subscribes to none.
	EventSources func(ctx context.Context) ([]onvif.CameraRef, error)
	// Subscribe opens a camera's events subscription; events.Subscribe
	// with EventOptions by default.
	Subscribe    func(ctx context.Context, cam onvif.CameraRef) (events.Subscription, error)
	EventOptions events.Options
	// Health is told each camera's events health, as component
	// "events/<camera_id>" (§13.1); nil tells nobody.
	Health func(component string, state hubv1.ComponentState, detail string)
	// Monotonic is the time since the manager's start on the monotonic
	// clock; time.Since of New's time by default. A test fakes a clock jump
	// with it.
	Monotonic func() time.Duration
	// Snapshot takes a camera's JPEG snapshot (cameras.Service.Snapshot),
	// and ThumbsDir is <data>/thumbs: with both, the manager takes a
	// thumbnail at each segment and motion start (T18).
	Snapshot  func(ctx context.Context, cam string) ([]byte, error)
	ThumbsDir string
	// FreeExports is the emergency cleanup's first step: it deletes the
	// finished exports and returns the bytes freed (§9.8 step 6); nil
	// skips it.
	FreeExports func(ctx context.Context) int64
	// NewID makes event, alert and thumbnail ids; UUIDv7 by default.
	NewID func() string
	Now   func() time.Time
	Log   *slog.Logger
}

// mountInfo is the mount table that tells an SD card (T40).
const mountInfo = "/proc/self/mountinfo"

const (
	// tickInterval is how often the jobs and the streams' states are checked.
	tickInterval = time.Second
	// offlineAfter is how long a recorded stream stays down before it gets
	// a camera_offline gap (HUB-08).
	offlineAfter = 10 * time.Second
	// resumeWait is how long, once the stream is live again, the gap waits
	// for the recorder's next part before it closes where the stream came
	// back.
	resumeWait = 60 * time.Second
)

// Manager applies the recording jobs and indexes the closed segments.
type Manager struct {
	d    Deps
	kick chan struct{}

	mu      sync.Mutex
	applied []recorder.Job
	offline map[string]*offlineState
	cams    map[string]catalog.CameraRecording

	evMu sync.Mutex
	evWG sync.WaitGroup // the stopped subscriptions' tidying

	diskMu sync.Mutex
	disk   diskState

	retMu   sync.Mutex
	retKick chan struct{}
	wall0   time.Time // the wall clock when Monotonic was 0
	pending *pendingPass
	events  map[string]*camEvents
	refs    map[string]onvif.CameraRef
	refsAt  time.Time
	// stopping holds the cameras whose stopped subscription is still being
	// tidied: a new one starts only after, so the tidying cannot end its
	// motion or clear its alert.
	stopping map[string]bool

	thMu      sync.Mutex
	lastThumb map[string]time.Duration // on Monotonic's clock
	thWG      sync.WaitGroup
}

// offlineState is a recorded stream's outage.
type offlineState struct {
	seenLive  bool      // a gap counts from a live stream that went down
	downSince time.Time // zero while live
	gapOpen   bool
	liveAgain time.Time // when the stream came back while its gap is open
}

// New returns a manager; Run starts it.
func New(d Deps) *Manager {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.NewID == nil {
		d.NewID = newID
	}
	if d.Subscribe == nil {
		opts := d.EventOptions
		d.Subscribe = func(ctx context.Context, cam onvif.CameraRef) (events.Subscription, error) {
			return events.Subscribe(ctx, cam, opts)
		}
	}
	if d.ReserveBytes <= 0 {
		d.ReserveBytes = reserveSize
	}
	if d.DiskSpace == nil {
		d.DiskSpace = local.DiskSpace
	}
	if d.SDCard == nil {
		recDir := d.RecDir
		d.SDCard = func() bool { return health.IsSdCard(mountInfo, recDir) }
	}
	if d.ReadOnly == nil {
		recDir := d.RecDir
		d.ReadOnly = func() bool { return health.IsReadOnly(mountInfo, recDir) }
	}
	if d.ProbeFile == nil {
		d.ProbeFile = writeProbe
	}
	if d.Monotonic == nil {
		start := time.Now()
		d.Monotonic = func() time.Duration { return time.Since(start) }
	}
	return &Manager{d: d, kick: make(chan struct{}, 1), retKick: make(chan struct{}, 1), wall0: d.Now().Round(0).Add(-d.Monotonic()), offline: map[string]*offlineState{}, cams: map[string]catalog.CameraRecording{},
		events: map[string]*camEvents{}, stopping: map[string]bool{}, refs: map[string]onvif.CameraRef{}, lastThumb: map[string]time.Duration{}, disk: diskState{card: health.NewCardMonitor()}}
}

// Changed tells the manager that the cameras, their settings or the live
// streams changed: it checks its jobs at once instead of at the next tick.
func (m *Manager) Changed() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Run applies the jobs, indexes the closed segments and watches the
// recorded streams until ctx is done.
func (m *Manager) Run(ctx context.Context) {
	// The disk's state comes before the first jobs: an SD card whose
	// warning was not acknowledged, or a full disk, records nothing (T40).
	m.checkMount(ctx)
	m.checkSpace(ctx)
	// A motion event left open by a stop without its end would keep every
	// later segment of its camera out of the ring.
	if err := m.d.Catalog.EndOpenMotion(ctx, m.d.Now().UnixMilli()); err != nil {
		m.d.Log.Warn("recording end open motion", slog.String("error", err.Error()))
	}
	var wg sync.WaitGroup
	wg.Go(func() { m.indexLoop(ctx) })
	wg.Go(func() { m.retentionLoop(ctx) })
	wg.Go(func() { m.diskLoop(ctx) })
	t := time.NewTicker(tickInterval)
	defer t.Stop()
	force := true
	for {
		if cams, ok := m.applyJobs(ctx); ok {
			m.syncEvents(ctx, cams, force)
		}
		m.watchOffline(ctx, m.d.Now())
		m.recorderHealth(ctx)
		force = false
		select {
		case <-ctx.Done():
			m.stopEvents()
			wg.Wait()
			m.thWG.Wait()
			return
		case <-m.kick:
			force = true
		case <-t.C:
		}
	}
}

// camera is the camera's recording settings as last read.
func (m *Manager) camera(id string) catalog.CameraRecording {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cams[id]
}

// jobs are the recorder's jobs for cams.
func (m *Manager) jobs(cams []catalog.CameraRecording, disk rules.DiskState) []recorder.Job {
	// A camera records while the live gateway carries its main stream, also
	// while that stream is down: MediaMTX retries the restream, and the
	// outage is a camera_offline gap rather than a change of jobs.
	applied := func(id string) bool {
		_, err := m.d.Live.Stream(id, live.ProfileMain)
		return err == nil
	}
	byID := map[string]catalog.CameraRecording{}
	for _, c := range cams {
		byID[c.CameraID] = c
	}
	var jobs []recorder.Job
	for _, id := range rules.Jobs(cams, applied, disk) {
		j := recorder.NewJob(recorder.CameraID(id), recorder.ProfileMain, m.d.Restream.URL(id, live.ProfileMain), nil)
		j.PadLowBitrate = byID[id].MinPowerLoss
		if m.d.SegmentSecs > 0 {
			j.SegmentSecs = m.d.SegmentSecs
		}
		jobs = append(jobs, j)
	}
	return jobs
}

// applyJobs reads the cameras' settings and gives the recorder the jobs
// when they changed; a failure is tried again at the next tick. It returns
// the cameras by id, false when they could not be read.
func (m *Manager) applyJobs(ctx context.Context) (map[string]catalog.CameraRecording, bool) {
	list, err := m.d.Catalog.CameraRecordings(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.d.Log.Warn("recording cameras", slog.String("error", err.Error()))
		}
		return nil, false
	}
	cams := map[string]catalog.CameraRecording{}
	for _, c := range list {
		cams[c.CameraID] = c
	}
	st, err := m.storage(ctx)
	if err != nil {
		m.d.Log.Warn("recording storage settings", slog.String("error", err.Error()))
		return nil, false
	}
	jobs := m.jobs(list, m.diskAllows(st))
	m.mu.Lock()
	m.cams = cams
	same := slices.EqualFunc(jobs, m.applied, func(a, b recorder.Job) bool {
		return a.Cam == b.Cam && a.Profile == b.Profile && a.RestreamURL == b.RestreamURL && a.PadLowBitrate == b.PadLowBitrate
	}) && m.applied != nil
	m.mu.Unlock()
	if same {
		return cams, true
	}
	if err := m.d.Recorder.Apply(ctx, jobs); err != nil {
		if ctx.Err() == nil {
			m.d.Log.Warn("recording apply", slog.String("error", err.Error()))
		}
		return cams, true
	}
	if jobs == nil {
		jobs = []recorder.Job{}
	}
	m.mu.Lock()
	m.applied = jobs
	m.mu.Unlock()
	m.d.Log.Info("recording jobs applied", slog.Int("streams", len(jobs)))
	return cams, true
}

// recorderHealth sets component recorder (§13.1): OK while each recorded
// stream whose camera is live writes a part within 3 s and closes a
// segment within 330 s, DEGRADED past either, DOWN when one wrote no part
// for 10 s.
func (m *Manager) recorderHealth(ctx context.Context) {
	m.mu.Lock()
	jobs := slices.Clone(m.applied)
	m.mu.Unlock()
	state, detail := hubv1.ComponentState_COMPONENT_STATE_OK, ""
	for _, j := range jobs {
		if m.d.Live.Status(string(j.Cam), live.ProfileMain).State != live.StateLive {
			continue // a camera_offline gap, not the recorder's fault
		}
		rs := m.d.Recorder.Status(ctx, j.Cam, j.Profile)
		switch {
		case !rs.Running || rs.LastPartAgoMs < 0:
			// Starting: MediaMTX has not written this stream's first part yet.
		case rs.LastPartAgoMs > 10_000:
			state, detail = hubv1.ComponentState_COMPONENT_STATE_DOWN, "no_part"
		case (rs.LastPartAgoMs >= 3000 || rs.LastSegmentAgoMs >= 330_000) && state == hubv1.ComponentState_COMPONENT_STATE_OK:
			state, detail = hubv1.ComponentState_COMPONENT_STATE_DEGRADED, "slow"
		}
	}
	m.health("recorder", state, detail)
}

// watchOffline opens a camera_offline gap for each recorded stream that has
// been down for offlineAfter, from when it went down, and closes it when
// the recorder writes the stream's next part.
func (m *Manager) watchOffline(ctx context.Context, now time.Time) {
	m.mu.Lock()
	cams := map[string]bool{}
	for _, j := range m.applied {
		cams[string(j.Cam)] = true
	}
	for cam, s := range m.offline {
		if !cams[cam] {
			delete(m.offline, cam)
			if s.gapOpen {
				m.closeGap(ctx, cam, now)
			}
		}
	}
	for cam := range cams {
		s := m.offline[cam]
		if s == nil {
			s = &offlineState{}
			m.offline[cam] = s
		}
		m.step(ctx, cam, s, now)
	}
	m.mu.Unlock()
}

// step moves one stream's outage on at now.
func (m *Manager) step(ctx context.Context, cam string, s *offlineState, now time.Time) {
	if m.d.Live.Status(cam, live.ProfileMain).State != live.StateLive {
		if !s.seenLive {
			return // down since the start: the recorder's restart gap covers it
		}
		if s.downSince.IsZero() {
			s.downSince, s.liveAgain = now, time.Time{}
		}
		if !s.gapOpen && now.Sub(s.downSince) >= offlineAfter {
			g := catalog.Gap{Cam: cam, Profile: string(recorder.ProfileMain), StartMs: s.downSince.UnixMilli(), Reason: catalog.GapCameraOffline}
			if err := m.d.Catalog.PutGap(ctx, g); err != nil {
				m.d.Log.Warn("recording camera_offline gap", slog.String("camera_id", cam), slog.String("error", err.Error()))
				return
			}
			s.gapOpen = true
			m.d.Log.Info("camera offline", slog.String("camera_id", cam))
		}
		return
	}
	s.seenLive, s.downSince = true, time.Time{}
	if !s.gapOpen {
		return
	}
	if s.liveAgain.IsZero() {
		s.liveAgain = now
	}
	rs := m.d.Recorder.Status(ctx, recorder.CameraID(cam), recorder.ProfileMain)
	grew := now.Add(-time.Duration(rs.LastPartAgoMs) * time.Millisecond)
	var at time.Time
	switch {
	case rs.LastPartAgoMs >= 0 && !grew.Before(s.liveAgain):
		at = grew
	case now.Sub(s.liveAgain) >= resumeWait:
		at = s.liveAgain
	default:
		return
	}
	if !m.closeGap(ctx, cam, at) {
		return // tried again at the next tick
	}
	s.gapOpen, s.liveAgain = false, time.Time{}
}

// closeGap closes cam's open gap at at, and reports whether it did.
func (m *Manager) closeGap(ctx context.Context, cam string, at time.Time) bool {
	if err := m.d.Catalog.CloseGap(ctx, cam, string(recorder.ProfileMain), at.UnixMilli()); err != nil {
		m.d.Log.Warn("recording close gap", slog.String("camera_id", cam), slog.String("error", err.Error()))
		return false
	}
	m.d.Log.Info("camera back online", slog.String("camera_id", cam))
	return true
}

// indexLoop indexes each closed segment once (§8.4 step 2).
func (m *Manager) indexLoop(ctx context.Context) {
	for sc := range m.d.Recorder.Closed(ctx) {
		m.index(ctx, sc)
		if sc.Profile == recorder.ProfileMain {
			m.thumb(ctx, string(sc.Cam), "segment") // the next segment's start
		}
		m.markClosed(ctx, closedSegment{cam: string(sc.Cam), startMs: sc.StartMs, endMs: sc.EndMs})
	}
}

// closedSegment is a closed segment's camera and span.
type closedSegment struct {
	cam            string
	startMs, endMs int64
}

func (m *Manager) index(ctx context.Context, sc recorder.SegmentClosed) {
	if sc.Encrypted {
		return // Phase 1 records in clear
	}
	rel, err := filepath.Rel(m.d.RecDir, sc.Path)
	if err != nil || !filepath.IsLocal(rel) {
		m.d.Log.Warn("recording index: the segment is not under rec/")
		return
	}
	rel = filepath.ToSlash(rel)
	idx, err := recorder.IndexSegment(sc.Path)
	if err == nil {
		err = m.d.Catalog.SetSegmentIndex(ctx, rel, idx)
	}
	if err != nil {
		m.d.Log.Warn("recording index", slog.String("segment", rel), slog.String("error", err.Error()))
	}
}
