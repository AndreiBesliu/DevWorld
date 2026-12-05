package onviftest

import "github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"

// This file makes the simulated camera's H.264: valid parameter sets (an
// SPS with the encoder's resolution, profile and frame rate in its VUI, a
// PPS), and slices whose headers are valid (type, frame number, picture
// order) and whose data is filler. A parser reads the stream's GOP, frame
// rate and B-frames from it as from a camera's; a decoder would show no
// picture, which no test needs.

// bitWriter writes an RBSP bit by bit.
type bitWriter struct {
	buf  []byte
	nbit int
}

// u writes v's n low bits, the high one first.
func (w *bitWriter) u(n int, v uint64) {
	for i := n - 1; i >= 0; i-- {
		if w.nbit%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if v>>uint(i)&1 == 1 { //nolint:gosec // G115: i is in [0, 64)
			w.buf[len(w.buf)-1] |= 0x80 >> uint(w.nbit%8) //nolint:gosec // G115: in [0, 8)
		}
		w.nbit++
	}
}

// ue writes v as an unsigned Exp-Golomb code.
func (w *bitWriter) ue(v uint64) {
	v++
	n := 0
	for x := v; x > 1; x >>= 1 {
		n++
	}
	w.u(n, 0)
	w.u(n+1, v)
}

// se writes v as a signed Exp-Golomb code.
func (w *bitWriter) se(v int64) {
	if v > 0 {
		w.ue(uint64(2*v - 1)) //nolint:gosec // G115: v > 0
	} else {
		w.ue(uint64(-2 * v)) //nolint:gosec // G115: v <= 0
	}
}

