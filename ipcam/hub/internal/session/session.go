package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rtcbridge"
)

// The session's refusals. The RPC layer maps them to Connect codes.
var (
	// ErrBadOffer: the offer cannot be applied, or has no video slot the
	// hub can send to (invalid_argument).
	ErrBadOffer = errors.New("session: the offer cannot be answered")
	// ErrBadSlot: a slot the offer does not have (invalid_argument).
	ErrBadSlot = errors.New("session: no such slot")
	// ErrUnknownCamera: a camera without a live stream (not_found).
	ErrUnknownCamera = errors.New("session: no such camera stream")
	// ErrCodecUnsupported: no stream of the camera fits the slot's codecs
	// (failed_precondition).
	ErrCodecUnsupported = errors.New("session: the camera's codec does not fit the offer")
	// ErrClosed: the session is closed.
	ErrClosed = errors.New("session: closed")
)

// gatherTimeout bounds ICE gathering: on a LAN without STUN it only lists
// the host's addresses.
const gatherTimeout = 10 * time.Second

// rtcpBufferSize holds one RTCP datagram.
const rtcpBufferSize = 1500

// eventBuffer is how many live events a watcher may fall behind.
const eventBuffer = 256

type ctxKey struct{}

// FromContext is the session of a call that came over its data channel.
func FromContext(ctx context.Context) (*Session, bool) {
	s, ok := ctx.Value(ctxKey{}).(*Session)
	return s, ok
}

// view is what a slot shows, as SetView last set it.
type view struct {
	camera  string
	quality hubv1.LiveQuality
	epoch   uint64
}

// Session is one client's PeerConnection (A7): its video slots and its
// "rpc" data channel. It closes when the connection fails, the client
// closes the channel, or the manager closes it.
type Session struct {
	id  string
	m   *Manager
	pc  *webrtc.PeerConnection
	log *slog.Logger
	ctx context.Context
	// cancel ends ctx, the parent of every call on the data channel.
	cancel context.CancelFunc

	// negMu serialises the SDP exchanges and the slot list.
	negMu  sync.Mutex
	slots  []*slot
	seenTr map[*webrtc.RTPTransceiver]bool

	viewMu sync.Mutex // serialises SetView
	views  []view

	mu       sync.Mutex
	watchers map[chan *hubv1.WatchLiveEventsResponse]struct{}
	rpc      *webrtc.DataChannel
	bridge   *rtcbridge.Bridge
	closed   bool
	grant    *Grant

	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
	readers   sync.WaitGroup
}

// ID is the session's id, which Accept returned.
func (s *Session) ID() string { return s.id }

// Done is closed when the session closes.
func (s *Session) Done() <-chan struct{} { return s.done }

// Context is the parent of every call's context; it ends with the session.
func (s *Session) Context() context.Context { return s.ctx }

// Grant is what Hello admitted the session's device to, and false before
// Hello.
func (s *Session) Grant() (Grant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.grant == nil {
		return Grant{}, false
	}
	return *s.grant, true
}

func newSession(m *Manager, id string, pc *webrtc.PeerConnection) *Session {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{id: id, m: m, pc: pc, log: m.o.Log.With("session_id", id), cancel: cancel,
		seenTr: map[*webrtc.RTPTransceiver]bool{}, watchers: map[chan *hubv1.WatchLiveEventsResponse]struct{}{}, done: make(chan struct{})}
	s.ctx = context.WithValue(ctx, ctxKey{}, s)
	pc.OnDataChannel(s.onDataChannel)
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if st == webrtc.PeerConnectionStateFailed || st == webrtc.PeerConnectionStateClosed {
			go s.Close()
		}
	})
	return s
}

