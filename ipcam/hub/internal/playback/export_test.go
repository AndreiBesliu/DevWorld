package playback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// exportEnv is a playerEnv with an exporter that runs.
type exportEnv struct {
	*playerEnv
	x   *Exporter
	dir string
}

func newExportEnv(t *testing.T, free int64) *exportEnv {
	t.Helper()
	pe := newPlayerEnv(t)
	dir := filepath.Join(t.TempDir(), "exports")
	x := NewExporter(ExportDeps{Catalog: pe.db, RecDir: pe.recDir, Dir: dir, Now: func() time.Time { return pe.now },
		DiskFree: func(string) (int64, error) { return free, nil }, Name: func(context.Context, string) string { return "Poarta/1" }})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); x.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return &exportEnv{playerEnv: pe, x: x, dir: dir}
}

// export creates an export of camA's [from, to) and waits for its end.
func (e *exportEnv) export(t *testing.T, from, to int64) (ExportProgress, []byte) {
	t.Helper()
	id, est, err := e.x.Create(t.Context(), "dev1", camA, from, to, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var last ExportProgress
	if err := e.x.Watch(ctx, id, func(p ExportProgress) error { last = p; return nil }); err != nil {
		t.Fatal(err)
	}
	if last.State != catalog.ExportDone {
		t.Fatalf("export %s ended %+v", id, last)
	}
	f, size, sum, err := e.x.Open(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, size)
	if _, err := f.ReadAt(b, 0); err != nil {
		t.Fatal(err)
	}
	if got := sha256.Sum256(b); !bytes.Equal(got[:], sum) {
		t.Fatal("the stored sha256 is not the file's")
	}
	if size > est {
		t.Errorf("%d bytes, estimated %d", size, est)
	}
	return last, b
}

// topBoxes are an MP4's top-level box types.
func topBoxes(b []byte) []string {
	var out []string
	for len(b) >= 8 {
		n := binary.BigEndian.Uint32(b)
		out = append(out, string(b[4:8]))
		if n < 8 || int(n) > len(b) {
			break
		}
		b = b[n:]
	}
	return out
}

func presentation(t *testing.T, b []byte) pmp4.Presentation {
	t.Helper()
	var p pmp4.Presentation
	if err := p.Unmarshal(bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	return p
}

// videoSeconds is the presentation's video track's duration.
func videoSeconds(p pmp4.Presentation) float64 {
	var d uint64
	for _, s := range p.Tracks[0].Samples {
		d += uint64(s.Duration)
	}
	return float64(d) / float64(p.Tracks[0].TimeScale)
}

// TestExport_MoovFirstKeyframeStart: the moov comes before the mdat, and
// the export starts on the keyframe at or before the asked start.
func TestExport_MoovFirstKeyframeStart(t *testing.T) {
	e := newExportEnv(t, 1<<40)
	e.recordSpec(t, camA, t0, fixtureSpec{payload: 300, parts: []int{12, 12, 12, 12, 12}, keyless: map[int]bool{1: true, 2: true}})
	p, b := e.export(t, t0+2500, t0+4500)
	if got := topBoxes(b); len(got) != 3 || got[0] != "ftyp" || got[1] != "moov" || got[2] != "mdat" {
		t.Fatalf("boxes %v", got)
	}
	if p.FromMs != t0 || p.ToMs != t0+5000 {
		t.Fatalf("range %d..%d", p.FromMs-t0, p.ToMs-t0)
	}
	pres := presentation(t, b)
	if s := pres.Tracks[0].Samples; len(s) != 60 || s[0].IsNonSyncSample {
		t.Fatalf("%d samples, first sync %v", len(s), !s[0].IsNonSyncSample)
	}
	if p.FileName != "Poarta1 "+time.UnixMilli(t0).Local().Format("2006-01-02 15-04-05")+".mp4" {
		t.Fatalf("file name %q", p.FileName)
	}
}

// TestExport_DurationWithinOneSecond: across two contiguous segments, the
// export lasts the asked range ±1 s.
func TestExport_DurationWithinOneSecond(t *testing.T) {
	e := newExportEnv(t, 1<<40)
	e.record(t, camA, t0, 5)
	e.record(t, camA, t0+5000, 5)
	p, b := e.export(t, t0+1000, t0+8000)
	d := videoSeconds(presentation(t, b))
	if d < 6 || d > 8 || p.ToMs != t0+8000 {
		t.Fatalf("%.2f s, to %d", d, p.ToMs-t0)
	}
}

// TestExport_StopsAtGap: an export stops at a gap and says where.
func TestExport_StopsAtGap(t *testing.T) {
	e := newExportEnv(t, 1<<40)
	e.record(t, camA, t0, 5)
	e.record(t, camA, t0+20_000, 5)
	p, b := e.export(t, t0, t0+25_000)
	if p.ToMs != t0+5000 || videoSeconds(presentation(t, b)) != 5 {
		t.Fatalf("to %d", p.ToMs-t0)
	}
	// A codec change stops it too.
	e.recordSpec(t, camA, t0+25_000, fixtureSpec{codec: fixtureH265, payload: 300, parts: []int{12, 12}})
	p, _ = e.export(t, t0+20_000, t0+27_000)
	if p.ToMs != t0+25_000 {
		t.Fatalf("across a codec change: to %d", p.ToMs-t0)
	}
}

// TestExport_TooLargeRefused: an export larger than the limit is refused
// before anything is written.
func TestExport_TooLargeRefused(t *testing.T) {
	e := newExportEnv(t, 1<<40)
	e.record(t, camA, t0, 5)
	e.x.maxBytes = 10_000
	if _, _, err := e.x.Create(t.Context(), "dev1", camA, t0, t0+5000, nil); !errors.Is(err, ErrExportTooLarge) {
		t.Fatalf("got %v", err)
	}
	if list, _ := e.db.Exports(t.Context()); len(list) != 0 {
		t.Fatalf("%d rows", len(list))
	}
	if _, _, err := e.x.Create(t.Context(), "dev1", camA, t0+3_600_000*5, t0+3_600_000*6, nil); !errors.Is(err, ErrNothingRecorded) {
		t.Fatalf("nothing recorded: %v", err)
	}
}

// TestExport_DiskFullRefused: less than 1.1× the estimate free refuses it.
func TestExport_DiskFullRefused(t *testing.T) {
	e := newExportEnv(t, 30_000)
	e.record(t, camA, t0, 5)
	if _, est, err := e.x.Create(t.Context(), "dev1", camA, t0, t0+5000, nil); !errors.Is(err, ErrDiskFull) || est < 27_000 {
		t.Fatalf("got %v, estimate %d", err, est)
	}
}

// TestExport_DeletedAfter24h: an export is kept 24 h after it ended; the
// emergency cleanup deletes the rest at once.
func TestExport_DeletedAfter24h(t *testing.T) {
	e := newExportEnv(t, 1<<40)
	e.record(t, camA, t0, 5)
	p, _ := e.export(t, t0, t0+5000)
	if p.ExpiresMs != e.now.Add(ExportKeep).UnixMilli() {
		t.Fatalf("expires %d", p.ExpiresMs)
	}
	e.export(t, t0, t0+3000)
	files := func() int {
		ents, _ := os.ReadDir(e.dir)
		return len(ents)
	}
	e.x.DeleteExpired(t.Context())
	if files() != 2 {
		t.Fatalf("%d files before 24 h", files())
	}
	e.now = e.now.Add(ExportKeep + time.Minute)
	e.x.DeleteExpired(t.Context())
	if list, _ := e.db.Exports(t.Context()); files() != 0 || len(list) != 0 {
		t.Fatalf("%d files, %d rows after 24 h", files(), len(list))
	}
	e.export(t, t0, t0+5000)
	if freed := e.x.FreeSpace(t.Context()); freed == 0 || files() != 0 {
		t.Fatalf("the emergency cleanup freed %d, left %d files", freed, files())
	}
}

// TestExport_FFprobe: ffprobe reads an export across two segments as one
// H.264 stream of the asked length (FLW-19).
func TestExport_FFprobe(t *testing.T) {
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		if os.Getenv("IPCAM_REQUIRE_FFPROBE") == "1" {
			t.Fatal("ffprobe is required")
		}
		t.Skip("no ffprobe")
	}
	e := newExportEnv(t, 1<<40)
	e.record(t, camA, t0, 5)
	e.record(t, camA, t0+5000, 5)
	_, b := e.export(t, t0, t0+10_000)
	path := filepath.Join(t.TempDir(), "x.mp4")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-v", "error", "-show_entries", "stream=codec_name,duration:format=format_name", "-of", "json", path}
	out, err := exec.CommandContext(t.Context(), ffprobe, args...).Output() //nolint:gosec // G204: the test's
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var probe struct {
		Streams []struct {
			Codec    string `json:"codec_name"`
			Duration string `json:"duration"`
		} `json:"streams"`
		Format struct {
			Name string `json:"format_name"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		t.Fatal(err)
	}
	if len(probe.Streams) != 1 || probe.Streams[0].Codec != "h264" {
		t.Fatalf("probe %s", out)
	}
	if d, err := strconv.ParseFloat(probe.Streams[0].Duration, 64); err != nil || d < 9 || d > 11 {
		t.Fatalf("duration %q", probe.Streams[0].Duration)
	}
}

// TestExport_EventRange: an event's range is its start less the camera's
// pre-roll to its end plus the post-roll.
func TestExport_EventRange(t *testing.T) {
	e := newExportEnv(t, 1<<40)
	if err := e.db.WithTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO cameras (id, name, host, source, created_ms, pre_roll_s, post_roll_s) VALUES (?, 'x', 'h', 'onvif', 1, 5, 15)", camA)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	id, err := e.db.StartMotion(t.Context(), camA, t0+60_000, t0+60_000, 0, "ev1")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.EndMotion(t.Context(), camA, t0+70_000); err != nil {
		t.Fatal(err)
	}
	cam, from, to, err := e.x.EventRange(t.Context(), id)
	if err != nil || cam != camA || from != t0+55_000 || to != t0+85_000 {
		t.Fatalf("%s %d..%d, %v", cam, from-t0, to-t0, err)
	}
	if _, _, _, err := e.x.EventRange(t.Context(), "nope"); !errors.Is(err, ErrExportNotFound) {
		t.Fatalf("an unknown event: %v", err)
	}
}

// TestExport_MediaMTXInit: an init with MediaMTX's udta (its start time)
// is read; mediacommon alone refuses it.
func TestExport_MediaMTXInit(t *testing.T) {
	data := fixture(t, fixtureSpec{parts: []int{12}})
	in, err := ReadInit(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	// moov gets a udta child of a box mediacommon does not know.
	udta := append([]byte{0, 0, 0, 60, 'u', 'd', 't', 'a', 0, 0, 0, 52, 'm', 't', 'x', 'i'}, make([]byte, 44)...)
	moovAt := int(binary.BigEndian.Uint32(data)) // after the ftyp
	moovLen := int(binary.BigEndian.Uint32(data[moovAt:]))
	var b []byte
	b = append(b, data[:moovAt+moovLen]...)
	b = append(b, udta...)
	binary.BigEndian.PutUint32(b[moovAt:], uint32(moovLen+len(udta))) //nolint:gosec // small
	b = append(b, data[moovAt+moovLen:]...)
	var direct fmp4.Init
	if direct.Unmarshal(bytes.NewReader(b[:in.End+int64(len(udta))])) == nil {
		t.Fatal("mediacommon reads the udta now: withoutUdta may go")
	}
	path := writeFixture(t, t.TempDir(), "m.mp4", b)
	mi, err := readFMP4Init(path, in.End+int64(len(udta)))
	if err != nil || len(mi.Tracks) != 1 {
		t.Fatalf("init %+v, %v", mi, err)
	}
}

// TestExport_KeyframeMidPart: a part whose keyframe is not its first
// sample (MediaMTX cuts parts on duration only): the export starts on the
// keyframe, and its range says so.
func TestExport_KeyframeMidPart(t *testing.T) {
	e := newExportEnv(t, 1<<40)
	// Keys at 0 s and at 2.5 s (part 2, sample 6 of 12).
	e.recordSpec(t, camA, t0, fixtureSpec{payload: 300, parts: []int{12, 12, 12, 12, 12}, keyless: map[int]bool{1: true, 3: true, 4: true},
		keyAt: map[int]int{2: 6}})
	p, b := e.export(t, t0+2700, t0+4500)
	if p.FromMs != t0+2500 || p.ToMs != t0+5000 {
		t.Fatalf("range %d..%d; want 2500..5000", p.FromMs-t0, p.ToMs-t0)
	}
	pres := presentation(t, b)
	if s := pres.Tracks[0].Samples; len(s) != 30 || s[0].IsNonSyncSample {
		t.Fatalf("%d samples, first sync %v; want 30, true", len(s), !s[0].IsNonSyncSample)
	}
	if x, err := e.db.ExportByID(t.Context(), mustOnlyExport(t, e)); err != nil || x.FromMs != t0+2500 {
		t.Fatalf("row from %d, %v", x.FromMs-t0, err)
	}
}

func mustOnlyExport(t *testing.T, e *exportEnv) string {
	t.Helper()
	list, err := e.db.Exports(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("%d exports, %v", len(list), err)
	}
	return list[0].ID
}
