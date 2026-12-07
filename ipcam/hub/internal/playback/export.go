package playback

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
	"github.com/google/uuid"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// The MP4 export (§8.5 step 6): a range of a camera's main stream written
// once, straight to exports/, as an MP4 with its moov first. It starts on
// the keyframe at or before the asked start and stops at the asked end, or
// earlier at a gap or a change of codec (no stitching of different inits
// in Phase 1). One export runs at a time; the others queue. A finished
// export is deleted 24 h later, or earlier by the emergency cleanup.

// The export's limits.
const (
	// MaxExportBytes bounds an export's estimated size: 4 GiB, less a
	// margin for the moov, since an MP4's mdat offsets are 32-bit.
	MaxExportBytes = 4<<30 - 16<<20
	// ExportKeep is how long a finished export can be downloaded.
	ExportKeep = 24 * time.Hour
	// maxQueued bounds the queued exports.
	maxQueued = 16
	// exportOverhead is added to the parts' bytes for the estimate.
	exportOverhead = 64 << 10
	// progressStep is how many bytes are written between progress
	// notices.
	progressStep = 1 << 20
)

// The exporter's errors.
var (
	ErrExportTooLarge  = errors.New("playback: the export would be larger than 4 GiB")
	ErrDiskFull        = errors.New("playback: too little free space for the export")
	ErrExportNotFound  = errors.New("playback: no such export")
	ErrExportNotReady  = errors.New("playback: the export is not finished")
	ErrTooManyExports  = errors.New("playback: too many queued exports")
	errExportCancelled = errors.New("playback: the hub stopped during the export")
)

// ExportDeps are what an Exporter reads and writes.
type ExportDeps struct {
	Catalog *catalog.DB
	RecDir  string // <data>/rec
	Dir     string // <data>/exports
	Now     func() time.Time
	// DiskFree is the free bytes of the volume of dir.
	DiskFree func(dir string) (int64, error)
	// Name is a camera's name, for the saved file's name; "" for none.
	Name func(ctx context.Context, cam string) string
	Log  *slog.Logger
}

// Exporter runs the exports.
type Exporter struct {
	d        ExportDeps
	queue    chan string
	maxBytes int64 // MaxExportBytes; tests lower it

	mu      sync.Mutex
	jobs    map[string]*exportJob // the queued and running ones, and those ended since the start
	changed chan struct{}         // closed and replaced at each change
	failed  time.Time             // the last failure
}

// exportJob is an export the hub knows the plan and progress of.
type exportJob struct {
	id, device string
	plan       exportPlan
	state      string
	written    int64
}

// exportPlan is what an export writes: whole parts of contiguous
// segments with one init.
type exportPlan struct {
	cam                string
	askedFrom, askedTo int64
	fromMs, toMs       int64 // the exported range
	segs               []planSegment
	estimate           int64
	fileName           string
}

type planSegment struct {
	path  string
	parts map[int64]bool // the moof offsets of the parts written
}

// ExportProgress is an export's state.
type ExportProgress struct {
	State             string // catalog.ExportQueued …
	Written, Estimate int64
	FileName          string
	FromMs, ToMs      int64 // the exported range
	ExpiresMs         int64 // 0 until it ends
}

// NewExporter returns an exporter; Run runs it.
func NewExporter(d ExportDeps) *Exporter {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Name == nil {
		d.Name = func(context.Context, string) string { return "" }
	}
	return &Exporter{d: d, maxBytes: MaxExportBytes, queue: make(chan string, maxQueued), jobs: map[string]*exportJob{}, changed: make(chan struct{})}
}

// notify wakes the watchers; the caller holds mu.
func (e *Exporter) notify() {
	close(e.changed)
	e.changed = make(chan struct{})
}