// negotiate applies an offer, makes a slot of each new recvonly video
// m-line and returns the answer with every ICE candidate.
func (s *Session) negotiate(offerSDP string) (string, error) {
	s.negMu.Lock()
	defer s.negMu.Unlock()
	if err := s.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offerSDP}); err != nil {
		return "", fmt.Errorf("%w: %w", ErrBadOffer, err)
	}
	var added []*slot
	for _, tr := range s.pc.GetTransceivers() {
		if s.seenTr[tr] || tr.Kind() != webrtc.RTPCodecTypeVideo || tr.Direction() != webrtc.RTPTransceiverDirectionSendonly {
			continue
		}
		s.seenTr[tr] = true
		sl, err := newSlot(len(s.slots)+len(added), tr.Receiver().GetParameters().Codecs, s.onBound, s.log, s.m.o.Now,
			s.m.o.replaceTrack)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrBadOffer, err)
		}
		if sl.sender, err = s.pc.AddTrack(sl.track); err != nil {
			return "", fmt.Errorf("%w: slot %d: %w", ErrBadOffer, sl.index, err)
		}
		if tr.Sender() != sl.sender {
			return "", fmt.Errorf("%w: slot %d went to another m-line", ErrBadOffer, sl.index)
		}
		added = append(added, sl)
	}
	if len(s.slots)+len(added) == 0 {
		return "", fmt.Errorf("%w: no recvonly video m-line", ErrBadOffer)
	}
	answer, err := s.pc.CreateAnswer(nil)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrBadOffer, err)
	}
	gathered := webrtc.GatheringCompletePromise(s.pc)
	if err := s.pc.SetLocalDescription(answer); err != nil {
		return "", fmt.Errorf("%w: %w", ErrBadOffer, err)
	}
	select {
	case <-gathered:
	case <-time.After(gatherTimeout):
		return "", errors.New("session: ICE gathering did not complete")
	}
	s.mu.Lock()
	closed := s.closed
	if !closed {
		for _, sl := range added {
			s.readRTCP(sl)
			s.wg.Go(func() { sl.run(s.done) })
		}
	}
	s.mu.Unlock()
	if closed {
		return "", ErrClosed
	}
	s.slots = append(s.slots, added...)
	s.viewMu.Lock()
	s.views = append(s.views, make([]view, len(added))...)
	s.viewMu.Unlock()
	return s.pc.LocalDescription().SDP, nil
}

// Negotiate renegotiates the session's SDP in the same PeerConnection: an
// offer with more slots or other codecs (§7.8). The answer is signed like
// Accept's.
func (s *Session) Negotiate(_ context.Context, offerSDP string) (answerSDP string, sig []byte, err error) {
	answerSDP, err = s.negotiate(offerSDP)
	if err != nil {
		return "", nil, err
	}
	if len(answerSDP) > crypto.MaxTranscriptPart {
		return "", nil, fmt.Errorf("%w: the answer is too large to sign", ErrBadOffer)
	}
	return answerSDP, s.m.o.Identity.Sign(crypto.AnswerTranscript(offerSDP, answerSDP, s.id)), nil
}

// readRTCP reads the client's RTCP about a slot's stream until the
// connection closes. Reading runs Pion's interceptors (the NACK responder,
// the reports); a PLI or FIR resends the cached GOP.
func (s *Session) readRTCP(sl *slot) {
	s.readers.Go(func() {
		buf := make([]byte, rtcpBufferSize)
		for {
			n, _, err := sl.sender.Read(buf)
			if err != nil {
				return
			}
			pkts, err := rtcp.Unmarshal(buf[:n])
			if err != nil {
				continue
			}
			for _, p := range pkts {
				switch p.(type) {
				case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
					sl.requestRefresh()
				}
			}
		}
	})
}

// onDataChannel serves the client's "rpc" channel through the bridge.
func (s *Session) onDataChannel(dc *webrtc.DataChannel) {
	if dc.Label() != "rpc" {
		// The hub opens the bulk channels (§7.6): a channel the client
		// opens other than "rpc" is neither served nor kept.
		dc.OnOpen(func() { _ = dc.Close() })
		return
	}
	s.mu.Lock()
	if s.rpc != nil || s.closed {
		s.mu.Unlock()
		_ = dc.Close()
		return
	}
	s.rpc = dc
	ch := &dataChannel{dc: dc, pc: s.pc}
	b := rtcbridge.New(rtcbridge.Options{
		Handler: s.m.o.Handler,
		Channel: ch,
		Context: s.ctx,
		Authorize: func(ctx context.Context, procedure string) error {
			if s.m.o.Authorize == nil {
				return nil
			}
			err := s.m.o.Authorize(ctx, s, procedure)
			if errors.Is(err, rtcbridge.ErrEndSession) {
				s.m.refused(s, "call_before_hello")
			}
			return err
		},
		// The bridge sent the refusal's close frame (a call before
		// Hello): let it leave before the connection closes.
		OnFatal:  func(error) { s.closeSoon() },
		OpenBulk: s.openBulk,
		Log:      s.log,
	})
	s.bridge = b
	s.mu.Unlock()
	dc.OnMessage(func(m webrtc.DataChannelMessage) { b.Receive(m.Data) })
	// The session lives as long as its rpc channel (A7): a client that
	// closes it is gone, and what it moved stops (X4).
	dc.OnClose(func() { go s.Close() })
}

