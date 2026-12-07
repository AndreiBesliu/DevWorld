package playback

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
)

const (
	camA = "0193a4b2-7c11-7d2e-9f00-00000000000a"
	camB = "0193a4b2-7c11-7d2e-9f00-00000000000b"
)

// playerEnv is a catalog and rec/ with recorded segments.
type playerEnv struct {
	db     *catalog.DB
	recDir string
	p      *Player
	now    time.Time
	ids    map[string]string // rel path → segment id
}

func newPlayerEnv(t *testing.T) *playerEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := catalog.Open(t.Context(), filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e := &playerEnv{db: db, recDir: filepath.Join(dir, "rec"), now: time.UnixMilli(t0 + 2*3_600_000).UTC(), ids: map[string]string{}}
	e.p = NewPlayer(Deps{Catalog: db, RecDir: e.recDir, Now: func() time.Time { return e.now }})
	return e
}

// segPath is the rel path of cam's segment that starts at ms.
func segPath(cam string, ms int64) string {
	t := time.UnixMilli(ms).UTC()
	return fmt.Sprintf("%s/main/%s/%s_%06d.mp4", cam, t.Format(time.DateOnly), t.Format("150405"), t.Nanosecond()/1000)
}

// record writes cam's segment of parts 1-s parts from ms, its row and its
// index, and returns its rel path.
func (e *playerEnv) record(t *testing.T, cam string, ms int64, parts int) string {
	t.Helper()
	spec := fixtureSpec{payload: 300}
	for range parts {
		spec.parts = append(spec.parts, 12)
	}
	return e.recordSpec(t, cam, ms, spec)
}