// Create plans an export of cam's [fromMs, toMs) for device and queues it.
// before, when set, runs once the export is accepted and before it is
// queued (its audit, P5): its error refuses the export.
func (e *Exporter) Create(ctx context.Context, device, cam string, fromMs, toMs int64, before func(estimate int64) error) (id string, estimate int64, err error) {
	plan, err := e.plan(ctx, cam, fromMs, toMs)
	if err != nil {
		return "", plan.estimate, err
	}
	if plan.estimate > e.maxBytes {
		return "", plan.estimate, ErrExportTooLarge
	}
	e.mu.Lock()
	pending := plan.estimate
	for _, j := range e.jobs {
		if j.state == catalog.ExportQueued || j.state == catalog.ExportRunning {
			pending += j.plan.estimate - j.written
		}
	}
	e.mu.Unlock()
	if e.d.DiskFree != nil {
		free, err := e.d.DiskFree(e.d.Dir)
		if err != nil {
			return "", plan.estimate, fmt.Errorf("playback: free space: %w", err)
		}
		if float64(free) < 1.1*float64(pending) {
			return "", plan.estimate, ErrDiskFull
		}
	}
	if before != nil {
		if err := before(plan.estimate); err != nil {
			return "", plan.estimate, err
		}
	}
	id = uuid.NewString()
	j := &exportJob{id: id, device: device, plan: plan, state: catalog.ExportQueued}
	if err := e.d.Catalog.PutExport(ctx, catalog.Export{ID: id, Cam: cam, FromMs: plan.fromMs, ToMs: plan.toMs, Path: id + ".mp4",
		State: catalog.ExportQueued, DeviceID: device, CreatedMs: e.d.Now().UnixMilli()}); err != nil {
		return "", plan.estimate, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case e.queue <- id:
	default:
		_ = e.d.Catalog.DeleteExport(context.WithoutCancel(ctx), id)
		return "", plan.estimate, ErrTooManyExports
	}
	e.jobs[id] = j
	e.notify()
	return id, plan.estimate, nil
}

// EventRange is the range of a motion event with its camera's pre-roll and
// post-roll; an open event ends now.
func (e *Exporter) EventRange(ctx context.Context, eventID string) (cam string, fromMs, toMs int64, err error) {
	ev, err := e.d.Catalog.EventByID(ctx, eventID)
	if err != nil {
		return "", 0, 0, ErrExportNotFound
	}
	pre, post := int64(10), int64(10)
	recs, err := e.d.Catalog.CameraRecordings(ctx)
	if err != nil {
		return "", 0, 0, err
	}
	for _, r := range recs {
		if r.CameraID == ev.Cam {
			pre, post = int64(r.PreRollS), int64(r.PostRollS)
		}
	}
	end := ev.EndMs
	if end == 0 {
		end = e.d.Now().UnixMilli()
	}
	return ev.Cam, ev.StartMs - pre*1000, end + post*1000, nil
}

// plan finds the parts of cam's export of [fromMs, toMs).
func (e *Exporter) plan(ctx context.Context, cam string, fromMs, toMs int64) (exportPlan, error) {
	p := exportPlan{cam: cam, askedFrom: fromMs, askedTo: toMs}
	tl, err := e.d.Catalog.Timeline(ctx, cam, fromMs, toMs)
	if err != nil {
		return p, err
	}
	var first *fmp4.Init
	var prevEnd int64
	for _, sp := range tl.Spans {
		seg, path, err := readClosed(ctx, e.d.Catalog, e.d.RecDir, sp)
		if errors.Is(err, fs.ErrNotExist) {
			if len(p.segs) > 0 {
				break // evicted meanwhile: a gap
			}
			continue
		}
		if err != nil {
			if len(p.segs) > 0 {
				break
			}
			e.d.Log.Warn("export: a segment is unreadable", slog.String("segment_id", sp.ID), slog.String("error", err.Error()))
			continue
		}
		if len(p.segs) > 0 && seg.StartMs-prevEnd > gapToleranceMs {
			break // a gap
		}
		in, err := readFMP4Init(path, seg.InitEnd)
		if err != nil {
			e.d.Log.Warn("export: an init is unreadable", slog.String("segment_id", sp.ID), slog.String("error", err.Error()))
			if len(p.segs) > 0 {
				break
			}
			continue
		}
		if first != nil && !sameInit(first, in) {
			break // a codec change
		}
		ps := planSegment{path: path, parts: map[int64]bool{}}
		at := seg.StartMs
		start := -1
		if len(p.segs) == 0 {
			// The keyframe at or before fromMs, else the first after it.
			for i, part := range seg.Parts {
				if part.Key && (at <= fromMs || start < 0) {
					start = i
				}
				if at > fromMs && start >= 0 {
					break
				}
				at += int64(part.DurationMs)
			}
			if start < 0 {
				continue
			}
		} else {
			start = 0
		}
		at = seg.StartMs
		for i, part := range seg.Parts {
			if i < start {
				at += int64(part.DurationMs)
				continue
			}
			if at >= toMs {
				break
			}
			if len(ps.parts) == 0 && len(p.segs) == 0 {
				p.fromMs = at
			}
			ps.parts[part.Off] = true
			p.estimate += part.Size
			if p.estimate > e.maxBytes {
				return p, ErrExportTooLarge // no need to read further
			}
			at += int64(part.DurationMs)
			p.toMs = at
		}
		if len(ps.parts) == 0 {
			break
		}
		if first == nil {
			first = in
		}
		p.segs = append(p.segs, ps)
		prevEnd = seg.StartMs + seg.DurationMs()
		if p.toMs >= toMs {
			break
		}
	}
	if len(p.segs) == 0 {
		return p, ErrNothingRecorded
	}
	p.estimate += exportOverhead
	p.fileName = exportFileName(e.d.Name(ctx, cam), p.fromMs)
	return p, nil
}

