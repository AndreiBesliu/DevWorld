package live

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/pion/rtp"
)

// The restream (§4.2): an RTSP server on 127.0.0.1 that serves each live
// stream at /<camera_id>/<profile> to MediaMTX, which records it. Each
// reader gets the stream's cached GOP first, so it starts at a key frame,
// then every access unit the camera's one connection brings (HUB-01): the
// camera never sees a second session. The account is new at each start
// and lives only in memory and in MediaMTX's configuration.

// restreamKeyWait is how long a DESCRIBE waits for a stream's first key
// frame before it answers 503, which MediaMTX retries.
const restreamKeyWait = 5 * time.Second

// rtpClock is the video RTP clock rate.
const rtpClock = 90000

// Restream is the loopback RTSP restream.
type Restream struct {
	g          Gateway
	log        *slog.Logger
	user, pass string
	server     *gortsplib.Server

	mu    sync.Mutex
	conns map[*gortsplib.ServerConn]*reader
	wg    sync.WaitGroup
}

// reader is one connection's stream: its subscription and its first GOP.
type reader struct {
	stream *gortsplib.ServerStream
	medi   *description.Media
	codec  string
	first  []AccessUnit
	live   <-chan AccessUnit
	ctx    context.Context
	stop   func()
}

// NewRestream starts the restream on 127.0.0.1 with a new random account.
func NewRestream(g Gateway, log *slog.Logger) (*Restream, error) {
	if log == nil {
		log = slog.Default()
	}
	user, err := randomToken()
	if err != nil {
		return nil, err
	}
	pass, err := randomToken()
	if err != nil {
		return nil, err
	}
	r := &Restream{g: g, log: log, user: user, pass: pass, conns: map[*gortsplib.ServerConn]*reader{}}
	r.server = &gortsplib.Server{Handler: r, RTSPAddress: "127.0.0.1:0", WriteQueueSize: 4096}
	if err := r.server.Start(); err != nil {
		return nil, fmt.Errorf("live: restream: %w", err)
	}
	return r, nil
}

func randomToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("live: restream: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// Addr is the restream's listening address.
func (r *Restream) Addr() string { return r.server.NetListener().Addr().String() }

// URL is the restream URL of a camera profile, with the account: for
// MediaMTX's configuration only, never for a log.
func (r *Restream) URL(cam string, p Profile) string {
	u := url.URL{Scheme: "rtsp", User: url.UserPassword(r.user, r.pass), Host: r.Addr(), Path: "/" + cam + "/" + string(p)}
	return u.String()
}

// Close stops the server and every reader.
func (r *Restream) Close() {
	r.server.Close()
	r.mu.Lock()
	for _, rd := range r.conns {
		rd.stop()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *Restream) authorized(conn *gortsplib.ServerConn, req *base.Request) bool {
	return conn.VerifyCredentials(req, r.user, r.pass)
}

// OnDescribe gives the connection a stream of the path's camera profile,
// once that stream has a key frame.
func (r *Restream) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if !r.authorized(ctx.Conn, ctx.Request) {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	cam, prof, ok := strings.Cut(strings.Trim(ctx.Path, "/"), "/")
	if !ok || cam == "" || (Profile(prof) != ProfileMain && Profile(prof) != ProfileSub) {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	st, err := r.g.Stream(cam, Profile(prof))
	if err != nil {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	cached, live, cancel := st.Subscribe()
	first, err := firstGOP(cached, live, restreamKeyWait)
	if err != nil {
		cancel()
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	codec := st.Codec().Name
	forma, err := formatOf(codec, first[0])
	if err != nil {
		cancel()
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	medi := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{forma}}
	stream := &gortsplib.ServerStream{Server: r.server, Desc: &description.Session{Medias: []*description.Media{medi}}}
	if err := stream.Initialize(); err != nil {
		cancel()
		return &base.Response{StatusCode: base.StatusInternalServerError}, nil, err
	}
	rctx, stopCtx := context.WithCancel(context.Background())
	rd := &reader{stream: stream, medi: medi, codec: codec, first: first, live: live, ctx: rctx,
		stop: func() { stopCtx(); cancel(); stream.Close() }}
	r.mu.Lock()
	if old := r.conns[ctx.Conn]; old != nil {
		old.stop()
	}
	r.conns[ctx.Conn] = rd
	r.mu.Unlock()
	return &base.Response{StatusCode: base.StatusOK}, stream, nil
}

// OnSetup sets the connection's stream up.
func (r *Restream) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if !r.authorized(ctx.Conn, ctx.Request) {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	r.mu.Lock()
	rd := r.conns[ctx.Conn]
	r.mu.Unlock()
	if rd == nil {
		return &base.Response{StatusCode: base.StatusBadRequest}, nil, errors.New("live: restream: SETUP before DESCRIBE")
	}
	return &base.Response{StatusCode: base.StatusOK}, rd.stream, nil
}

// OnPlay starts sending the connection's stream.
func (r *Restream) OnPlay(ctx *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	r.mu.Lock()
	rd := r.conns[ctx.Conn]
	r.mu.Unlock()
	if rd == nil {
		return &base.Response{StatusCode: base.StatusBadRequest}, errors.New("live: restream: PLAY before DESCRIBE")
	}
	r.wg.Go(func() {
		if err := rd.pump(); err != nil {
			r.log.Debug("restream reader ended", slog.String("error", err.Error()))
		}
		ctx.Conn.Close() // the stream ended or changed codec: the reader starts again
	})
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// OnConnClose ends the connection's stream.
func (r *Restream) OnConnClose(ctx *gortsplib.ServerHandlerOnConnCloseCtx) {
	r.mu.Lock()
	rd := r.conns[ctx.Conn]
	delete(r.conns, ctx.Conn)
	r.mu.Unlock()
	if rd != nil {
		rd.stop()
	}
}

// Readers is how many connections hold a stream.
func (r *Restream) Readers() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns)
}

// firstGOP is the subscription's access units from its first key frame
// that are already there: the cached GOP, or the first key frame to come
// within wait.
func firstGOP(cached []AccessUnit, live <-chan AccessUnit, wait time.Duration) ([]AccessUnit, error) {
	if len(cached) > 0 && cached[0].Key {
		return cached, nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		select {
		case au, ok := <-live:
			if !ok {
				return nil, ErrUnknownStream
			}
			if au.Key {
				return []AccessUnit{au}, nil
			}
		case <-t.C:
			return nil, errors.New("live: restream: no key frame yet")
		}
	}
}

// formatOf is the RTP format of codec with the key frame's parameter sets.
func formatOf(codec string, key AccessUnit) (format.Format, error) {
	var vps, sps, pps []byte
	for _, n := range key.NALUs {
		if len(n) == 0 {
			continue
		}
		switch paramKindOf(codec, n) {
		case paramVPS:
			vps = n
		case paramSPS:
			sps = n
		case paramPPS:
			pps = n
		case paramNone:
		}
	}
	switch {
	case codec == CodecH264 && sps != nil && pps != nil:
		return &format.H264{PayloadTyp: 96, PacketizationMode: 1, SPS: sps, PPS: pps}, nil
	case codec == CodecH265 && vps != nil && sps != nil && pps != nil:
		return &format.H265{PayloadTyp: 96, VPS: vps, SPS: sps, PPS: pps}, nil
	}
	return nil, errors.New("live: restream: the key frame has no parameter sets")
}

// restreamIdle is how long a reader may get no access unit before it is
// closed: the camera is gone, and MediaMTX must close its segment rather
// than keep it open across the outage.
const restreamIdle = 2 * time.Second

// errUpstreamBreak ends a reader when the camera's connection broke: the
// next connection has a new clock, and MediaMTX starts a new segment.
var errUpstreamBreak = errors.New("live: restream: the upstream connection changed")

// pump writes the reader's first GOP, then every live access unit, until
// the subscription closes, the reader stops, no access unit came for
// restreamIdle, or the PTS jumped (a new upstream connection). Ending
// the reader lets MediaMTX close the segment at the outage, so that the
// recording's time matches the wall clock; it then connects again.
func (rd *reader) pump() error {
	var encode func([][]byte) ([]*rtp.Packet, error)
	switch f := rd.medi.Formats[0].(type) {
	case *format.H264:
		enc, err := f.CreateEncoder()
		if err != nil {
			return err
		}
		encode = enc.Encode
	case *format.H265:
		enc, err := f.CreateEncoder()
		if err != nil {
			return err
		}
		encode = enc.Encode
	default:
		return errors.New("live: restream: unknown format")
	}
	var clk rtpClockMap
	write := func(au AccessUnit) error {
		ts, ok := clk.timestamp(au.PTS)
		if !ok {
			return errUpstreamBreak
		}
		pkts, err := encode(au.NALUs)
		if err != nil {
			return err
		}
		now := time.Now()
		for _, p := range pkts {
			p.Timestamp = ts
			if err := rd.stream.WritePacketRTPWithNTP(rd.medi, p, now); err != nil {
				return err
			}
		}
		return nil
	}
	for _, au := range rd.first {
		if err := write(au); err != nil {
			return err
		}
	}
	idle := time.NewTimer(restreamIdle)
	defer idle.Stop()
	for {
		select {
		case <-rd.ctx.Done():
			return nil
		case <-idle.C:
			return errors.New("live: restream: no access unit")
		case au, ok := <-rd.live:
			if !ok {
				return ErrUnknownStream
			}
			if err := write(au); err != nil {
				return err
			}
			idle.Reset(restreamIdle)
		}
	}
}

// rtpClockMap maps one connection's PTS to a 90 kHz RTP timestamp.
type rtpClockMap struct {
	started bool
	base    time.Duration
	last    time.Duration
}

// discontinuity is how far the PTS may move back (B frames) or ahead
// before it counts as a new connection's clock.
const discontinuity = 5 * time.Second

// timestamp is pts's RTP timestamp; false when pts belongs to another
// clock than the previous ones.
func (c *rtpClockMap) timestamp(pts time.Duration) (uint32, bool) {
	if !c.started {
		c.started, c.base = true, pts
	} else if pts < c.last-discontinuity || pts > c.last+discontinuity {
		return 0, false
	}
	c.last = pts
	return uint32(int64(pts-c.base) * rtpClock / int64(time.Second)), true //nolint:gosec // wraps as RTP timestamps do
}
