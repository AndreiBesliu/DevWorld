package playback

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

// The fixtures' codecs, as mediacommon's tests write them.
var (
	fixtureH264 = &codecs.H264{
		SPS: []byte{0x67, 0x42, 0xc0, 0x28, 0xd9, 0x00, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc9, 0x20},
		PPS: []byte{0x08, 0x06, 0x07, 0x08},
	}
	fixtureH265 = &codecs.H265{
		VPS: []byte{0x01, 0x02, 0x03, 0x04},
		SPS: []byte{0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03,
			0x00, 0x78, 0xa0, 0x03, 0xc0, 0x80, 0x10, 0xe5, 0x96, 0x66, 0x69, 0x24, 0xca, 0xe0, 0x10, 0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x01, 0xe0, 0x80},
		PPS: []byte{0x08},
	}
)

// fixtureSpec is a fixture recording: its codec, its parts' sample
// counts (12 fps, 90 kHz) and which parts start with a key frame; an audio
// track when audio.
type fixtureSpec struct {
	codec   codecs.Codec
	parts   []int
	keyless map[int]bool
	keyAt   map[int]int // the key sample of a part, 0 when not named
	audio   bool
	payload int
}

// fixture writes spec's recording.
func fixture(t testing.TB, spec fixtureSpec) []byte {
	t.Helper()
	if spec.payload == 0 {
		spec.payload = 100
	}
	if spec.codec == nil {
		spec.codec = fixtureH264
	}
	var buf seekablebuffer.Buffer
	tracks := []*fmp4.InitTrack{{ID: 1, TimeScale: 90000, Codec: spec.codec}}
	if spec.audio {
		tracks = append(tracks, &fmp4.InitTrack{ID: 2, TimeScale: 48000, Codec: &codecs.LPCM{BitDepth: 16, SampleRate: 48000, ChannelCount: 1}})
	}
	if err := (&fmp4.Init{Tracks: tracks}).Marshal(&buf); err != nil {
		t.Fatal(err)
	}
	var vt, at uint64
	for p, n := range spec.parts {
		v := &fmp4.PartTrack{ID: 1, BaseTime: vt}
		for s := range n {
			v.Samples = append(v.Samples, &fmp4.Sample{Duration: 7500, IsNonSyncSample: s != spec.keyAt[p] || spec.keyless[p], Payload: bytes.Repeat([]byte{byte(p)}, spec.payload)})
			vt += 7500
		}
		part := &fmp4.Part{SequenceNumber: uint32(p), Tracks: []*fmp4.PartTrack{v}} //nolint:gosec // small
		if spec.audio {
			a := &fmp4.PartTrack{ID: 2, BaseTime: at}
			for range n {
				a.Samples = append(a.Samples, &fmp4.Sample{Duration: 4000, Payload: bytes.Repeat([]byte{0x55}, 64)})
				at += 4000
			}
			part.Tracks = append(part.Tracks, a)
		}
		if err := part.Marshal(&buf); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

// writeFixture writes data under dir as name and returns its path.
func writeFixture(t testing.TB, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
