package onviftest

// The simulated camera's H.265, for an encoder whose Codec is "H265": the
// parameter sets of a 1920x1080 stream at 30 fps (an x265 VPS and PPS, and
// mediacommon's SPS test vector), and slices that are a NAL header with
// filler. The resolution and frame rate are the SPS's, whatever the
// encoder says; GovLength still spaces the IRAP pictures.

var (
	h265VPS = []byte{
		0x40, 0x01, 0x0c, 0x01, 0xff, 0xff, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00,
		0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x78, 0x99, 0x98, 0x09,
	}
	h265SPS = []byte{
		0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03, 0x00,
		0x00, 0x03, 0x00, 0x78, 0xa0, 0x03, 0xc0, 0x80, 0x10, 0xe5, 0x96, 0x66, 0x69, 0x24,
		0xca, 0xe0, 0x10, 0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x01, 0xe0, 0x80,
	}
	h265PPS = []byte{0x44, 0x01, 0xc1, 0x72, 0xb4, 0x62, 0x40}
)

// The H.265 NAL unit types the simulator writes.
const (
	h265TrailR   = 1
	h265IDRWRADL = 19
)

// h265Slice is a picture's slice NAL unit of type typ.
func h265Slice(typ byte) []byte {
	out := []byte{typ << 1, 1, 0xaf} // first_slice_segment_in_pic_flag, then filler
	for range fillerBytes {
		out = append(out, 0x5a)
	}
	return append(out, 0x80)
}

// gop265 is a GOP of e's H.265 stream: an IDR with the parameter sets, then
// trailing pictures, in display order.
func gop265(e Encoder) []frame {
	n := max(e.GovLength, 1)
	out := []frame{{nalus: [][]byte{h265VPS, h265SPS, h265PPS, h265Slice(h265IDRWRADL)}, pts: 0, idr: true}}
	for d := 1; d < n; d++ {
		out = append(out, frame{nalus: [][]byte{h265Slice(h265TrailR)}, pts: d})
	}
	return out
}
