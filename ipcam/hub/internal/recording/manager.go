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

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rules"
)

// Recorder is what the manager uses of recorder.Recorder.
type Recorder interface {
	Apply(ctx context.Context, jobs []recorder.Job) error
	Closed(ctx context.Context) <-chan recorder.SegmentClosed
	Status(ctx context.Context, cam recorder.CameraID, p recorder.Profile) recorder.RecStatus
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
	// Disk is what the disk allows now; nil allows recording.
	Disk func() rules.DiskState
	Now  func() time.Time
	Log  *slog.Logger
}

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
	return &Manager{d: d, kick: make(chan struct{}, 1), offline: map[string]*offlineState{}}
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
	var wg sync.WaitGroup
	wg.Go(func() { m.indexLoop(ctx) })
	t := time.NewTicker(tickInterval)
	defer t.Stop()
	for {
		m.applyJobs(ctx)
		m.watchOffline(ctx, m.d.Now())
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-m.kick:
		case <-t.C:
		}
	}
}

// jobs are the recorder's jobs now.
func (m *Manager) jobs(ctx context.Context) ([]recorder.Job, error) {
	cams, err := m.d.Catalog.CameraRecordings(ctx)
	if err != nil {
		return nil, err
	}
	var disk rules.DiskState
	if m.d.Disk != nil {
		disk = m.d.Disk()
	}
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
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// applyJobs gives the recorder the jobs when they changed; a failure is
// tried again at the next tick.
func (m *Manager) applyJobs(ctx context.Context) {
	jobs, err := m.jobs(ctx)
	if err != nil {
		m.d.Log.Warn("recording jobs", slog.String("error", err.Error()))
		return
	}
	m.mu.Lock()
	same := slices.EqualFunc(jobs, m.applied, func(a, b recorder.Job) bool {
		return a.Cam == b.Cam && a.Profile == b.Profile && a.RestreamURL == b.RestreamURL && a.PadLowBitrate == b.PadLowBitrate
	}) && m.applied != nil
	m.mu.Unlock()
	if same {
		return
	}
	if err := m.d.Recorder.Apply(ctx, jobs); err != nil {
		if ctx.Err() == nil {
			m.d.Log.Warn("recording apply", slog.String("error", err.Error()))
		}
		return
	}
	if jobs == nil {
		jobs = []recorder.Job{}
	}
	m.mu.Lock()
	m.applied = jobs
	m.mu.Unlock()
	m.d.Log.Info("recording jobs applied", slog.Int("streams", len(jobs)))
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
	switch {
	case rs.LastPartAgoMs >= 0 && !grew.Before(s.liveAgain):
		m.closeGap(ctx, cam, grew)
	case now.Sub(s.liveAgain) >= resumeWait:
		m.closeGap(ctx, cam, s.liveAgain)
	default:
		return
	}
	s.gapOpen, s.liveAgain = false, time.Time{}
}

func (m *Manager) closeGap(ctx context.Context, cam string, at time.Time) {
	if err := m.d.Catalog.CloseGap(ctx, cam, string(recorder.ProfileMain), at.UnixMilli()); err != nil {
		m.d.Log.Warn("recording close gap", slog.String("camera_id", cam), slog.String("error", err.Error()))
		return
	}
	m.d.Log.Info("camera back online", slog.String("camera_id", cam))
}

// indexLoop indexes each closed segment once (§8.4 step 2).
func (m *Manager) indexLoop(ctx context.Context) {
	for sc := range m.d.Recorder.Closed(ctx) {
		m.index(ctx, sc)
	}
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
