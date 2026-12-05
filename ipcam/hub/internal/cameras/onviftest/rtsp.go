package onviftest

import (
	"context"
	"errors"
	"net"
	"slices"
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

// RTSP is a simulated camera's RTSP server: a stream per profile, at
// /Profile_1 and /Profile_2, H.264 (h264.go) or H.265 (h265.go), made from
// the profile's encoder configuration
// as it is when a session starts (so a SetVideoEncoderConfiguration shows
// in the next session). It takes the camera's account, by HTTP basic or
// digest, when Config.User is set.
type RTSP struct {
	// BFrames adds two B frames before each P frame.
	BFrames bool
	// MaxSessions is how many sessions the camera serves at once; past it
	// a SETUP gets 453 Not Enough Bandwidth (CAMERA_SESSION_LIMIT). 0 is
	// no limit.
	MaxSessions int
	// NoMedia takes PLAY and then sends no packet.
	NoMedia bool
}

// rtspServer serves the camera's streams.
type rtspServer struct {
	sim    *Sim
	server *gortsplib.Server

	mu       sync.Mutex
	sessions map[*gortsplib.ServerConn]*rtspSession
	active   map[*gortsplib.ServerSession]bool
	refused  int
	requests []string // each request's method, with " auth" when it carried credentials
	wg       sync.WaitGroup
}

// rtspSession is a connection's stream.
type rtspSession struct {
	stream  *gortsplib.ServerStream
	medi    *description.Media
	encoder Encoder
	frames  []frame
	ctx     context.Context
	stop    func()
}

// startRTSP starts the camera's RTSP server on its Host.
func (s *Sim) startRTSP() error {
	r := &rtspServer{sim: s, sessions: map[*gortsplib.ServerConn]*rtspSession{}, active: map[*gortsplib.ServerSession]bool{}}
	r.server = &gortsplib.Server{Handler: r, RTSPAddress: net.JoinHostPort(r.sim.cfg.Host, "0"), WriteQueueSize: 4096}
	if err := r.server.Start(); err != nil {
		return err
	}
	s.rtsp = r
	return nil
}

// close stops the server and its streams.
func (r *rtspServer) close() {
	r.server.Close()
	r.mu.Lock()
	for _, ss := range r.sessions {
		ss.stop()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// RTSPURL is the stream of profile (MainProfile or SubProfile), without
// credentials; "" on a camera without RTSP.
func (s *Sim) RTSPURL(profile string) string {
	if s.rtsp == nil {
		return ""
	}
	return "rtsp://" + s.rtsp.server.NetListener().Addr().String() + "/" + profile
}

// RTSPRefused is how many SETUPs the session limit refused.
func (s *Sim) RTSPRefused() int {
	if s.rtsp == nil {
		return 0
	}
	s.rtsp.mu.Lock()
	defer s.rtsp.mu.Unlock()
	return s.rtsp.refused
}

// OnRequest records each request's method, and whether it carried
// credentials.
func (r *rtspServer) OnRequest(_ *gortsplib.ServerConn, req *base.Request) {
	m := string(req.Method)
	if _, ok := req.Header["Authorization"]; ok {
		m += " auth"
	}
	r.mu.Lock()
	r.requests = append(r.requests, m)
	r.mu.Unlock()
}

// RTSPRequests are the RTSP requests the camera received: each method,
// with " auth" when it carried credentials.
func (s *Sim) RTSPRequests() []string {
	if s.rtsp == nil {
		return nil
	}
	s.rtsp.mu.Lock()
	defer s.rtsp.mu.Unlock()
	return slices.Clone(s.rtsp.requests)
}

// OnSessionClose forgets a closed session.
func (r *rtspServer) OnSessionClose(ctx *gortsplib.ServerHandlerOnSessionCloseCtx) {
	r.mu.Lock()
	delete(r.active, ctx.Session)
	r.mu.Unlock()
}

// OnConnClose ends the stream of a connection that closed.
func (r *rtspServer) OnConnClose(ctx *gortsplib.ServerHandlerOnConnCloseCtx) {
	r.mu.Lock()
	ss := r.sessions[ctx.Conn]
	delete(r.sessions, ctx.Conn)
	r.mu.Unlock()
	if ss != nil {
		ss.stop()
	}
}

// authorized checks the request's credentials when the camera has an
// account.
func (r *rtspServer) authorized(conn *gortsplib.ServerConn, req *base.Request) bool {
	user, pass := r.sim.account()
	return user == "" || conn.VerifyCredentials(req, user, pass)
}

// OnDescribe gives the connection a stream of the path's profile.
func (r *rtspServer) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if !r.authorized(ctx.Conn, ctx.Request) {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	profile := strings.Trim(ctx.Path, "/")
	if profile != MainProfile && profile != SubProfile {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	e := r.sim.Encoder(profile)
	bFrames := r.sim.cfg.RTSP.BFrames
	var forma format.Format
	var frames []frame
	if e.Codec == "H265" {
		forma = &format.H265{PayloadTyp: 96, VPS: h265VPS, SPS: h265SPS, PPS: h265PPS}
		frames = gop265(e)
	} else {
		sps, pps := makeSPS(e, bFrames), makePPS()
		forma = &format.H264{PayloadTyp: 96, PacketizationMode: 1, SPS: sps, PPS: pps}
		frames = gop(e, bFrames, sps, pps)
	}
	medi := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{forma}}
	stream := &gortsplib.ServerStream{Server: r.server, Desc: &description.Session{Medias: []*description.Media{medi}}}
	if err := stream.Initialize(); err != nil {
		return &base.Response{StatusCode: base.StatusInternalServerError}, nil, err
	}
	sctx, cancel := context.WithCancel(context.Background())
	ss := &rtspSession{stream: stream, medi: medi, encoder: e, frames: frames, ctx: sctx,
		stop: func() { cancel(); stream.Close() }}
	r.mu.Lock()
	if old := r.sessions[ctx.Conn]; old != nil {
		old.stop()
	}
	r.sessions[ctx.Conn] = ss
	r.mu.Unlock()
	return &base.Response{StatusCode: base.StatusOK}, stream, nil
}

// errSessionLimit is a SETUP past MaxSessions.
var errSessionLimit = errors.New("onviftest: too many RTSP sessions")

// OnSetup sets the connection's stream up, within MaxSessions.
func (r *rtspServer) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if !r.authorized(ctx.Conn, ctx.Request) {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ss := r.sessions[ctx.Conn]
	if ss == nil {
		return &base.Response{StatusCode: base.StatusBadRequest}, nil, errors.New("SETUP before DESCRIBE")
	}
	if limit := r.sim.cfg.RTSP.MaxSessions; limit > 0 && !r.active[ctx.Session] && len(r.active) >= limit {
		r.refused++
		return &base.Response{StatusCode: base.StatusNotEnoughBandwidth}, nil, errSessionLimit
	}
	r.active[ctx.Session] = true
	return &base.Response{StatusCode: base.StatusOK}, ss.stream, nil
}

// OnPlay starts the connection's stream at an IDR.
func (r *rtspServer) OnPlay(ctx *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	r.mu.Lock()
	ss := r.sessions[ctx.Conn]
	r.mu.Unlock()
	if ss == nil {
		return &base.Response{StatusCode: base.StatusBadRequest}, errors.New("PLAY before DESCRIBE")
	}
	if r.sim.cfg.RTSP.NoMedia {
		return &base.Response{StatusCode: base.StatusOK}, nil
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.publish(ss)
	}()
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// publish writes the session's GOP in a loop, each frame when it is due in
// decode order, with its presentation time as the RTP timestamp.
func (r *rtspServer) publish(ss *rtspSession) {
	var encode func([][]byte) ([]*rtp.Packet, error)
	switch f := ss.medi.Formats[0].(type) {
	case *format.H264:
		enc, err := f.CreateEncoder()
		if err != nil {
			return
		}
		encode = enc.Encode
	case *format.H265:
		enc, err := f.CreateEncoder()
		if err != nil {
			return
		}
		encode = enc.Encode
	default:
		return
	}
	fps := max(ss.encoder.FPS, 1)
	step := time.Second / time.Duration(fps)
	start := time.Now()
	n := len(ss.frames)
	for i := 0; ; i++ {
		due := start.Add(time.Duration(i) * step)
		if wait := time.Until(due); wait > 0 {
			select {
			case <-ss.ctx.Done():
				return
			case <-time.After(wait):
			}
		}
		if ss.ctx.Err() != nil {
			return
		}
		f := ss.frames[i%n]
		pts := (i/n)*n + f.pts
		pkts, err := encode(f.nalus)
		if err != nil {
			return
		}
		for _, p := range pkts {
			// Two frames of delay, so that a B frame's time is never
			// before its decode time.
			p.Timestamp = uint32(int64(pts+2) * 90000 / int64(fps)) //nolint:gosec // wraps as RTP timestamps do
			if ss.stream.WritePacketRTPWithNTP(ss.medi, p, due) != nil {
				return
			}
		}
	}
}

// RTSPConns is how many connections hold a stream (DESCRIBE until close).
func (s *Sim) RTSPConns() int {
	if s.rtsp == nil {
		return 0
	}
	s.rtsp.mu.Lock()
	defer s.rtsp.mu.Unlock()
	return len(s.rtsp.sessions)
}

// RTSPDrop closes every RTSP connection, as a camera that reboots or loses
// its link does.
func (s *Sim) RTSPDrop() {
	if s.rtsp == nil {
		return
	}
	s.rtsp.mu.Lock()
	conns := make([]*gortsplib.ServerConn, 0, len(s.rtsp.sessions))
	for c := range s.rtsp.sessions {
		conns = append(conns, c)
	}
	s.rtsp.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}
