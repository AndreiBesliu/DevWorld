package streamprobe

import "github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"

// kindH265 reads an H.265 access unit: VCL types 0 to 31 are pictures,
// 16 to 23 key (IRAP) pictures.
func kindH265(au [][]byte) auKind {
	var k auKind
	for _, n := range au {
		if len(n) < 2 {
			continue
		}
		switch t := h265.NALUType((n[0] >> 1) & 0x3f); {
		case t == h265.NALUType_SPS_NUT:
			k.sps = n
		case t >= 16 && t <= 23:
			k.picture, k.key = true, true
		case t < 32:
			k.picture = true
		}
	}
	return k
}
