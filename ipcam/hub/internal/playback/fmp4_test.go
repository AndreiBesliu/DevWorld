package playback

import (
	"bytes"
	"encoding/binary"
	"errors"
	"runtime"
	"slices"
	"testing"
)

// TestFMP4_ReadsInitAndParts: the init's codec, timescale and end, then
// each part's span and samples, the video and the audio track's.
func TestFMP4_ReadsInitAndParts(t *testing.T) {
	data := fixture(t, fixtureSpec{parts: []int{12, 12, 6}, keyless: map[int]bool{1: true}, audio: true})
	r, size := bytes.NewReader(data), int64(len(data))
	in, err := ReadInit(r, size)
	if err != nil {
		t.Fatal(err)
	}
	if in.Codec != "h264" || in.Entry != "avc1" || in.Timescale != 90000 || in.Video != 1 || in.Timescales[2] != 48000 {
		t.Fatalf("init %+v", in)
	}
	var parts []Part
	if err := in.EachPart(r, size, func(p Part) bool { parts = append(parts, p); return true }); err != nil {
		t.Fatal(err)
	}
	if len(parts) != 3 {
		t.Fatalf("%d parts; want 3", len(parts))
	}
	if parts[0].Off < in.End || parts[2].Off+parts[2].Size != size {
		t.Errorf("parts %d..%d of %d bytes, init end %d", parts[0].Off, parts[2].Off+parts[2].Size, size, in.End)
	}
	var keys []bool
	for _, p := range parts {
		video, audio := 0, 0
		key := false
		for _, s := range p.Samples {
			switch s.Track {
			case 1:
				video++
				key = key || s.Sync
				if !bytes.Equal(data[s.Off:s.Off+s.Size], bytes.Repeat([]byte{data[s.Off]}, int(s.Size))) {
					t.Errorf("a video sample's bytes are not its payload")
				}
			case 2:
				audio++
			}
		}
		if video != audio {
			t.Errorf("part at %d: %d video, %d audio samples", p.Off, video, audio)
		}
		keys = append(keys, key)
	}
	if !slices.Equal(keys, []bool{true, false, true}) {
		t.Errorf("keys %v", keys)
	}
}

// TestFMP4_H265: an H.265 recording reads as h265, its entry hvc1.
func TestFMP4_H265(t *testing.T) {
	data := fixture(t, fixtureSpec{codec: fixtureH265, parts: []int{12}})
	in, err := ReadInit(bytes.NewReader(data), int64(len(data)))
	if err != nil || in.Codec != "h265" || (in.Entry != "hvc1" && in.Entry != "hev1") {
		t.Fatalf("init %+v, %v", in, err)
	}
}

// TestFMP4_TornTail: the whole parts before a cut part are visited, then
// the walk ends with ErrPastEnd.
func TestFMP4_TornTail(t *testing.T) {
	data := fixture(t, fixtureSpec{parts: []int{12, 12, 12}})
	cut := data[:len(data)-50]
	r := bytes.NewReader(cut)
	in, err := ReadInit(r, int64(len(cut)))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	err = in.EachPart(r, int64(len(cut)), func(Part) bool { n++; return true })
	if !errors.Is(err, ErrPastEnd) || n != 2 {
		t.Fatalf("%d parts, %v; want 2 and ErrPastEnd", n, err)
	}
}

func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

func box(typ string, payload ...[]byte) []byte {
	body := slices.Concat(payload...)
	return slices.Concat(u32(uint32(8+len(body))), []byte(typ), body) //nolint:gosec // small
}

// corruptPart replaces the first moof of a valid recording's part with a
// moof whose traf holds trun, and keeps a small mdat.
func corruptPart(t *testing.T, truns ...[]byte) []byte {
	t.Helper()
	data := fixture(t, fixtureSpec{parts: []int{1}})
	in, err := ReadInit(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	tfhd := box("tfhd", u32(0), u32(1))
	tfdt := box("tfdt", u32(0), u32(0))
	traf := box("traf", slices.Concat(append([][]byte{tfhd, tfdt}, truns...)...))
	return slices.Concat(data[:in.End], box("moof", traf), box("mdat", make([]byte, 64)))
}

// TestFMP4_CorruptBounded: corrupt moofs (MI9's and the diag benches'
// cases) fail with an error, and the walk allocates little.
func TestFMP4_CorruptBounded(t *testing.T) {
	trun := func(flags, count uint32, fields ...uint32) []byte {
		b := slices.Concat(u32(flags), u32(count), u32(0))
		for _, f := range fields {
			b = append(b, u32(f)...)
		}
		return box("trun", b)
	}
	cases := map[string][]byte{
		"huge count, no fields":    corruptPart(t, trun(trunDataOffset, 1<<30)),
		"count past the box":       corruptPart(t, trun(trunDataOffset|trunSize, 1000, 10)),
		"count past the mdat":      corruptPart(t, trun(trunDataOffset, 65)),
		"two truns":                corruptPart(t, trun(trunDataOffset|trunSize, 1, 10), trun(trunDataOffset|trunSize, 1, 10)),
		"sample outside the mdat":  corruptPart(t, trun(trunDataOffset|trunSize, 1, 1000)),
		"trun without data offset": corruptPart(t, box("trun", u32(0), u32(1))),
		"a moov past the end":      slices.Concat(box("ftyp", []byte("isom")), u32(1000), []byte("moov")),
		"not an fMP4":              []byte("<html>hello</html>"),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			var ms runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&ms)
			before := ms.TotalAlloc
			r, size := bytes.NewReader(data), int64(len(data))
			in, err := ReadInit(r, size)
			if err == nil {
				err = in.EachPart(r, size, func(Part) bool { return true })
			}
			runtime.ReadMemStats(&ms)
			if err == nil || !errors.Is(err, ErrNotFMP4) {
				t.Errorf("walk = %v; want ErrNotFMP4", err)
			}
			if n := ms.TotalAlloc - before; n > 1<<20 {
				t.Errorf("%d bytes allocated; want ≤ 1 MiB", n)
			}
		})
	}
}

// FuzzFMP4Walk walks any bytes; whatever they hold, the walk returns.
func FuzzFMP4Walk(f *testing.F) {
	f.Add(fixture(f, fixtureSpec{parts: []int{3, 3}, audio: true}))
	f.Fuzz(func(_ *testing.T, data []byte) {
		r, size := bytes.NewReader(data), int64(len(data))
		if in, err := ReadInit(r, size); err == nil {
			_ = in.EachPart(r, size, func(Part) bool { return true })
		}
	})
}
