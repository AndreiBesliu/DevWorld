package recording

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
)

const cam1 = "11111111-1111-4111-8111-111111111111"

type fakeRecorder struct {
	mu      sync.Mutex
	applied [][]recorder.Job
	stopped []catalog.GapReason
	closed  chan recorder.SegmentClosed
	status  recorder.RecStatus
}

func (f *fakeRecorder) Apply(_ context.Context, jobs []recorder.Job) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, jobs)
	return nil
}

func (f *fakeRecorder) Stop(_ context.Context, _ recorder.CameraID, _ recorder.Profile, reason catalog.GapReason) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, reason)
	return nil
}

func (f *fakeRecorder) lastJobs() []recorder.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.applied) == 0 {
		return nil
	}
	return f.applied[len(f.applied)-1]
}

func (f *fakeRecorder) Closed(context.Context) <-chan recorder.SegmentClosed { return f.closed }

func (f *fakeRecorder) Status(context.Context, recorder.CameraID, recorder.Profile) recorder.RecStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeRecorder) setStatus(s recorder.RecStatus) {
	f.mu.Lock()
	f.status = s
	f.mu.Unlock()
}

type fakeLive struct {
	mu      sync.Mutex
	streams map[string]live.State
}

func (f *fakeLive) Status(cam string, _ live.Profile) live.StreamStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return live.StreamStatus{State: f.streams[cam]}
}

func (f *fakeLive) Stream(cam string, _ live.Profile) (live.Stream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.streams[cam]; !ok {
		return nil, live.ErrUnknownStream
	}
	return nil, nil //nolint:nilnil // the manager only asks whether the stream is applied
}

func (f *fakeLive) set(cam string, s live.State) {
	f.mu.Lock()
	f.streams[cam] = s
	f.mu.Unlock()
}

type fakeRestream struct{}

func (fakeRestream) URL(cam string, p live.Profile) string { return "rtsp://127.0.0.1:1/" + cam + "/" + string(p) }

