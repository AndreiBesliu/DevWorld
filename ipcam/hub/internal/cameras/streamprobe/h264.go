package streamprobe

import (
	"errors"
	"fmt"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
)

// The codecs that a Report names.
const (
	CodecH264 = "H264"
	CodecH265 = "H265"
)

// spsInfo is what a stream's SPS says: its resolution, and its frame rate
// when its VUI has timing (0 otherwise).
type spsInfo struct {
	Width, Height int
	FPS           float64
}

// errBadSPS is an SPS that does not parse.
var errBadSPS = errors.New("streamprobe: the SPS does not parse")

// maxSPS bounds an SPS that parseSPS reads.
const maxSPS = 4 << 10

// parseSPS parses the SPS NAL unit of codec. A camera's SPS is untrusted:
// any input gives a result or errBadSPS, and a panic of the parser is one
// too.
func parseSPS(codec string, nalu []byte) (info spsInfo, err error) {
	if len(nalu) == 0 || len(nalu) > maxSPS {
		return spsInfo{}, errBadSPS
	}
	defer func() {
		if r := recover(); r != nil {
			info, err = spsInfo{}, fmt.Errorf("%w: parser panic", errBadSPS)
		}
	}()
	switch codec {
	case CodecH264:
		var s h264.SPS
		if s.Unmarshal(nalu) != nil {
			return spsInfo{}, errBadSPS
		}
		info = spsInfo{Width: s.Width(), Height: s.Height(), FPS: s.FPS()}
	case CodecH265:
		var s h265.SPS
		if s.Unmarshal(nalu) != nil {
			return spsInfo{}, errBadSPS
		}
		info = spsInfo{Width: s.Width(), Height: s.Height(), FPS: s.FPS()}
	default:
		return spsInfo{}, errBadSPS
	}
	if info.Width <= 0 || info.Height <= 0 || info.Width > 16384 || info.Height > 16384 {
		return spsInfo{}, errBadSPS
	}
	if info.FPS < 0 || info.FPS > 1000 || info.FPS != info.FPS {
		info.FPS = 0
	}
	return info, nil
}

// auKind is what an access unit holds: a picture, a key picture, its SPS,
// and whether its slice is a B slice (H.264 only; H.265's B frames show in
// the timestamps' reordering).
type auKind struct {
	picture, key, bSlice bool
	sps                  []byte
}

// kindH264 reads an H.264 access unit.
func kindH264(au [][]byte) auKind {
	var k auKind
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		switch h264.NALUType(n[0] & 0x1f) {
		case h264.NALUTypeSPS:
			k.sps = n
		case h264.NALUTypeIDR:
			k.picture, k.key = true, true
		case h264.NALUTypeNonIDR:
			k.picture = true
			if t, ok := h264SliceType(n); ok && t%5 == 1 {
				k.bSlice = true
			}
		}
	}
	return k
}

// h264SliceType is a slice NAL unit's slice_type: its header's second
// Exp-Golomb code, after first_mb_in_slice.
func h264SliceType(nalu []byte) (int, bool) {
	r := bitReader{buf: h264.EmulationPreventionRemove(nalu[1:min(len(nalu), 64)])}
	if _, ok := r.ue(); !ok {
		return 0, false
	}
	return r.ue()
}

// bitReader reads Exp-Golomb codes.
type bitReader struct {
	buf []byte
	pos int
}

// bit is the next bit.
func (r *bitReader) bit() (int, bool) {
	if r.pos >= 8*len(r.buf) {
		return 0, false
	}
	b := int(r.buf[r.pos/8]>>(7-uint(r.pos%8))) & 1 //nolint:gosec // G115: in [0, 8)
	r.pos++
	return b, true
}

// ue is the next unsigned Exp-Golomb code, of at most 31 leading zeros.
func (r *bitReader) ue() (int, bool) {
	zeros := 0
	for {
		b, ok := r.bit()
		if !ok || zeros > 31 {
			return 0, false
		}
		if b == 1 {
			break
		}
		zeros++
	}
	v := 0
	for range zeros {
		b, ok := r.bit()
		if !ok {
			return 0, false
		}
		v = v<<1 | b
	}
	return 1<<zeros - 1 + v, true
}
