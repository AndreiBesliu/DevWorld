package playback

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
)

var update = flag.Bool("update", false, "rewrite the golden playlists")

// t0 is a fixed wall clock time: 2026-12-07 10:00:00 UTC.
const t0 = int64(1_796_637_600_000)

func goldenSegs() []PlaylistSegment {
	parts := func(off int64, n int) []PlaylistPart {
		var ps []PlaylistPart
		for i := range n {
			ps = append(ps, PlaylistPart{Off: off + int64(i)*1000, Size: 1000, DurationMs: 1000, Key: i%2 == 0})
		}
		return ps
	}
	return []PlaylistSegment{
		{URI: "seg/a", StartMs: t0, InitEnd: 700, Parts: parts(700, 3)},
		{URI: "seg/b", StartMs: t0 + 3000, InitEnd: 650, Parts: parts(650, 2)},
		{URI: "seg/c", StartMs: t0 + 5000 + 4500, InitEnd: 700, Parts: parts(700, 2)},
	}
}

// TestPlaylist_Golden: a fixed run of segments, one gap of 4.5 s, renders
// as testdata/golden.m3u8.
func TestPlaylist_Golden(t *testing.T) {
	got := RenderPlaylist(goldenSegs(), true)
	path := filepath.Join("testdata", "golden.m3u8")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("playlist:\n%s\nwant:\n%s", got, want)
	}
}

// TestPlaylist_GapAndDiscontinuity: a gap is EXT-X-GAP entries of at most
// the target duration, summing to the gap, between two discontinuities;
// segments that follow each other have one discontinuity; an EVENT
// playlist has no end.
func TestPlaylist_GapAndDiscontinuity(t *testing.T) {
	segs := goldenSegs()
	segs[2].StartMs = segs[1].StartMs + segs[1].DurationMs() + 5_100
	pl := RenderPlaylist(segs, false)
	entries := parsePlaylist(t, pl)
	var gapMs int64
	for _, e := range entries {
		if e.gap {
			if e.uri != GapURI || e.ms > targetDurationS*1000 {
				t.Errorf("gap entry %+v", e)
			}
			gapMs += e.ms
		}
	}
	if gapMs != 5_100 {
		t.Errorf("gaps sum to %d ms; want 5100", gapMs)
	}
	if n := strings.Count(pl, "#EXT-X-DISCONTINUITY\n"); n != 3 {
		t.Errorf("%d discontinuities; want 3 (b, the gap, c)", n)
	}
	if strings.Contains(pl, "ENDLIST") || !strings.Contains(pl, "#EXT-X-PLAYLIST-TYPE:EVENT") {
		t.Errorf("an open playlist:\n%s", pl)
	}
}

// TestPlaylist_OpenSegment: the open segment's playlist holds its whole
// parts only, and its map is its init.
func TestPlaylist_OpenSegment(t *testing.T) {
	data := fixture(t, fixtureSpec{parts: []int{12, 12, 12, 12}})
	cut := data[:len(data)-30]
	s, err := SegmentFromFile("open/x", t0, bytes.NewReader(cut), int64(len(cut)))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Parts) != 3 || s.DurationMs() != 3000 {
		t.Fatalf("%d parts of %d ms; want 3 of 3000", len(s.Parts), s.DurationMs())
	}
	if last := s.Parts[2]; last.Off+last.Size > int64(len(cut)) || string(cut[s.Parts[0].Off+4:s.Parts[0].Off+8]) != "moof" {
		t.Errorf("parts %+v in %d bytes", s.Parts, len(cut))
	}
	if string(cut[s.InitEnd+4:s.InitEnd+8]) != "moof" {
		t.Errorf("the map ends at %d, not at a moof", s.InitEnd)
	}
}

// TestPlaylist_H265Codec: an H.265 recording is served as it is: its
// segment builds from its file and its init is its map.
func TestPlaylist_H265Codec(t *testing.T) {
	data := fixture(t, fixtureSpec{codec: fixtureH265, parts: []int{12, 12}})
	s, err := SegmentFromFile("seg/h", t0, bytes.NewReader(data), int64(len(data)))
	if err != nil || len(s.Parts) != 2 {
		t.Fatalf("%+v, %v", s, err)
	}
	pl := RenderPlaylist([]PlaylistSegment{s}, true)
	if !strings.Contains(pl, fmt.Sprintf("#EXT-X-MAP:URI=\"seg/h\",BYTERANGE=\"%d@0\"", s.InitEnd)) {
		t.Errorf("playlist:\n%s", pl)
	}
}