// readFMP4Init parses a segment's init with mediacommon, for its codecs.
func readFMP4Init(path string, end int64) (*fmp4.Init, error) {
	f, err := openShared(path)
	if err != nil {
		return nil, stripPath(err)
	}
	defer func() { _ = f.Close() }()
	if end <= 0 || end > maxBody {
		return nil, fmt.Errorf("playback: an init of %d bytes", end)
	}
	b := make([]byte, end)
	if _, err := f.ReadAt(b, 0); err != nil {
		return nil, stripPath(err)
	}
	var in fmp4.Init
	if err := in.Unmarshal(bytes.NewReader(withoutUdta(b))); err != nil {
		return nil, fmt.Errorf("playback: an init: %w", err)
	}
	return &in, nil
}

// withoutUdta is an init without the moov's udta, which MediaMTX writes
// (its start time) and mediacommon cannot read.
func withoutUdta(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for off := 0; off+8 <= len(b); {
		n := int(binary.BigEndian.Uint32(b[off:]))
		if n < 8 || off+n > len(b) {
			return b
		}
		box := b[off : off+n]
		if string(box[4:8]) == "moov" {
			moov := append([]byte(nil), box[:8]...)
			for c := 8; c+8 <= len(box); {
				cn := int(binary.BigEndian.Uint32(box[c:]))
				if cn < 8 || c+cn > len(box) {
					return b
				}
				if string(box[c+4:c+8]) != "udta" {
					moov = append(moov, box[c:c+cn]...)
				}
				c += cn
			}
			binary.BigEndian.PutUint32(moov, uint32(len(moov))) //nolint:gosec // at most maxBody
			box = moov
		}
		out = append(out, box...)
		off += n
	}
	return out
}

// sameInit reports whether two inits have the same tracks and codecs.
func sameInit(a, b *fmp4.Init) bool {
	if len(a.Tracks) != len(b.Tracks) {
		return false
	}
	for i := range a.Tracks {
		x, y := a.Tracks[i], b.Tracks[i]
		if x.ID != y.ID || x.TimeScale != y.TimeScale || !reflect.DeepEqual(x.Codec, y.Codec) {
			return false
		}
	}
	return true
}

// exportFileName is "<name> YYYY-MM-DD HH-MM-SS.mp4" in the hub's time
// zone, without characters a file system refuses.
func exportFileName(name string, fromMs int64) string {
	name = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) || r < 0x20 {
			return -1
		}
		return r
	}, strings.TrimSpace(name))
	if name == "" {
		name = "Camera"
	}
	return name + " " + time.UnixMilli(fromMs).Local().Format("2006-01-02 15-04-05") + ".mp4"
}

// Run runs the queued exports one at a time and deletes the expired ones
// until ctx is done. At its start it fails the exports a stop interrupted
// and deletes files no export names.
func (e *Exporter) Run(ctx context.Context) {
	e.recover(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				e.DeleteExpired(ctx)
			}
		}
	})
	e.DeleteExpired(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-e.queue:
			e.run(ctx, id)
		}
	}
}

