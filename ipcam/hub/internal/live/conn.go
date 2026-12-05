package live

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph265"
	"github.com/pion/rtp"
)

// conn is one RTSP connection of a stream (ported from the spike's
// source/rtsp.go, T48): it depacketises the first H.264 or H.265 video
// track and pushes whole access units to the stream.
type conn struct {
	codec  string
	log    *slog.Logger
	scrub  *scrubber
	onAU   func(AccessUnit, int) // the access unit and its size in bytes
	// onCodec gets the codec before PLAY, and again when an in-band SPS
	// changes the profile.
	onCodec  func(Codec)
	reported string
	decode func(*rtp.Packet) ([][]byte, error)
	benign []error
	rate   int
	params map[paramKind][]byte
	// profile is set from the SDP's or the stream's SPS.
	profile string
	prevPTS time.Duration
	synced  bool
	warned  bool
}

// sink receives a connection's codec and access units.
type sink struct {
	codec func(Codec)
	au    func(AccessUnit, int)
}

// dial connects to spec's camera over TCP and plays its first H.264 or
// H.265 video track, reporting its codec to out before the first access
// unit. It returns the client, whose Wait ends with the connection. Errors
// are scrubbed.
func dial(ctx context.Context, spec StreamSpec, scrub *scrubber, log *slog.Logger, out sink) (*gortsplib.Client, error) {
	u, err := base.ParseURL(spec.URL)
	if err != nil {
		return nil, errors.New("the camera URL is not valid")
	}
	if spec.User != "" {
		(*url.URL)(u).User = url.UserPassword(spec.User, spec.Pass)
	}
	tcp := gortsplib.ProtocolTCP
	c := &gortsplib.Client{
		Scheme:   u.Scheme,
		Host:     u.Host,
		Protocol: &tcp,
		// The client would log to the standard logger, unscrubbed.
		OnDecodeError:     func(err error) { log.Debug("rtsp decode error", "err", scrub.text(err)) },
		OnPacketsLost:     func(lost uint64) { log.Debug("rtsp packets lost", "count", lost) },
		OnTransportSwitch: func(err error) { log.Debug("rtsp transport switch", "err", scrub.text(err)) },
	}
	fail := func(err error) (*gortsplib.Client, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New(scrub.text(err))
	}
	if err := c.Start(); err != nil {
		return fail(err)
	}
	// Closing the client unblocks the calls below, so ctx can cancel them.
	stop := context.AfterFunc(ctx, c.Close)
	abort := func(err error) (*gortsplib.Client, error) {
		stop()
		c.Close()
		return fail(err)
	}
	desc, _, err := c.Describe(u)
	if err != nil {
		return abort(err)
	}
	k, medi, forma, err := newConn(desc, scrub, log, out)
	if err != nil {
		return abort(err)
	}
	if _, err := c.Setup(desc.BaseURL, medi, 0, 0); err != nil {
		return abort(err)
	}
	c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		pts, ok := c.PacketPTS(medi, pkt)
		if !ok {
			return // the client cannot place the packet in time yet
		}
		k.onPacket(pkt, ptsToDuration(pts, k.rate))
	})
	k.report()
	if _, err := c.Play(nil); err != nil {
		return abort(err)
	}
	stop()
	// From here on, the stream's loop closes the client when ctx is done.
	return c, nil
}

// newConn picks the first H.264 or H.265 video track of desc.
func newConn(desc *description.Session, scrub *scrubber, log *slog.Logger, out sink) (*conn, *description.Media, format.Format, error) {
	k := &conn{log: log, scrub: scrub, onAU: out.au, onCodec: out.codec, params: map[paramKind][]byte{}}
	for _, medi := range desc.Medias {
		if medi.Type != description.MediaTypeVideo {
			continue
		}
		for _, forma := range medi.Formats {
			switch f := forma.(type) {
			case *format.H264:
				dec, err := f.CreateDecoder()
				if err != nil {
					return nil, nil, nil, err
				}
				k.codec, k.decode, k.rate = CodecH264, dec.Decode, f.ClockRate()
				k.benign = []error{rtph264.ErrMorePacketsNeeded, rtph264.ErrNonStartingPacketAndNoPrevious}
				k.remember(f.SPS, f.PPS)
				return k, medi, forma, nil
			case *format.H265:
				dec, err := f.CreateDecoder()
				if err != nil {
					return nil, nil, nil, err
				}
				k.codec, k.decode, k.rate = CodecH265, dec.Decode, f.ClockRate()
				k.benign = []error{rtph265.ErrMorePacketsNeeded, rtph265.ErrNonStartingPacketAndNoPrevious}
				k.remember(f.VPS, f.SPS, f.PPS)
				return k, medi, forma, nil
			}
		}
	}
	return nil, nil, nil, errors.New("the camera has no H.264 or H.265 video")
}