func openCatalog(t *testing.T) *catalog.DB {
	t.Helper()
	db, err := catalog.Open(t.Context(), filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func addCamera(t *testing.T, db *catalog.DB, id, mode string) {
	t.Helper()
	if err := db.WithTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO cameras (id, name, host, source, mode, created_ms) VALUES (?, 'x', 'h', 'onvif', ?, 1)", id, mode)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func newTestManager(t *testing.T) (*Manager, *fakeRecorder, *fakeLive, *catalog.DB) {
	t.Helper()
	db := openCatalog(t)
	rec := &fakeRecorder{closed: make(chan recorder.SegmentClosed, 4), status: recorder.RecStatus{LastPartAgoMs: -1, LastSegmentAgoMs: -1}}
	lv := &fakeLive{streams: map[string]live.State{}}
	m := New(Deps{Catalog: db, Recorder: rec, Live: lv, Restream: fakeRestream{}, RecDir: t.TempDir(),
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		DiskSpace: func(string) (int64, int64, error) { return 900 << 30, 1000 << 30, nil },
		SDCard:    func() bool { return false }, ReadOnly: func() bool { return false }})
	return m, rec, lv, db
}

// TestManager_AppliesJobs: a live continuous camera records its main
// stream; the jobs go to the recorder only when they change, and a closed
// SD card gate takes them all out.
func TestManager_AppliesJobs(t *testing.T) {
	m, rec, lv, db := newTestManager(t)
	addCamera(t, db, cam1, catalog.ModeContinuous)
	addCamera(t, db, "c2", catalog.ModeOff)
	lv.set(cam1, live.StateDown)
	lv.set("c2", live.StateLive)
	onCard := false
	m.d.SDCard = func() bool { return onCard }
	m.applyJobs(t.Context())
	m.applyJobs(t.Context())
	onCard = true
	m.checkMount(t.Context())
	m.applyJobs(t.Context())
	if len(rec.applied) != 2 {
		t.Fatalf("%d applies; want 2", len(rec.applied))
	}
	if j := rec.applied[0]; len(j) != 1 || j[0].Cam != cam1 || j[0].Profile != recorder.ProfileMain || j[0].Scope != nil || !j[0].PadLowBitrate {
		t.Fatalf("first jobs %+v", j)
	}
	if len(rec.applied[1]) != 0 {
		t.Fatalf("jobs with the gate closed: %+v", rec.applied[1])
	}
}

// TestManager_IndexesSegment: a closed segment gets its codec, SHA-256 and
// a part index that decodes to its key frames.
func TestManager_IndexesSegment(t *testing.T) {
	m, rec, _, db := newTestManager(t)
	data := fixtureFMP4(t, 3, map[int]bool{1: true})
	rel := cam1 + "/main/2026-12-06/a.mp4"
	path := filepath.Join(m.d.RecDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.PutSegment(t.Context(), catalog.Segment{Cam: cam1, Profile: "main", Path: rel, StartMs: 1, EndMs: 3001,
		Bytes: int64(len(data)), State: catalog.StateComplete}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { m.indexLoop(ctx); close(done) }()
	rec.closed <- recorder.SegmentClosed{Cam: cam1, Profile: recorder.ProfileMain, Path: path, StartMs: 1, EndMs: 3001}
	deadline := time.Now().Add(5 * time.Second)
	var idx catalog.SegmentIndex
	for time.Now().Before(deadline) {
		var err error
		if idx, err = db.GetSegmentIndex(t.Context(), rel); err != nil {
			t.Fatal(err)
		}
		if idx.Codec != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(rec.closed)
	<-done
	cancel()
	sum := sha256.Sum256(data)
	if idx.Codec != "h264" || !bytes.Equal(idx.SHA256, sum[:]) {
		t.Fatalf("codec %q sha %x", idx.Codec, idx.SHA256)
	}
	var keys []bool
	for _, p := range idx.Parts {
		keys = append(keys, p.Key)
	}
	if !slices.Equal(keys, []bool{true, false, true}) {
		t.Fatalf("part keys %v; want [true false true]", keys)
	}
}

// TestManager_CameraOfflineGap: a recorded stream down for 30 s gets one
// camera_offline gap of about 30 s, closed by the recorder's next part
// (HUB-08); a stream down for less than 10 s gets none.
func TestManager_CameraOfflineGap(t *testing.T) {
	m, rec, lv, db := newTestManager(t)
	addCamera(t, db, cam1, catalog.ModeContinuous)
	lv.set(cam1, live.StateLive)
	m.applyJobs(t.Context())
	t0 := time.UnixMilli(1_800_000_000_000)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	for s := range 5 {
		m.watchOffline(t.Context(), at(s))
	}
	// A 5 s blip: no gap.
	lv.set(cam1, live.StateDown)
	for s := 5; s < 10; s++ {
		m.watchOffline(t.Context(), at(s))
	}
	lv.set(cam1, live.StateLive)
	m.watchOffline(t.Context(), at(10))
	// 30 s down.
	lv.set(cam1, live.StateDown)
	for s := 20; s < 50; s++ {
		m.watchOffline(t.Context(), at(s))
	}
	gaps, err := db.Gaps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 1 || gaps[0].EndMs != 0 || gaps[0].StartMs != at(20).UnixMilli() || gaps[0].Reason != catalog.GapCameraOffline {
		t.Fatalf("gaps while down: %+v", gaps)
	}
	// Back; the recorder's part grows 1 s later.
	lv.set(cam1, live.StateLive)
	m.watchOffline(t.Context(), at(50))
	rec.setStatus(recorder.RecStatus{LastPartAgoMs: 9000, LastSegmentAgoMs: -1})
	m.watchOffline(t.Context(), at(51))
	if gaps, _ = db.Gaps(t.Context()); gaps[0].EndMs != 0 {
		t.Fatalf("the gap closed on an old part: %+v", gaps)
	}
	rec.setStatus(recorder.RecStatus{LastPartAgoMs: 500, LastSegmentAgoMs: -1})
	m.watchOffline(t.Context(), at(52))
	gaps, err = db.Gaps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 1 || gaps[0].EndMs != at(52).UnixMilli()-500 {
		t.Fatalf("gaps after: %+v", gaps)
	}
	if d := time.Duration(gaps[0].EndMs-gaps[0].StartMs) * time.Millisecond; d < 30*time.Second || d > 33*time.Second {
		t.Fatalf("gap of %v; want ≈ 30 s", d)
	}
}

// fixtureFMP4 is an H.264 fMP4 recording of parts 1 s parts, written as
// MediaMTX writes one; the parts in keyless have no key frame.
func fixtureFMP4(t *testing.T, parts int, keyless map[int]bool) []byte {
	t.Helper()
	sps := []byte{0x67, 0x42, 0xc0, 0x28, 0xd9, 0x00, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04,
		0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc9, 0x20}
	var buf seekablebuffer.Buffer
	init := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: 90000, Codec: &codecs.H264{SPS: sps, PPS: []byte{0x08, 0x06, 0x07, 0x08}}}}}
	if err := init.Marshal(&buf); err != nil {
		t.Fatal(err)
	}
	for p := range parts {
		track := &fmp4.PartTrack{ID: 1, BaseTime: uint64(p) * 90000} //nolint:gosec // small test values
		for s := range 20 {
			track.Samples = append(track.Samples, &fmp4.Sample{Duration: 4500, IsNonSyncSample: s != 0 || keyless[p], Payload: bytes.Repeat([]byte{byte(p)}, 100)})
		}
		if err := (&fmp4.Part{SequenceNumber: uint32(p), Tracks: []*fmp4.PartTrack{track}}).Marshal(&buf); err != nil { //nolint:gosec // small test values
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}