// recover fails the exports left queued or running by a stop, and
// deletes their files and any file without an export.
func (e *Exporter) recover(ctx context.Context) {
	list, err := e.d.Catalog.Exports(ctx)
	if err != nil {
		e.d.Log.Warn("export: list", slog.String("error", err.Error()))
		return
	}
	named := map[string]bool{}
	now := e.d.Now().UnixMilli()
	for _, x := range list {
		if x.State == catalog.ExportQueued || x.State == catalog.ExportRunning {
			e.mu.Lock()
			_, live := e.jobs[x.ID]
			e.mu.Unlock()
			if live {
				named[x.Path] = true
				continue
			}
			x.State, x.FinishedMs, x.Bytes = catalog.ExportFailed, now, 0
			if err := e.d.Catalog.PutExport(ctx, x); err != nil {
				e.d.Log.Warn("export: fail an interrupted one", slog.String("error", err.Error()))
			}
			continue
		}
		if x.State == catalog.ExportDone {
			named[x.Path] = true
		}
	}
	entries, err := os.ReadDir(e.d.Dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if !ent.Type().IsRegular() || named[ent.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(e.d.Dir, ent.Name())); err != nil {
			e.d.Log.Warn("export: remove a stray file", slog.String("error", stripPath(err).Error()))
		}
	}
}

// run writes the export id.
func (e *Exporter) run(ctx context.Context, id string) {
	e.mu.Lock()
	j := e.jobs[id]
	if j != nil {
		j.state = catalog.ExportRunning
		e.notify()
	}
	e.mu.Unlock()
	if j == nil {
		return
	}
	row := catalog.Export{ID: id, Cam: j.plan.cam, FromMs: j.plan.fromMs, ToMs: j.plan.toMs, Path: id + ".mp4",
		State: catalog.ExportRunning, DeviceID: j.device, CreatedMs: e.d.Now().UnixMilli()}
	if x, err := e.d.Catalog.ExportByID(ctx, id); err == nil {
		row.CreatedMs = x.CreatedMs
	}
	_ = e.d.Catalog.PutExport(ctx, row)
	size, sum, err := e.write(ctx, j, filepath.Join(e.d.Dir, row.Path))
	e.mu.Lock()
	row.FromMs = j.plan.fromMs // where the first keyframe is
	e.mu.Unlock()
	row.FinishedMs = e.d.Now().UnixMilli()
	if err != nil {
		_ = os.Remove(filepath.Join(e.d.Dir, row.Path))
		row.State = catalog.ExportFailed
		e.d.Log.Warn("export failed", slog.String("export_id", id), slog.String("error", err.Error()))
	} else {
		row.State, row.Bytes, row.SHA256 = catalog.ExportDone, size, sum
	}
	if err := e.d.Catalog.PutExport(context.WithoutCancel(ctx), row); err != nil {
		e.d.Log.Warn("export: its row", slog.String("export_id", id), slog.String("error", err.Error()))
	}
	e.mu.Lock()
	j.state = row.State
	if row.State == catalog.ExportFailed {
		e.failed = e.d.Now()
	} else {
		j.written = size
	}
	e.notify()
	e.mu.Unlock()
}

