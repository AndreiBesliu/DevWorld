package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recording"
	"github.com/google/uuid"
)

// recordOptions are serve's recording flags.
type recordOptions struct {
	off      bool   // --no-record
	mediamtx string // --mediamtx: the fork's binary, next to ipcam-hub by default
	// segmentSecs and sdCard are for the tests: shorter segments, and rec/
	// taken for an SD card (T40).
	segmentSecs int
	sdCard      bool
}

// defaultMediaMTX is the fork's binary next to this executable.
func defaultMediaMTX() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	name := "mediamtx"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(self), name), nil
}

// recordingParts are serve's recording: the restream, the recorder and the
// manager (§4.2, §4.5).
type recordingParts struct {
	restream *live.Restream
	rec      recorder.Recorder
	mgr      *recording.Manager
	cancel   context.CancelFunc
	done     sync.WaitGroup
}

// startRecording starts the restream on the live gateway, the recorder
// (whose reconcile runs first, HUB-09) and the manager's loops.
func (h *hubd) startRecording(ctx context.Context, o recordOptions) (step string, err error) {
	if o.off {
		return "", nil
	}
	bin := o.mediamtx
	if bin == "" {
		if bin, err = defaultMediaMTX(); err != nil {
			return "recorder", err
		}
	}
	if _, err := os.Stat(bin); err != nil {
		return "recorder", fmt.Errorf("the MediaMTX fork: %w", err)
	}
	r := &recordingParts{}
	h.recording = r
	if r.restream, err = live.NewRestream(h.live, h.log); err != nil {
		return "restream", err
	}
	obs := &recObserver{log: h.log}
	rc := recorder.Config{BinaryPath: bin, RunDir: h.layout.Run, RecDir: h.layout.Rec, Catalog: h.cat, Observer: obs}
	recCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.cancel = cancel
	rec, report, err := recorder.New(recCtx, rc)
	if err != nil {
		if errors.Is(err, recorder.ErrReconcileAborted) {
			// The disk holds less than half of the catalog's segments: a
			// swapped or empty disk. Nothing changed; the owner decides.
			h.comps.Set("recorder", hubv1.ComponentState_COMPONENT_STATE_DOWN, "reconcile_aborted")
			h.raiseAlert(ctx, "reconcile_aborted")
			h.log.Error("recording not started: reconcile aborted")
			return "", nil
		}
		return "recorder", err
	}
	r.rec = rec
	h.log.Info("reconciled", slog.Int("finalized", report.Finalized), slog.Int("truncated", report.Truncated),
		slog.Int("lost_tails", report.LostTails))
	sdCard := func() bool { return health.IsSdCard("/proc/self/mountinfo", h.layout.Rec) }
	if o.sdCard {
		sdCard = func() bool { return true }
	}
	r.mgr = recording.New(recording.Deps{
		Catalog: h.cat, Recorder: rec, Live: h.live, Restream: r.restream, RecDir: h.layout.Rec, SegmentSecs: o.segmentSecs,
		StateDir: h.layout.State, SDCard: sdCard, EventSources: h.cams.EventSources,
		Health: h.comps.Set, Config: h.cfg, Audit: audit.Writer{}, Storage: recording.StoredStorage(h.cat), Log: h.log,
		Snapshot: h.cams.Snapshot, ThumbsDir: h.layout.Thumbs, FreeExports: h.freeExports,
	})
	obs.mgr.Store(r.mgr)
	h.comps.Set("recorder", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	r.done.Go(func() { r.mgr.Run(recCtx) })
	return "", nil
}

// stop stops the manager, then the recorder (MediaMTX writes its last
// parts and the hub_stopped gaps), then the restream.
func (r *recordingParts) stop() {
	if r == nil {
		return
	}
	if r.cancel != nil {
		r.cancel()
	}
	r.done.Wait()
	if r.rec != nil {
		// Closed closes once the recorder has stopped.
		for range r.rec.Closed(context.Background()) {
		}
	}
	if r.restream != nil {
		r.restream.Close()
	}
}

// raiseAlert opens an alert of the hub of kind, unless one is open.
func (h *hubd) raiseAlert(ctx context.Context, kind string) {
	id, err := uuid.NewV7()
	if err == nil {
		_, err = h.cat.RaiseAlert(ctx, id.String(), kind, "", time.Now().UnixMilli())
	}
	if err != nil {
		h.log.Warn("alert not raised", slog.String("kind", kind), slog.Any("error", err))
	}
}

// userInfo matches the user info of a URL in MediaMTX's log.
var userInfo = regexp.MustCompile(`([a-z]+://)[^/@\s]*@`)

// ioErrorTexts are the texts of an I/O error on rec/ in MediaMTX's log or
// the recorder's errors.
var ioErrorTexts = []string{"input/output error", "read-only file system"}

func isIOError(text string) bool {
	text = strings.ToLower(text)
	for _, s := range ioErrorTexts {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}

// recObserver logs the recorder's events, with no user info, and gives the
// I/O errors to the manager.
type recObserver struct {
	log *slog.Logger
	// mgr is set once the manager exists; the recorder calls the observer
	// from its own goroutines before that.
	mgr atomic.Pointer[recording.Manager]
}

func (o *recObserver) ChildRestarted(time.Time) { o.log.Warn("mediamtx restarted") }

func (o *recObserver) ChildLog(line string) {
	if m := o.mgr.Load(); m != nil && isIOError(line) {
		m.IOError(context.Background())
	}
	if strings.Contains(line, " ERR ") || strings.Contains(line, " WAR ") {
		o.log.Warn("mediamtx", slog.String("line", userInfo.ReplaceAllString(line, "$1")))
	}
}

// FirstPart logs a stream that records, and takes a thumbnail when a main
// segment starts (T18).
func (o *recObserver) FirstPart(cam recorder.CameraID, p recorder.Profile, _ time.Time) {
	o.log.Info("recording", slog.String("camera_id", string(cam)), slog.String("profile", string(p)))
	if m := o.mgr.Load(); m != nil && p == recorder.ProfileMain {
		m.SegmentStarted(context.Background(), string(cam))
	}
}

// freeExports is the emergency cleanup's first step: the finished exports.
func (h *hubd) freeExports(ctx context.Context) int64 {
	if h.playback == nil {
		return 0
	}
	return h.playback.export.FreeSpace(ctx)
}

func (o *recObserver) Verified(r recorder.ReconcileReport) {
	if r.Unreadable+r.TornParts+r.CatalogMismatches > 0 {
		o.log.Warn("verification", slog.Int("unreadable", r.Unreadable), slog.Int("torn_parts", r.TornParts),
			slog.Int("catalog_mismatches", r.CatalogMismatches))
	}
}

func (o *recObserver) Gap(g catalog.Gap) {
	o.log.Info("gap", slog.String("camera_id", g.Cam), slog.String("profile", g.Profile), slog.String("reason", string(g.Reason)),
		slog.Int64("start_ms", g.StartMs), slog.Int64("end_ms", g.EndMs))
}

func (o *recObserver) Error(err error) {
	if m := o.mgr.Load(); m != nil && isIOError(err.Error()) {
		m.IOError(context.Background())
	}
	o.log.Warn("recorder", slog.String("error", userInfo.ReplaceAllString(err.Error(), "$1")))
}
