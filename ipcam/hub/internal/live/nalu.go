package live

import (
	"encoding/hex"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
)

// The NAL unit helpers below come from the Phase 0 (b) spike's source
// package (tools/spikes/video/source/annexb.go), which passed G5-G7 (T48).

// isRandomAccess reports whether a decoder can start at the access unit.
func isRandomAccess(codec string, nalus [][]byte) bool {
	if codec == CodecH265 {
		return h265.IsRandomAccess(nalus)
	}
	return h264.IsRandomAccess(nalus)
}

// paramKind classifies the NAL units that a decoder needs before an IDR.
type paramKind int

const (
	paramNone paramKind = iota
	paramVPS
	paramSPS
	paramPPS
)

func paramKindOf(codec string, nalu []byte) paramKind {
	if codec == CodecH265 {
		switch h265.NALUType((nalu[0] >> 1) & 0x3f) {
		case h265.NALUType_VPS_NUT:
			return paramVPS
		case h265.NALUType_SPS_NUT:
			return paramSPS
		case h265.NALUType_PPS_NUT:
			return paramPPS
		}
		return paramNone
	}
	switch h264.NALUType(nalu[0] & 0x1f) {
	case h264.NALUTypeSPS:
		return paramSPS
	case h264.NALUTypePPS:
		return paramPPS
	}
	return paramNone
}

// isDelimiter reports whether the NAL unit is an access unit delimiter, which
// begins an access unit.
func isDelimiter(codec string, nalu []byte) bool {
	if codec == CodecH265 {
		return h265.NALUType((nalu[0]>>1)&0x3f) == h265.NALUType_AUD_NUT
	}
	return h264.NALUType(nalu[0]&0x1f) == h264.NALUTypeAccessUnitDelimiter
}

// profileOf returns the Codec.Profile string for an SPS, or "" when the SPS is
// too short to hold one.
func profileOf(codec string, sps []byte) string {
	if codec == CodecH265 {
		// After the 2-byte NAL header: one byte of VPS id, sub-layer count and
		// nesting flag, then general_profile_space/tier/profile_idc, 4 bytes of
		// compatibility flags, 6 bytes of constraint flags and general_level_idc.
		if len(sps) < 2 {
			return ""
		}
		rbsp := h264.EmulationPreventionRemove(sps[2:])
		if len(rbsp) < 13 {
			return ""
		}
		return hex.EncodeToString([]byte{rbsp[1], rbsp[12]})
	}
	if len(sps) < 4 {
		return ""
	}
	return hex.EncodeToString(sps[1:4])
}

