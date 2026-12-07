// Package session is the hub's WebRTC side (§4.4, §8.3): one Pion
// PeerConnection per client session (A7), whose recvonly video m-lines are
// slots bound to cameras by LiveService, and whose "rpc" data channel
// carries the Connect API through rtcbridge. All sessions share one ICE UDP
// port. The slot writer and the codec choice are ported from the video
// spike (T48).
package session

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rtcbridge"
)

// The manager's refusals.
var (
	// ErrTooManySessions: the tier's concurrent sessions are taken
	// (resource_exhausted, HUB-26).
	ErrTooManySessions = errors.New("session: the hub serves no more live sessions")
	// ErrUnknownSession: no open session has the id (not_found).
	ErrUnknownSession = errors.New("session: no such session")
)

// DefaultICEPort is the hub's ICE UDP port (§4.2, HUB-02).
const DefaultICEPort = 7445

// nackBuffer is how many sent packets the NACK responder keeps per stream.
const nackBuffer = 512

// connectTimeout closes a session whose client has not connected and said
// Hello by then: an unauthenticated LAN device cannot hold a session slot
// (AM-02).
const connectTimeout = 15 * time.Second

// Options configure a Manager.
type Options struct {
	Live     live.Gateway
	Identity *crypto.Identity
	HubID    string
	// Protocol is the hub's ProtocolInfo, which Hello returns and checks
	// the client's against.
	Protocol *commonv1.ProtocolInfo
	// Trust finds a trusted device by its key (pairing.Trusted).
	Trust func(ctx context.Context, dkSPKI []byte) (pairing.Device, bool, error)
	// Handler serves the calls of the "rpc" data channels: rpc.New's.
	Handler http.Handler
	// Authorize, when set, checks each call before its handler (Hello
	// first, permissions).
	Authorize func(ctx context.Context, s *Session, procedure string) error
	// ICEPort is the UDP port of every session's ICE (DefaultICEPort); 0
	// picks a free one (tests).
	ICEPort int
	// MDNS resolves the .local candidates of browsers.
	MDNS bool
	// Tier bounds the concurrent sessions.
	Tier health.Tier
	// OnClose, when set, is told each session that closes, on its own
	// goroutine (PTZ stops what the session moved, X4).
	OnClose func(sessionID string)
	// ConnectTimeout overrides connectTimeout (tests); Trust nil skips its
	// Hello check (tests without Hello).
	ConnectTimeout time.Duration
	// Audit, when set, writes the session.refused rows (audit.Append).
	Audit func(ctx context.Context, e audit.Event) error
	Now   func() time.Time
	Log   *slog.Logger

	// replaceTrack replaces RTPSender.ReplaceTrack (tests).
	replaceTrack func(*webrtc.RTPSender, webrtc.TrackLocal) error
}

// Manager answers offers and keeps the open sessions.
type Manager struct {
	o   Options
	ref refusals
	api *webrtc.API
	udp net.PacketConn
	mux ice.UDPMux

	mu       sync.Mutex
	sessions map[string]*Session
	pending  int
	closed   bool

	// onClose counts the OnClose callbacks that run; Shutdown waits for
	// them, so that a session's PTZ Stop is sent before the hub exits.
	onClose sync.WaitGroup
}

// New opens the ICE UDP port and returns a Manager.
func New(o Options) (*Manager, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.replaceTrack == nil {
		o.replaceTrack = (*webrtc.RTPSender).ReplaceTrack
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = connectTimeout
	}
	// Pion's own logs name addresses: they are off.
	quiet := &logging.DefaultLoggerFactory{Writer: io.Discard, DefaultLogLevel: logging.LogLevelDisabled}
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{Port: o.ICEPort})
	if err != nil {
		return nil, fmt.Errorf("session: open the ICE port: %w", err)
	}
	mux := webrtc.NewICEUDPMux(quiet.NewLogger("ice"), udp)
	me := &webrtc.MediaEngine{}
	ir := &interceptor.Registry{}
	err = registerCodecs(me)
	if err == nil {
		err = webrtc.ConfigureNackWithOptions(me, ir, nil, nack.ResponderSize(nackBuffer))
	}
	if err == nil {
		err = webrtc.ConfigureRTCPReports(ir)
	}
	if err == nil {
		err = webrtc.ConfigureTWCCHeaderExtensionSender(me, ir)
	}
	if err != nil {
		_ = mux.Close()
		_ = udp.Close()
		return nil, fmt.Errorf("session: %w", err)
	}
	var se webrtc.SettingEngine
	se.LoggerFactory = quiet
	se.SetICEUDPMux(mux)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	if o.MDNS {
		se.SetICEMulticastDNSMode(ice.MulticastDNSModeQueryOnly)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se))
	return &Manager{o: o, api: api, udp: udp, mux: mux, sessions: map[string]*Session{}}, nil
}

// ICEPort is the UDP port the sessions' ICE listens on.
func (m *Manager) ICEPort() int {
	if a, ok := m.udp.LocalAddr().(*net.UDPAddr); ok {
		return a.Port
	}
	return 0
}

