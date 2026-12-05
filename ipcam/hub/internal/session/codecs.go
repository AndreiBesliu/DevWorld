package session

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
)

// offeredH264 are the H.264 profile-level-ids that WebRTC clients offer:
// libwebrtc offers 42001f, 42e01f, 4d001f, 64001f, 640c1f and f4001f;
// Firefox 42e01f and 42001f; Safari 42e01f and 640c1f. Pion negotiates an
// offered H.264 format when its profile_idc and constraint byte equal a
// registered one, whatever the level (ported from the video spike, T48).
var offeredH264 = []string{"42001f", "42e01f", "4d001f", "64001f", "640c1f", "f4001f"}

// videoFeedback is the RTCP feedback the hub negotiates: NACK, answered
// from the NACK responder's buffer, PLI and FIR, answered with the cached
// GOP, and TWCC.
var videoFeedback = []webrtc.RTCPFeedback{
	{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}, {Type: webrtc.TypeRTCPFBTransportCC},
}

// registerCodecs registers what the hub sends: H.264 in packetization mode
// 1 with level-asymmetry-allowed, and H.265 Main, which an answer holds
// only when the offer has it (A6).
func registerCodecs(me *webrtc.MediaEngine) error {
	pt := webrtc.PayloadType(96)
	register := func(mime, fmtp string) error {
		err := me.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: mime, ClockRate: 90000, SDPFmtpLine: fmtp, RTCPFeedback: videoFeedback},
			PayloadType:        pt,
		}, webrtc.RTPCodecTypeVideo)
		pt++
		if err != nil {
			return fmt.Errorf("session: register %s: %w", mime, err)
		}
		return nil
	}
	for _, plid := range offeredH264 {
		if err := register(webrtc.MimeTypeH264, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id="+plid); err != nil {
			return err
		}
	}
	return register(webrtc.MimeTypeH265, "level-id=93;profile-id=1;tier-flag=0;tx-mode=SRST")
}

// fmtpValue is the value of a parameter of an SDP fmtp line, or "".
func fmtpValue(fmtp, key string) string {
	for param := range strings.SplitSeq(fmtp, ";") {
		if k, v, ok := strings.Cut(param, "="); ok && strings.EqualFold(strings.TrimSpace(k), key) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func isH264(c webrtc.RTPCodecParameters) bool { return strings.EqualFold(c.MimeType, webrtc.MimeTypeH264) }
func isH265(c webrtc.RTPCodecParameters) bool { return strings.EqualFold(c.MimeType, webrtc.MimeTypeH265) }

// sendable reports whether the hub can send a codec of an answer.
func sendable(c webrtc.RTPCodecParameters) bool {
	return isH265(c) || isH264(c) && fmtpValue(c.SDPFmtpLine, "packetization-mode") == "1"
}

// profileIDC is the profile_idc byte of an H.264 profile-level-id.
func profileIDC(plid string) (byte, bool) {
	b, err := hex.DecodeString(plid)
	if err != nil || len(b) != 3 {
		return 0, false
	}
	return b[0], true
}

// h264Ladder is the H.264 profiles WebRTC clients offer, poorest first:
// Baseline, Main, High, High 10, High 4:2:2, High 4:4:4 Predictive.
var h264Ladder = []byte{0x42, 0x4d, 0x64, 0x6e, 0x7a, 0xf4}

// Why a stream does not fit an offer; QualityChanged's reasons.
const (
	reasonH265      = "h265_unsupported"
	reasonProfile   = "profile_unsupported"
	reasonNoProfile = "codec_unknown" // the stream has sent no parameter set yet
)

// chooseCodec picks, from the codecs that an answer lists for a slot, the
// one that carries a stream of codec c. For H.264 it is the first entry,
// in offer order, whose profile_idc equals the stream's (the entry Pion
// binds a track to); a substream (sub) may go out in the closest offered
// profile, richer first. For H.265 it is the first H.265 entry. When
// nothing fits, reason says why.
func chooseCodec(c live.Codec, sub bool, offered []webrtc.RTPCodecParameters) (codec webrtc.RTPCodecParameters, reason string) {
	switch c.Name {
	case live.CodecH265:
		for _, o := range offered {
			if isH265(o) {
				return o, ""
			}
		}
		return webrtc.RTPCodecParameters{}, reasonH265
	case live.CodecH264:
		want, known := profileIDC(c.Profile)
		if !known {
			return webrtc.RTPCodecParameters{}, reasonNoProfile
		}
		if i := firstH264(offered, want); i >= 0 {
			return offered[i], ""
		}
		if sub {
			for _, idc := range closestProfiles(want) {
				if i := firstH264(offered, idc); i >= 0 {
					return offered[i], ""
				}
			}
		}
		return webrtc.RTPCodecParameters{}, reasonProfile
	}
	return webrtc.RTPCodecParameters{}, reasonNoProfile
}

// firstH264 is the index of the first entry in packetization mode 1 with
// profileIDC, or -1.
func firstH264(offered []webrtc.RTPCodecParameters, idc byte) int {
	for i, c := range offered {
		if !isH264(c) || !sendable(c) {
			continue
		}
		if got, ok := profileIDC(fmtpValue(c.SDPFmtpLine, "profile-level-id")); ok && got == idc {
			return i
		}
	}
	return -1
}

// closestProfiles is h264Ladder without idc, closest first: the richer
// ones from the nearest up, then the poorer ones from the nearest down.
func closestProfiles(idc byte) []byte {
	i := slices.Index(h264Ladder, idc)
	if i < 0 {
		return nil
	}
	closest := slices.Clone(h264Ladder[i+1:])
	for j := i - 1; j >= 0; j-- {
		closest = append(closest, h264Ladder[j])
	}
	return closest
}

// payloaderFor is the RTP payloader of a codec the hub sends.
func payloaderFor(c webrtc.RTPCodecCapability) (rtp.Payloader, error) {
	switch {
	case strings.EqualFold(c.MimeType, webrtc.MimeTypeH264):
		return &codecs.H264Payloader{}, nil
	case strings.EqualFold(c.MimeType, webrtc.MimeTypeH265):
		return &codecs.H265Payloader{}, nil
	}
	return nil, fmt.Errorf("session: no payloader for %s", c.MimeType)
}