// Close ends the session: its calls, its slots and its PeerConnection.
// It is safe to call more than once and from any goroutine but a slot's.
func (s *Session) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		b := s.bridge
		for w := range s.watchers {
			close(w)
		}
		clear(s.watchers)
		s.mu.Unlock()
		s.cancel()
		close(s.done)
		if b != nil {
			b.Close()
			// The calls' handlers end with the session, before the hub
			// closes what they use. Close is never called from a handler.
			b.Wait()
		}
		s.wg.Wait()
		_ = s.pc.Close()
		s.readers.Wait()
		s.m.forget(s)
	})
}

// Watch returns the session's live events from now on (WatchLiveEvents);
// cancel stops them. The channel closes with the session. A watcher that
// falls eventBuffer events behind loses the newest.
func (s *Session) Watch() (<-chan *hubv1.WatchLiveEventsResponse, func()) {
	ch := make(chan *hubv1.WatchLiveEventsResponse, eventBuffer)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		close(ch)
		return ch, func() {}
	}
	s.watchers[ch] = struct{}{}
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.watchers[ch]; ok {
			delete(s.watchers, ch)
			close(ch)
		}
	}
}

func (s *Session) emit(ev *hubv1.WatchLiveEventsResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for w := range s.watchers {
		select {
		case w <- ev:
		default:
			s.log.Warn("a live event watcher fell behind; an event was dropped")
		}
	}
}

// onBound reports a binding's first frame (SlotBound, FLW-30).
func (s *Session) onBound(slot int, b binding, firstTS uint32) {
	s.emit(&hubv1.WatchLiveEventsResponse{Event: &hubv1.WatchLiveEventsResponse_SlotBound{SlotBound: &hubv1.SlotBound{
		Slot: uint32(slot), CameraId: b.camera, Epoch: b.epoch, FirstRtpTimestamp: firstTS, Quality: b.quality, //nolint:gosec // G115: slot < 64
	}}})
}

// Slots is how many video slots the session has.
func (s *Session) Slots() int {
	s.negMu.Lock()
	defer s.negMu.Unlock()
	return len(s.slots)
}