// remember stores parameter sets and takes the profile from an SPS.
func (k *conn) remember(sets ...[]byte) {
	for _, set := range sets {
		if len(set) == 0 {
			continue
		}
		kind := paramKindOf(k.codec, set)
		if kind == paramNone {
			continue
		}
		k.params[kind] = set
		if kind == paramSPS {
			if p := profileOf(k.codec, set); p != "" {
				k.profile = p
			}
		}
	}
}

// onPacket depacketises one RTP packet and hands on the access unit it
// completes. The client calls it on one goroutine.
func (k *conn) onPacket(pkt *rtp.Packet, pts time.Duration) {
	prevPTS := k.prevPTS
	k.prevPTS = pts
	nalus, err := k.decode(pkt)
	if err != nil {
		if !slices.ContainsFunc(k.benign, func(b error) bool { return errors.Is(err, b) }) {
			k.logDecodeError(err)
		}
		return
	}
	nalus = ownedNALUs(nalus)
	first := !k.synced
	k.synced = true
	if len(nalus) == 0 {
		return
	}
	key := isRandomAccess(k.codec, nalus)
	// The stream is joined at any packet, so the first access unit may lack
	// its first NAL units; one that begins with the parameter sets is whole.
	if first && (!key || !k.beginsWithParameterSets(nalus)) {
		return
	}
	// Without a marker bit, the decoder completes an access unit when a
	// packet with another timestamp arrives: the unit is the previous one's.
	auPTS := pts
	if !pkt.Marker {
		auPTS = prevPTS
	}
	k.remember(nalus...)
	if k.profile != k.reported {
		k.report()
	}
	if key {
		nalus = k.withParameterSets(nalus)
	}
	size := 0
	for _, n := range nalus {
		size += len(n)
	}
	k.onAU(AccessUnit{NALUs: nalus, Key: key, PTS: auPTS}, size)
}

// report hands the codec and its current profile on.
func (k *conn) report() {
	k.reported = k.profile
	k.onCodec(Codec{Name: k.codec, Profile: k.profile})
}

func (k *conn) logDecodeError(err error) {
	if k.warned {
		k.log.Debug("rtsp frame dropped", "err", k.scrub.text(err))
		return
	}
	k.warned = true
	k.log.Warn("rtsp frame dropped; later ones are logged at debug level", "err", k.scrub.text(err))
}

func (k *conn) parameterSetKinds() []paramKind {
	if k.codec == CodecH265 {
		return []paramKind{paramVPS, paramSPS, paramPPS}
	}
	return []paramKind{paramSPS, paramPPS}
}

// beginsWithParameterSets reports whether the access unit starts, after an
// access unit delimiter if it has one, with all its codec's parameter sets.
func (k *conn) beginsWithParameterSets(nalus [][]byte) bool {
	leading := map[paramKind]bool{}
	for _, n := range nalus {
		kind := paramKindOf(k.codec, n)
		if kind == paramNone && len(leading) == 0 && isDelimiter(k.codec, n) {
			continue
		}
		if kind == paramNone {
			break
		}
		leading[kind] = true
	}
	for _, kind := range k.parameterSetKinds() {
		if !leading[kind] {
			return false
		}
	}
	return true
}

// withParameterSets orders a key frame's NAL units as a decoder parses them:
// delimiter, VPS (H.265), SPS, PPS, then the rest; a parameter set the unit
// lacks is the latest stored one, since some cameras send them only once.
func (k *conn) withParameterSets(nalus [][]byte) [][]byte {
	var delimiters, rest [][]byte
	carried := map[paramKind][][]byte{}
	for _, n := range nalus {
		switch kind := paramKindOf(k.codec, n); {
		case kind != paramNone:
			carried[kind] = append(carried[kind], n)
		case isDelimiter(k.codec, n):
			delimiters = append(delimiters, n)
		default:
			rest = append(rest, n)
		}
	}
	out := make([][]byte, 0, len(nalus)+3)
	out = append(out, delimiters...)
	for _, kind := range k.parameterSetKinds() {
		switch {
		case len(carried[kind]) > 0:
			out = append(out, carried[kind]...)
		case k.params[kind] != nil:
			out = append(out, k.params[kind])
		}
	}
	return append(out, rest...)
}

// ownedNALUs copies the NAL units into one new buffer: the depacketiser
// returns slices of the RTP packets, which the client may reuse.
func ownedNALUs(nalus [][]byte) [][]byte {
	total := 0
	for _, n := range nalus {
		total += len(n)
	}
	buf := make([]byte, 0, total)
	out := make([][]byte, 0, len(nalus))
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		start := len(buf)
		buf = append(buf, n...)
		out = append(out, buf[start:len(buf):len(buf)])
	}
	return out
}

// ptsToDuration converts a timestamp in units of 1/rate s without
// overflowing for streams that run for days.
func ptsToDuration(pts int64, rate int) time.Duration {
	r := int64(rate)
	return time.Duration(pts/r)*time.Second + time.Duration(pts%r)*time.Second/time.Duration(r)
}