// Accept answers a client's offer with a new session (§8.3 step 3). The
// answer holds every ICE candidate, and its signature is HIK's over
// sha256(offer) ‖ answer ‖ session_id.
func (m *Manager) Accept(_ context.Context, offerSDP string) (sessionID, answerSDP string, sig []byte, err error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", "", nil, ErrClosed
	}
	if len(m.sessions)+m.pending >= m.o.Tier.MaxSessions() {
		m.mu.Unlock()
		return "", "", nil, ErrTooManySessions
	}
	m.pending++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.pending--
		m.mu.Unlock()
	}()
	uid, err := uuid.NewV7()
	if err != nil {
		return "", "", nil, fmt.Errorf("session: %w", err)
	}
	id := uid.String()
	pc, err := m.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", "", nil, fmt.Errorf("session: %w", err)
	}
	s := newSession(m, id, pc)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		s.Close()
		return "", "", nil, ErrClosed
	}
	m.sessions[id] = s
	m.mu.Unlock()
	answerSDP, err = s.negotiate(offerSDP)
	if err == nil && len(answerSDP) > crypto.MaxTranscriptPart {
		err = fmt.Errorf("%w: the answer is too large to sign", ErrBadOffer)
	}
	if err != nil {
		s.Close()
		return "", "", nil, err
	}
	go m.closeUnconnected(s)
	s.log.Info("live session opened", "slots", s.Slots())
	return id, answerSDP, m.o.Identity.Sign(crypto.AnswerTranscript(offerSDP, answerSDP, id)), nil
}

// closeUnconnected closes s when its client has not connected, or has not
// said Hello, in time.
func (m *Manager) closeUnconnected(s *Session) {
	t := time.NewTimer(m.o.ConnectTimeout)
	defer t.Stop()
	select {
	case <-s.done:
	case <-t.C:
		if s.pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
			s.log.Info("live session closed: the client did not connect")
			s.Close()
			return
		}
		if _, ok := s.Grant(); !ok && m.o.Trust != nil {
			s.log.Info("live session closed: the client did not say Hello")
			s.Close()
		}
	}
}

// Session is the open session id.
func (m *Manager) Session(id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, ErrUnknownSession
	}
	return s, nil
}

// AddCandidate adds a client's trickled ICE candidate; an empty one, the
// end of the candidates, is ignored.
func (m *Manager) AddCandidate(id, candidate string) error {
	s, err := m.Session(id)
	if err != nil {
		return err
	}
	if strings.TrimSpace(candidate) == "" {
		return nil
	}
	if err := s.pc.AddICECandidate(webrtc.ICECandidateInit{Candidate: candidate}); err != nil {
		return fmt.Errorf("%w: the candidate: %w", ErrBadOffer, err)
	}
	return nil
}

// Close closes session id.
func (m *Manager) Close(id string) error {
	s, err := m.Session(id)
	if err != nil {
		return err
	}
	s.Close()
	return nil
}

// Count is how many sessions are open.
func (m *Manager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// Shutdown closes every session and the ICE port.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closed = true
	all := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	for _, s := range all {
		s.Close()
	}
	m.onClose.Wait()
	m.flushRefused()
	_ = m.mux.Close()
	_ = m.udp.Close()
}

// forget drops a closed session.
func (m *Manager) forget(s *Session) {
	m.mu.Lock()
	_, ok := m.sessions[s.id]
	delete(m.sessions, s.id)
	m.mu.Unlock()
	if ok {
		s.log.Info("live session closed")
		if m.o.OnClose != nil {
			m.onClose.Go(func() { m.o.OnClose(s.id) })
		}
	}
}

// sdpFingerprint is the session-level or first media-level DTLS
// fingerprint of an SDP, "sha-256 AB:CD:...", as its digest bytes.
func sdpFingerprint(sdp string) ([]byte, error) {
	for line := range strings.SplitSeq(sdp, "\n") {
		v, ok := strings.CutPrefix(strings.TrimSpace(line), "a=fingerprint:")
		if !ok {
			continue
		}
		alg, hexFP, ok := strings.Cut(v, " ")
		if !ok || !strings.EqualFold(alg, "sha-256") {
			continue
		}
		b, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(hexFP), ":", ""))
		if err != nil || len(b) != 32 {
			return nil, errors.New("session: a malformed DTLS fingerprint")
		}
		return b, nil
	}
	return nil, errors.New("session: no sha-256 DTLS fingerprint")
}

// dataChannel adapts Pion's data channel to rtcbridge.Channel.
type dataChannel struct {
	dc *webrtc.DataChannel
	pc *webrtc.PeerConnection
}

func (d *dataChannel) Send(msg []byte) error  { return d.dc.Send(msg) }
func (d *dataChannel) BufferedAmount() uint64 { return d.dc.BufferedAmount() }

func (d *dataChannel) OnBufferedAmountLow(f func()) {
	d.dc.SetBufferedAmountLowThreshold(rtcbridge.LowWater)
	d.dc.OnBufferedAmountLow(f)
}

func (d *dataChannel) MaxMessageSize() int {
	if sctp := d.pc.SCTP(); sctp != nil {
		return int(sctp.GetCapabilities().MaxMessageSize)
	}
	return 0
}