// nalu is the NAL unit of header and the RBSP so far, with its trailing
// bits and emulation prevention bytes.
func (w *bitWriter) nalu(header byte) []byte {
	w.u(1, 1)
	for w.nbit%8 != 0 {
		w.u(1, 0)
	}
	out := []byte{header}
	zeros := 0
	for _, b := range w.buf {
		if zeros >= 2 && b <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// profileIDC is the profile_idc of an H.264 profile's name: Baseline, Main
// or High.
func profileIDC(name string) uint64 {
	switch name {
	case "Baseline":
		return 66
	case "High":
		return 100
	}
	return 77
}

// The frame number and picture order count fields' sizes: 8 bits each.
const (
	log2MaxFrameNum = 8
	log2MaxPOCLsb   = 8
)

// makeSPS is the SPS of e: its profile and resolution (cropped from whole
// macroblocks), and a VUI that says its frame rate.
func makeSPS(e Encoder, bFrames bool) []byte {
	var w bitWriter
	idc := profileIDC(e.Profile)
	w.u(8, idc)
	w.u(8, 0)  // constraint flags
	w.u(8, 31) // level 3.1
	w.ue(0)    // seq_parameter_set_id
	if idc == 100 {
		w.ue(1)   // chroma_format_idc 4:2:0
		w.ue(0)   // bit_depth_luma_minus8
		w.ue(0)   // bit_depth_chroma_minus8
		w.u(1, 0) // qpprime_y_zero_transform_bypass_flag
		w.u(1, 0) // seq_scaling_matrix_present_flag
	}
	w.ue(log2MaxFrameNum - 4)
	w.ue(0) // pic_order_cnt_type
	w.ue(log2MaxPOCLsb - 4)
	refs := uint64(1)
	if bFrames {
		refs = 2
	}
	w.ue(refs) // max_num_ref_frames
	w.u(1, 0)  // gaps_in_frame_num_value_allowed_flag
	mbW, mbH := (e.W+15)/16, (e.H+15)/16
	w.ue(uint64(mbW - 1)) //nolint:gosec // G115: a positive resolution
	w.ue(uint64(mbH - 1)) //nolint:gosec // G115: a positive resolution
	w.u(1, 1)             // frame_mbs_only_flag
	w.u(1, 1)             // direct_8x8_inference_flag
	cropR, cropB := (mbW*16-e.W)/2, (mbH*16-e.H)/2
	if cropR > 0 || cropB > 0 {
		w.u(1, 1)
		w.ue(0)
		w.ue(uint64(cropR)) //nolint:gosec // G115: >= 0
		w.ue(0)
		w.ue(uint64(cropB)) //nolint:gosec // G115: >= 0
	} else {
		w.u(1, 0)
	}
	w.u(1, 1) // vui_parameters_present_flag
	w.u(1, 0) // aspect_ratio_info_present_flag
	w.u(1, 0) // overscan_info_present_flag
	w.u(1, 0) // video_signal_type_present_flag
	w.u(1, 0) // chroma_loc_info_present_flag
	w.u(1, 1) // timing_info_present_flag
	w.u(32, 1)
	w.u(32, uint64(2*e.FPS)) //nolint:gosec // G115: a positive frame rate
	w.u(1, 1)                // fixed_frame_rate_flag
	w.u(1, 0)                // nal_hrd_parameters_present_flag
	w.u(1, 0)                // vcl_hrd_parameters_present_flag
	w.u(1, 0)                // pic_struct_present_flag
	w.u(1, 0)                // bitstream_restriction_flag
	return w.nalu(byte(h264.NALUTypeSPS) | 3<<5)
}

// makePPS is the PPS that makeSPS's stream uses.
func makePPS() []byte {
	var w bitWriter
	w.ue(0)   // pic_parameter_set_id
	w.ue(0)   // seq_parameter_set_id
	w.u(1, 0) // entropy_coding_mode_flag
	w.u(1, 0) // bottom_field_pic_order_in_frame_present_flag
	w.ue(0)   // num_slice_groups_minus1
	w.ue(0)   // num_ref_idx_l0_default_active_minus1
	w.ue(0)   // num_ref_idx_l1_default_active_minus1
	w.u(1, 0) // weighted_pred_flag
	w.u(2, 0) // weighted_bipred_idc
	w.se(0)   // pic_init_qp_minus26
	w.se(0)   // pic_init_qs_minus26
	w.se(0)   // chroma_qp_index_offset
	w.u(1, 1) // deblocking_filter_control_present_flag
	w.u(1, 0) // constrained_intra_pred_flag
	w.u(1, 0) // redundant_pic_cnt_present_flag
	return w.nalu(byte(h264.NALUTypePPS) | 3<<5)
}

// The slice types, all slices of the picture alike (types 5 to 9).
const (
	sliceP = 5
	sliceB = 6
	sliceI = 7
)

// fillerBytes is a slice's filler data, so that a frame has a size.
const fillerBytes = 96

// makeSlice is a picture's slice: an IDR, or a P or B slice, with its
// frame number and its picture order count (2 per frame).
func makeSlice(typ int, idr bool, frameNum, poc int) []byte {
	var w bitWriter
	w.ue(0)                                                     // first_mb_in_slice
	w.ue(uint64(typ))                                           //nolint:gosec // G115: a slice type
	w.ue(0)                                                     // pic_parameter_set_id
	w.u(log2MaxFrameNum, uint64(frameNum%(1<<log2MaxFrameNum))) //nolint:gosec // G115: >= 0
	if idr {
		w.ue(0) // idr_pic_id
	}
	w.u(log2MaxPOCLsb, uint64(poc%(1<<log2MaxPOCLsb))) //nolint:gosec // G115: >= 0
	for range fillerBytes {
		w.u(8, 0x5a)
	}
	header := byte(h264.NALUTypeNonIDR)
	switch {
	case idr:
		header = byte(h264.NALUTypeIDR) | 3<<5
	case typ == sliceP:
		header |= 2 << 5
	}
	return w.nalu(header)
}

// frame is an access unit of the stream, in decode order, with its
// presentation index (its frame number in display order).
type frame struct {
	nalus [][]byte
	pts   int
	idr   bool
}

// gop is a GOP of the stream of e, in decode order: an IDR with the
// parameter sets, then P frames, or with bFrames a P frame then the two B
// frames shown before it, for each three frames.
func gop(e Encoder, bFrames bool, sps, pps []byte) []frame {
	n := max(e.GovLength, 1)
	out := []frame{{nalus: [][]byte{sps, pps, makeSlice(sliceI, true, 0, 0)}, pts: 0, idr: true}}
	frameNum := 1
	for d := 1; d < n; {
		if !bFrames || d+2 >= n {
			out = append(out, frame{nalus: [][]byte{makeSlice(sliceP, false, frameNum, 2*d)}, pts: d})
			frameNum++
			d++
			continue
		}
		// P at d+2, then the B frames at d and d+1, which reference it.
		out = append(out,
			frame{nalus: [][]byte{makeSlice(sliceP, false, frameNum, 2*(d+2))}, pts: d + 2},
			frame{nalus: [][]byte{makeSlice(sliceB, false, frameNum+1, 2*d)}, pts: d},
			frame{nalus: [][]byte{makeSlice(sliceB, false, frameNum+1, 2*(d+1))}, pts: d + 1})
		frameNum++
		d += 3
	}
	return out
}