// recordSpec is record of spec's recording, of 12-sample parts.
func (e *playerEnv) recordSpec(t *testing.T, cam string, ms int64, spec fixtureSpec) string {
	t.Helper()
	parts := len(spec.parts)
	data := fixture(t, spec)
	rel := segPath(cam, ms)
	abs := filepath.Join(e.recDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.db.PutSegment(t.Context(), catalog.Segment{Cam: cam, Profile: "main", Path: rel, StartMs: ms, EndMs: ms + int64(parts)*1000, Bytes: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	idx, err := recorder.IndexSegment(abs)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.SetSegmentIndex(t.Context(), rel, idx); err != nil {
		t.Fatal(err)
	}
	segs, err := e.db.Segments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range segs {
		e.ids[s.Path] = s.ID
	}
	return rel
}

func (e *playerEnv) file(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.recDir, filepath.FromSlash(rel))) //nolint:gosec // G304: the test's
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestPlayer_ReadRangeEqualsFile: from a time inside the second segment,
// the playlist starts at that segment, start_offset is where the time
// falls, and every range read is the file's bytes.
func TestPlayer_ReadRangeEqualsFile(t *testing.T) {
	e := newPlayerEnv(t)
	e.record(t, camA, t0, 5)
	b := e.record(t, camA, t0+5000, 5)
	c := e.record(t, camA, t0+10_000, 5)
	o, err := e.p.Open(t.Context(), "s1", camA, time.UnixMilli(t0+7_500))
	if err != nil {
		t.Fatal(err)
	}
	if o.StartOffset != 2500*time.Millisecond || o.SegmentStartMs != t0+5000 {
		t.Fatalf("opened %+v", o)
	}
	files := map[string][]byte{segPrefix + e.ids[b]: e.file(t, b), segPrefix + e.ids[c]: e.file(t, c)}
	entries := parsePlaylist(t, o.Playlist)
	if len(entries) != 10 {
		t.Fatalf("%d entries; want 10", len(entries))
	}
	for _, en := range entries {
		var buf bytes.Buffer
		n, err := e.p.ReadRange(t.Context(), o.ID, "s1", en.uri, en.off, en.size, &buf)
		if err != nil || n != en.size {
			t.Fatalf("ReadRange(%s, %d, %d) = %d, %v", en.uri, en.off, en.size, n, err)
		}
		if !bytes.Equal(buf.Bytes(), files[en.uri][en.off:en.off+en.size]) {
			t.Fatalf("%s at %d: the bytes differ from the file's", en.uri, en.off)
		}
	}
	// The map's range too, and a read past the end is cut.
	var buf bytes.Buffer
	if n, err := e.p.ReadRange(t.Context(), o.ID, "s1", segPrefix+e.ids[b], int64(len(files[segPrefix+e.ids[b]]))-10, 100, &buf); err != nil || n != 10 {
		t.Fatalf("a read at the end gave %d, %v; want 10", n, err)
	}
	if !strings.Contains(o.Playlist, "#EXT-X-ENDLIST") {
		t.Error("a playlist an hour old has no end")
	}
}

// TestPlayer_URIOutsidePlaylistRefused: a path, a traversal, another
// camera's segment or another session's playback is not found.
func TestPlayer_URIOutsidePlaylistRefused(t *testing.T) {
	e := newPlayerEnv(t)
	a := e.record(t, camA, t0, 3)
	other := e.record(t, camB, t0, 3)
	o, err := e.p.Open(t.Context(), "s1", camA, time.UnixMilli(t0))
	if err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{"../" + other, a, segPrefix + e.ids[other], segPrefix + e.ids[a] + "/../" + e.ids[other], "/etc/passwd", GapURI} {
		if _, err := e.p.ReadRange(t.Context(), o.ID, "s1", uri, 0, 10, &bytes.Buffer{}); !errors.Is(err, ErrPlaybackNotFound) {
			t.Errorf("ReadRange(%q) = %v; want ErrPlaybackNotFound", uri, err)
		}
	}
	if _, err := e.p.ReadRange(t.Context(), o.ID, "s2", segPrefix+e.ids[a], 0, 10, &bytes.Buffer{}); !errors.Is(err, ErrPlaybackNotFound) {
		t.Errorf("another session's read: %v", err)
	}
}

// TestPlayer_Limits: the 5th playback of a session and the 9th of the hub
// are refused.
func TestPlayer_Limits(t *testing.T) {
	e := newPlayerEnv(t)
	e.record(t, camA, t0, 3)
	open := func(s string) error {
		_, err := e.p.Open(t.Context(), s, camA, time.UnixMilli(t0))
		return err
	}
	for range MaxPerSession {
		if err := open("s1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := open("s1"); !errors.Is(err, ErrTooMany) {
		t.Fatalf("the 5th of a session: %v", err)
	}
	for range MaxOpen - MaxPerSession {
		if err := open("s2"); err != nil && !errors.Is(err, ErrTooMany) {
			t.Fatal(err)
		}
	}
	if err := open("s3"); !errors.Is(err, ErrTooMany) || e.p.OpenCount() != MaxOpen {
		t.Fatalf("the 9th of the hub: %v with %d open", err, e.p.OpenCount())
	}
	e.p.CloseSession("s1")
	if err := open("s3"); err != nil {
		t.Fatalf("after a session closed: %v", err)
	}
}

// TestPlayer_IdleClose: a playback without a call for 2 min is closed; a
// used one stays.
func TestPlayer_IdleClose(t *testing.T) {
	e := newPlayerEnv(t)
	e.record(t, camA, t0, 3)
	idle, err := e.p.Open(t.Context(), "s1", camA, time.UnixMilli(t0))
	if err != nil {
		t.Fatal(err)
	}
	used, err := e.p.Open(t.Context(), "s1", camA, time.UnixMilli(t0))
	if err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(90 * time.Second)
	if _, _, err := e.p.Playlist(t.Context(), used.ID, "s1"); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(60 * time.Second)
	e.p.closeIdle(e.now)
	if _, _, err := e.p.Playlist(t.Context(), idle.ID, "s1"); !errors.Is(err, ErrPlaybackNotFound) {
		t.Errorf("the idle playback: %v", err)
	}
	if _, _, err := e.p.Playlist(t.Context(), used.ID, "s1"); err != nil {
		t.Errorf("the used playback: %v", err)
	}
}

// TestPlayer_EvictedWhileOpen: a segment evicted after Open is not found
// on its range, and the next playlist shows a gap in its place.
func TestPlayer_EvictedWhileOpen(t *testing.T) {
	e := newPlayerEnv(t)
	e.record(t, camA, t0, 3)
	b := e.record(t, camA, t0+3000, 3)
	e.record(t, camA, t0+6000, 3)
	o, err := e.p.Open(t.Context(), "s1", camA, time.UnixMilli(t0))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(o.Playlist, "EXT-X-GAP") {
		t.Fatal("a gap before the eviction")
	}
	if _, err := e.db.EvictSegments(t.Context(), []string{e.ids[b]}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.recDir, filepath.FromSlash(b))); err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.ReadRange(t.Context(), o.ID, "s1", segPrefix+e.ids[b], 0, 10, &bytes.Buffer{}); !errors.Is(err, ErrSegmentGone) {
		t.Fatalf("a read of the evicted segment: %v", err)
	}
	pl, _, err := e.p.Playlist(t.Context(), o.ID, "s1")
	if err != nil {
		t.Fatal(err)
	}
	var gap int64
	for _, en := range parsePlaylist(t, pl) {
		if en.gap {
			gap += en.ms
		}
	}
	if gap != 3000 {
		t.Fatalf("a %d ms gap; want 3000:\n%s", gap, pl)
	}
}

// TestPlayer_OpenSegment: the segment being written comes after the closed
// ones, with its whole parts, and the playlist is an EVENT one; once the
// segment is complete its URI still reads, from its final name.
func TestPlayer_OpenSegment(t *testing.T) {
	e := newPlayerEnv(t)
	e.now = time.UnixMilli(t0 + 10_000).UTC()
	e.record(t, camA, t0, 5)
	data := fixture(t, fixtureSpec{parts: []int{12, 12, 12}, payload: 300})
	rel := segPath(camA, t0+5000) + ".part"
	abs := filepath.Join(e.recDir, filepath.FromSlash(rel))
	if err := os.WriteFile(abs, data[:len(data)-20], 0o600); err != nil {
		t.Fatal(err)
	}
	o, err := e.p.Open(t.Context(), "s1", camA, time.UnixMilli(t0+6000))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(o.Playlist, "#EXT-X-PLAYLIST-TYPE:EVENT") || strings.Contains(o.Playlist, "ENDLIST") {
		t.Fatalf("playlist:\n%s", o.Playlist)
	}
	var open []entry
	for _, en := range parsePlaylist(t, o.Playlist) {
		if strings.HasPrefix(en.uri, openPrefix) {
			open = append(open, en)
		}
	}
	if len(open) != 2 {
		t.Fatalf("%d open entries; want 2 whole parts", len(open))
	}
	if err := os.Rename(abs, strings.TrimSuffix(abs, ".part")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if n, err := e.p.ReadRange(t.Context(), o.ID, "s1", open[1].uri, open[1].off, open[1].size, &buf); err != nil || n != open[1].size ||
		!bytes.Equal(buf.Bytes(), data[open[1].off:open[1].off+open[1].size]) {
		t.Fatalf("a read after the rename: %d, %v", n, err)
	}
}

// TestPlayer_NothingRecorded: a time after the last recording, with no
// open segment, has nothing to play.
func TestPlayer_NothingRecorded(t *testing.T) {
	e := newPlayerEnv(t)
	e.record(t, camA, t0, 3)
	if _, err := e.p.Open(t.Context(), "s1", camA, time.UnixMilli(t0+10_000)); !errors.Is(err, ErrNothingRecorded) {
		t.Fatalf("Open after the recording: %v", err)
	}
	if _, err := e.p.Open(t.Context(), "s1", camB, time.UnixMilli(t0)); !errors.Is(err, ErrNothingRecorded) {
		t.Fatalf("Open of a camera without recordings: %v", err)
	}
}