// SetView binds each listed slot (§7.8): MAIN and SUB to a camera's main
// stream or substream, OFF to nothing. It checks every slot before it
// changes any: a slot the offer lacks, a camera without a live stream, or
// a stream that fits no codec of the slot refuses the whole request. A
// MAIN stream that does not fit falls back to the substream, with a
// QualityChanged event. A slot whose camera and quality stay keeps its
// binding and epoch. It returns each listed slot's epoch, and the cameras
// that a slot started showing and no other slot showed before (live.view).
func (s *Session) SetView(_ context.Context, req []*hubv1.SlotView) (epochs []*hubv1.SlotEpoch, started []string, err error) {
	s.negMu.Lock()
	slots := s.slots
	s.negMu.Unlock()
	type plan struct {
		slot     int
		b        binding
		fellBack string // the reason of a MAIN that went out as SUB
	}
	plans := make([]plan, 0, len(req))
	for _, v := range req {
		i := int(v.GetSlot())
		if i >= len(slots) {
			return nil, nil, fmt.Errorf("%w: %d", ErrBadSlot, i)
		}
		p := plan{slot: i, b: binding{camera: v.GetCameraId(), quality: v.GetQuality()}}
		if v.GetQuality() == hubv1.LiveQuality_LIVE_QUALITY_OFF {
			p.b.camera = ""
			plans = append(plans, p)
			continue
		}
		b, reason, err := s.resolve(slots[i], v.GetCameraId(), v.GetQuality())
		if err != nil {
			return nil, nil, err
		}
		p.b, p.fellBack = b, reason
		plans = append(plans, p)
	}
	if s.isClosed() {
		return nil, nil, ErrClosed
	}
	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	shown := map[string]bool{}
	for _, v := range s.views {
		if v.camera != "" {
			shown[v.camera] = true
		}
	}
	out := make([]*hubv1.SlotEpoch, 0, len(plans))
	var changed []*hubv1.WatchLiveEventsResponse
	for _, p := range plans {
		cur := &s.views[p.slot]
		if cur.camera == p.b.camera && cur.quality == p.b.quality {
			out = append(out, &hubv1.SlotEpoch{Slot: uint32(p.slot), BindingEpoch: cur.epoch}) //nolint:gosec // G115: slot < 64
			continue
		}
		cur.epoch++
		cur.camera, cur.quality = p.b.camera, p.b.quality
		p.b.epoch = cur.epoch
		select {
		case slots[p.slot].reqs <- p.b:
		case <-s.done:
			return nil, nil, ErrClosed
		}
		out = append(out, &hubv1.SlotEpoch{Slot: uint32(p.slot), BindingEpoch: cur.epoch}) //nolint:gosec // G115: slot < 64
		if p.fellBack != "" {
			changed = append(changed, &hubv1.WatchLiveEventsResponse{Event: &hubv1.WatchLiveEventsResponse_QualityChanged{
				QualityChanged: &hubv1.QualityChanged{Slot: uint32(p.slot), Quality: hubv1.LiveQuality_LIVE_QUALITY_SUB, Reason: p.fellBack}}}) //nolint:gosec // G115: slot < 64
		}
	}
	for _, ev := range changed {
		s.emit(ev)
	}
	for _, v := range s.views {
		if v.camera != "" && !shown[v.camera] {
			shown[v.camera] = true
			started = append(started, v.camera)
		}
	}
	return out, started, nil
}

// resolve finds the stream of a slot's view: a MAIN that fits no codec of
// the slot falls back to the substream, and reason says why.
func (s *Session) resolve(sl *slot, cam string, q hubv1.LiveQuality) (b binding, reason string, err error) {
	profile := live.ProfileSub
	if q == hubv1.LiveQuality_LIVE_QUALITY_MAIN {
		profile = live.ProfileMain
	}
	st, err := s.m.o.Live.Stream(cam, profile)
	if err != nil {
		return binding{}, "", fmt.Errorf("%w: %w", ErrUnknownCamera, err)
	}
	b = binding{stream: st, camera: cam, quality: q, sub: profile == live.ProfileSub, lookup: s.lookup(cam, profile)}
	_, why := chooseCodec(st.Codec(), b.sub, sl.offered)
	switch {
	case why == "" || why == reasonNoProfile:
		// It fits, or it is not known yet: the slot decides at its first
		// frame.
		return b, "", nil
	case profile == live.ProfileMain:
		sub, err := s.m.o.Live.Stream(cam, live.ProfileSub)
		if err == nil {
			if _, subWhy := chooseCodec(sub.Codec(), true, sl.offered); subWhy == "" || subWhy == reasonNoProfile {
				return binding{stream: sub, camera: cam, quality: hubv1.LiveQuality_LIVE_QUALITY_SUB, sub: true,
					lookup: s.lookup(cam, live.ProfileSub)}, why, nil
			}
		}
	}
	return binding{}, "", fmt.Errorf("%w: %s", ErrCodecUnsupported, why)
}

func (s *Session) lookup(cam string, p live.Profile) func() (live.Stream, error) {
	return func() (live.Stream, error) { return s.m.o.Live.Stream(cam, p) }
}

func (s *Session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Fingerprints are the DTLS certificate fingerprints of the two ends, as
// the SDP carries them ("sha-256 AB:CD:..."), for Hello's transcript
// (CTR-10).
func (s *Session) Fingerprints() (local, remote []byte, err error) {
	ld, rd := s.pc.CurrentLocalDescription(), s.pc.CurrentRemoteDescription()
	if ld == nil || rd == nil {
		return nil, nil, errors.New("session: no negotiated description")
	}
	l, err := sdpFingerprint(ld.SDP)
	if err != nil {
		return nil, nil, err
	}
	r, err := sdpFingerprint(rd.SDP)
	if err != nil {
		return nil, nil, err
	}
	return l, r, nil
}