// entry is a media entry of a playlist.
type entry struct {
	uri       string
	ms        int64
	gap       bool
	off, size int64
}

// parsePlaylist parses pl's entries and checks its header.
func parsePlaylist(t *testing.T, pl string) []entry {
	t.Helper()
	sc := bufio.NewScanner(strings.NewReader(pl))
	var out []entry
	var cur entry
	target := int64(0)
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first && line != "#EXTM3U" {
			t.Fatalf("first line %q", line)
		}
		first = false
		switch {
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			target, _ = strconv.ParseInt(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"), 10, 64)
		case strings.HasPrefix(line, "#EXTINF:"):
			v := strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ",")
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatalf("EXTINF %q", line)
			}
			cur.ms = int64(f*1000 + 0.5)
			if (cur.ms+500)/1000 > target {
				t.Errorf("EXTINF %q over the target %d", line, target)
			}
		case line == "#EXT-X-GAP":
			cur.gap = true
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			if _, err := fmt.Sscanf(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"), "%d@%d", &cur.size, &cur.off); err != nil {
				t.Fatalf("BYTERANGE %q", line)
			}
		case line != "" && !strings.HasPrefix(line, "#"):
			cur.uri = line
			out = append(out, cur)
			cur = entry{}
		}
	}
	return out
}

// TestPlaylist_Property (Review Focus 2): over random runs of fixture
// segments, indexed as the recorder indexes them, with random gaps, every
// playlist parses, its byte ranges lie inside their files and start on a
// moof, its media durations sum to the parts' and its gaps to the time
// between the segments; no gap names a file.
func TestPlaylist_Property(t *testing.T) {
	dir := t.TempDir()
	type fx struct {
		data []byte
		idx  catalog.SegmentIndex
	}
	var fixtures []fx
	r := rand.New(rand.NewPCG(7, 8)) //nolint:gosec // test data
	for i := range 8 {
		spec := fixtureSpec{payload: 50 + r.IntN(400), audio: i%2 == 0, keyless: map[int]bool{}}
		if i == 3 {
			spec.codec = fixtureH265
		}
		for p := range 3 + r.IntN(8) {
			spec.parts = append(spec.parts, 6+r.IntN(12))
			spec.keyless[p] = r.IntN(3) == 0
		}
		data := fixture(t, spec)
		idx, err := recorder.IndexSegment(writeFixture(t, dir, fmt.Sprintf("f%d.mp4", i), data))
		if err != nil {
			t.Fatal(err)
		}
		fixtures = append(fixtures, fx{data, idx})
	}
	iterations := 10_000
	if testing.Short() {
		iterations = 500
	}
	for it := range iterations {
		files := map[string][]byte{}
		var segs []PlaylistSegment
		var wantMedia, wantGap int64
		at := t0
		for k := range 1 + r.IntN(6) {
			f := fixtures[r.IntN(len(fixtures))]
			uri := fmt.Sprintf("seg/%d-%d", it, k)
			if k > 0 && r.IntN(3) == 0 {
				g := int64(gapToleranceMs + 1 + r.IntN(20_000))
				at += g
				wantGap += g
			}
			s, err := SegmentFromIndex(uri, at, int64(len(f.data)), f.idx)
			if err != nil {
				t.Fatal(err)
			}
			files[uri] = f.data
			segs = append(segs, s)
			wantMedia += s.DurationMs()
			at += s.DurationMs()
		}
		var media, gap int64
		for _, e := range parsePlaylist(t, RenderPlaylist(segs, r.IntN(2) == 0)) {
			if e.gap {
				if e.uri != GapURI {
					t.Fatalf("a gap names %q", e.uri)
				}
				gap += e.ms
				continue
			}
			data, ok := files[e.uri]
			if !ok {
				t.Fatalf("an entry names %q", e.uri)
			}
			if e.off < 0 || e.size <= 0 || e.off+e.size > int64(len(data)) || string(data[e.off+4:e.off+8]) != "moof" {
				t.Fatalf("range %d@%d of %s in %d bytes", e.size, e.off, e.uri, len(data))
			}
			media += e.ms
		}
		if media != wantMedia || gap != wantGap {
			t.Fatalf("iteration %d: media %d ms, gaps %d ms; want %d and %d", it, media, gap, wantMedia, wantGap)
		}
	}
}