// write writes j's MP4 to path and returns its size and SHA-256.
func (e *Exporter) write(ctx context.Context, j *exportJob, path string) (int64, []byte, error) {
	pres, files, droppedMs, err := e.presentation(j.plan)
	if droppedMs > 0 {
		e.mu.Lock()
		j.plan.fromMs += droppedMs
		e.notify()
		e.mu.Unlock()
	}
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	if err != nil {
		return 0, nil, err
	}
	if err := os.MkdirAll(e.d.Dir, 0o700); err != nil {
		return 0, nil, stripPath(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: <id>.mp4 under exports/
	if err != nil {
		return 0, nil, stripPath(err)
	}
	h := sha256.New()
	cw := &countingWriter{ctx: ctx, w: io.MultiWriter(f, h), e: e, j: j}
	bw := bufio.NewWriterSize(cw, 256<<10)
	err = pres.Marshal(bw)
	if err == nil {
		err = bw.Flush()
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, nil, stripPath(err)
	}
	_ = syncDir(e.d.Dir)
	return cw.n, h.Sum(nil), nil
}

// presentation is the plan's samples, read lazily from their files, which
// the caller closes. It starts on the first video sync sample: a part
// holds a keyframe, not always as its first sample; droppedMs is the video
// left out before it.
func (e *Exporter) presentation(plan exportPlan) (pres pmp4.Presentation, files []*os.File, droppedMs int64, err error) {
	byID := map[uint32]*pmp4.Track{}
	var dropped uint64
	var vScale uint32
	var video uint32
	var vStart uint64
	vSet := false
	starts := map[uint32]uint64{}
	for _, ps := range plan.segs {
		f, err := openShared(ps.path)
		if err != nil {
			return pres, files, 0, stripPath(err)
		}
		files = append(files, f)
		info, err := f.Stat()
		if err != nil {
			return pres, files, 0, stripPath(err)
		}
		in, err := ReadInit(f, info.Size())
		if err != nil {
			return pres, files, 0, err
		}
		if len(pres.Tracks) == 0 {
			mi, err := readFMP4Init(ps.path, in.End)
			if err != nil {
				return pres, files, 0, err
			}
			video, vScale = in.Video, in.Timescale
			for _, t := range mi.Tracks {
				id := uint32(t.ID) //nolint:gosec // a track ID
				tr := &pmp4.Track{ID: t.ID, TimeScale: t.TimeScale, Codec: t.Codec}
				byID[id] = tr
				if id == video {
					pres.Tracks = append([]*pmp4.Track{tr}, pres.Tracks...)
				} else {
					pres.Tracks = append(pres.Tracks, tr)
				}
			}
		}
		file := f
		err = in.EachPart(f, info.Size(), func(p Part) bool {
			if !ps.parts[p.Off] {
				return true
			}
			for _, s := range p.Samples {
				tr := byID[s.Track]
				if tr == nil || s.Size > 1<<30 {
					continue
				}
				if s.Track == video && !vSet {
					if !s.Sync {
						dropped += uint64(s.Duration)
						continue
					}
					vStart, vSet = s.Time, true
				}
				if _, ok := starts[s.Track]; !ok {
					starts[s.Track] = s.Time
				}
				off, size := s.Off, s.Size
				tr.Samples = append(tr.Samples, &pmp4.Sample{Duration: s.Duration, PTSOffset: s.CTO, IsNonSyncSample: !s.Sync,
					PayloadSize: uint32(size), //nolint:gosec // at most 1 GiB
					GetPayload: func() ([]byte, error) {
						b := make([]byte, size)
						_, err := file.ReadAt(b, off)
						return b, err
					}})
			}
			return true
		})
		if err != nil && !errors.Is(err, ErrPastEnd) {
			return pres, files, 0, err
		}
	}
	if !vSet {
		return pres, files, 0, ErrNothingRecorded
	}
	vTrack := byID[video]
	// The other tracks start where their first sample falls from the
	// video's first; samples before it are dropped.
	keep := pres.Tracks[:0]
	for _, tr := range pres.Tracks {
		if tr == vTrack {
			keep = append(keep, tr)
			continue
		}
		id := uint32(tr.ID) //nolint:gosec // a track ID
		t := starts[id]
		// The video's start in this track's timescale.
		v := vStart * uint64(tr.TimeScale) / uint64(vTrack.TimeScale)
		for len(tr.Samples) > 0 && t < v {
			t += uint64(tr.Samples[0].Duration)
			tr.Samples = tr.Samples[1:]
		}
		if len(tr.Samples) == 0 {
			continue
		}
		tr.TimeOffset = int32(min(t-v, 1<<30)) //nolint:gosec // bounded
		keep = append(keep, tr)
	}
	pres.Tracks = keep
	return pres, files, int64(dropped * 1000 / uint64(max(vScale, 1))), nil //nolint:gosec // G115: the durations of part of one segment
}

// countingWriter counts an export's bytes, stops it when ctx is done and
// notifies its progress.
type countingWriter struct {
	ctx     context.Context //nolint:containedctx // the run's
	w       io.Writer
	e       *Exporter
	j       *exportJob
	n, last int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, errExportCancelled
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	if c.n-c.last >= progressStep {
		c.last = c.n
		c.e.mu.Lock()
		c.j.written = c.n
		c.e.notify()
		c.e.mu.Unlock()
	}
	return n, err
}

// Progress returns the export id's progress.
func (e *Exporter) Progress(ctx context.Context, id string) (ExportProgress, error) {
	p, _, err := e.progress(ctx, id)
	return p, err
}

func (e *Exporter) progress(ctx context.Context, id string) (ExportProgress, <-chan struct{}, error) {
	e.mu.Lock()
	j, ok := e.jobs[id]
	var p ExportProgress
	if ok {
		p = ExportProgress{State: j.state, Written: j.written, Estimate: j.plan.estimate, FileName: j.plan.fileName, FromMs: j.plan.fromMs, ToMs: j.plan.toMs}
	}
	changed := e.changed
	e.mu.Unlock()
	x, err := e.d.Catalog.ExportByID(ctx, id)
	if errors.Is(err, catalog.ErrNoExport) {
		return p, changed, ErrExportNotFound
	}
	if err != nil {
		return p, changed, err
	}
	if !ok {
		p = ExportProgress{State: x.State, Written: x.Bytes, Estimate: x.Bytes, FromMs: x.FromMs, ToMs: x.ToMs,
			FileName: exportFileName(e.d.Name(ctx, x.Cam), x.FromMs)}
	}
	if x.FinishedMs > 0 && (x.State == catalog.ExportDone || x.State == catalog.ExportFailed) {
		// The row is final: the job read above may predate it (its start
		// not yet moved to the first keyframe).
		p.State, p.FromMs, p.ToMs = x.State, x.FromMs, x.ToMs
		p.ExpiresMs = x.FinishedMs + ExportKeep.Milliseconds()
		if x.State == catalog.ExportDone {
			p.Written = x.Bytes
		}
	}
	return p, changed, nil
}

// Watch calls send with the export id's progress at each change until it
// ends, send fails or ctx is done.
func (e *Exporter) Watch(ctx context.Context, id string, send func(ExportProgress) error) error {
	var last ExportProgress
	first := true
	for {
		p, changed, err := e.progress(ctx, id)
		if err != nil {
			return err
		}
		if first || p != last {
			if err := send(p); err != nil {
				return err
			}
			first, last = false, p
		}
		if p.State == catalog.ExportDone || p.State == catalog.ExportFailed {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// Open opens a finished export: its file, size and SHA-256.
func (e *Exporter) Open(ctx context.Context, id string) (*os.File, int64, []byte, error) {
	x, err := e.d.Catalog.ExportByID(ctx, id)
	if errors.Is(err, catalog.ErrNoExport) {
		return nil, 0, nil, ErrExportNotFound
	}
	if err != nil {
		return nil, 0, nil, err
	}
	if x.State != catalog.ExportDone {
		return nil, 0, nil, ErrExportNotReady
	}
	if !filepath.IsLocal(x.Path) {
		return nil, 0, nil, ErrExportNotFound
	}
	f, err := openShared(filepath.Join(e.d.Dir, x.Path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil, ErrExportNotFound
	}
	if err != nil {
		return nil, 0, nil, stripPath(err)
	}
	return f, x.Bytes, x.SHA256, nil
}

// DeleteExpired deletes the exports that ended ExportKeep ago.
func (e *Exporter) DeleteExpired(ctx context.Context) {
	e.deleteBefore(ctx, e.d.Now().Add(-ExportKeep).UnixMilli())
}

// FreeSpace is the emergency cleanup's first step (F1-04): it deletes
// every finished export, oldest first, and returns the bytes freed.
func (e *Exporter) FreeSpace(ctx context.Context) int64 {
	return e.deleteBefore(ctx, e.d.Now().UnixMilli()+1)
}

func (e *Exporter) deleteBefore(ctx context.Context, beforeMs int64) int64 {
	list, err := e.d.Catalog.ExpiredExports(ctx, beforeMs)
	if err != nil {
		e.d.Log.Warn("export: expired", slog.String("error", err.Error()))
		return 0
	}
	var freed int64
	for _, x := range list {
		if filepath.IsLocal(x.Path) {
			if err := os.Remove(filepath.Join(e.d.Dir, x.Path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				e.d.Log.Warn("export: delete", slog.String("export_id", x.ID), slog.String("error", stripPath(err).Error()))
				continue
			}
		}
		if err := e.d.Catalog.DeleteExport(ctx, x.ID); err != nil {
			e.d.Log.Warn("export: delete its row", slog.String("export_id", x.ID), slog.String("error", err.Error()))
			continue
		}
		freed += x.Bytes
		e.mu.Lock()
		delete(e.jobs, x.ID)
		e.mu.Unlock()
	}
	return freed
}

// FailedRecently reports whether an export failed in the last hour, for
// component playback.
func (e *Exporter) FailedRecently() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.failed.IsZero() && e.d.Now().Sub(e.failed) < time.Hour
}

// syncDir fsyncs dir, so that a new file keeps its name after a power
// cut. Windows has no directory fsync: NTFS journals the entries.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir) //nolint:gosec // G304: under the data folder
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
