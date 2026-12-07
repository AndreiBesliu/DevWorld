package rpc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	rtcv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/rtc/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

var testProtocol = &commonv1.ProtocolInfo{Component: "hub", BuildVersion: "test", ApiLevel: 1, MinPeerApiLevel: 1}

// rtcHub is a hub's session manager over the rpc handler, with a pairing
// whose owner is ownerKey.
type rtcHub struct {
	m        *session.Manager
	id       *crypto.Identity
	db       *catalog.DB
	ownerKey *ecdsa.PrivateKey
}

// rtcOptions change the hub's pieces.
type rtcOptions struct {
	deps    func(*Deps)
	live    live.Gateway
	onClose func(string)
	// connectTimeout is the session manager's time to connect and Hello.
	connectTimeout time.Duration
}

func newRTCHub(t *testing.T, o rtcOptions) *rtcHub {
	t.Helper()
	dir := t.TempDir()
	db, err := catalog.Open(t.Context(), filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := config.Open(t.Context(), db, audit.Writer{})
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := crypto.NewSealer(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := crypto.LoadOrCreateIdentity(t.Context(), sealer, filepath.Join(dir, "keys"), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := pairing.New(pairing.Deps{Catalog: db, Identity: id, HubID: testHubID, TicketPath: filepath.Join(dir, "ticket.txt"),
		Now: time.Now, Rand: rand.Reader, Log: slog.New(slog.DiscardHandler)})
	owner, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tk, err := p.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	spki := mustSPKI(t, &owner.PublicKey)
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	if _, err := p.Claim(t.Context(), &hubv1.PairDeviceRequest{TicketId: tk.GetTicketId(), DevicePublicKey: spki, Nonce: nonce,
		DeviceName: "Galaxy A54", Proof: pairing.Proof(tk.GetSecret(), testHubID, "", spki, nonce)}); err != nil {
		t.Fatal(err)
	}
	comps := health.NewComponents(func() time.Time { return started })
	deps := Deps{HubID: testHubID, Protocol: testProtocol, StartedAt: started, Config: store, Catalog: db, Health: comps}
	if o.deps != nil {
		o.deps(&deps)
	}
	g := o.live
	if g == nil {
		g = noStreams{}
	}
	m, err := session.New(session.Options{Live: g, Identity: id, HubID: testHubID, Protocol: testProtocol, Trust: p.Trusted,
		Handler: New(deps), Authorize: Authorize, Tier: health.TierH2, OnClose: o.onClose,
		ConnectTimeout: o.connectTimeout, Audit: func(ctx context.Context, e audit.Event) error { return audit.Append(ctx, db, e) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	return &rtcHub{m: m, id: id, db: db, ownerKey: owner}
}

func mustSPKI(t *testing.T, k *ecdsa.PublicKey) []byte {
	t.Helper()
	b, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// noStreams is a live gateway without cameras.
type noStreams struct{}

func (noStreams) Apply(context.Context, []live.StreamSpec) error { return nil }
func (noStreams) Stream(string, live.Profile) (live.Stream, error) {
	return nil, live.ErrUnknownStream
}
func (noStreams) Status(string, live.Profile) live.StreamStatus { return live.StreamStatus{} }
func (noStreams) Close()                                        {}

// rtcClient is a Pion client that speaks rtc.v1 frames on "rpc".
type rtcClient struct {
	pc     *webrtc.PeerConnection
	dc     *webrtc.DataChannel
	sid    string
	open   chan struct{}
	mu     sync.Mutex
	frames map[uint64][]*rtcv1.Frame
	notify chan struct{}
	nextID uint64
	aus    chan struct{} // a video packet arrived
	// bulks are the bytes of the hub's bulk channels, by label.
	bulks map[string]*bulkRecv
}

// bulkRecv is a bulk channel the hub opened, and its bytes.
type bulkRecv struct {
	dc   *webrtc.DataChannel
	data []byte
}

func dialHub(t *testing.T, h *rtcHub, slots int) *rtcClient {
	t.Helper()
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264,
		ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f"}, PayloadType: 102},
		webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	var se webrtc.SettingEngine
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	c := &rtcClient{pc: pc, open: make(chan struct{}), frames: map[uint64][]*rtcv1.Frame{}, notify: make(chan struct{}, 1),
		aus: make(chan struct{}, 1), bulks: map[string]*bulkRecv{}}
	for range slots {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		go func() {
			for {
				if _, _, err := tr.ReadRTP(); err != nil {
					return
				}
				select {
				case c.aus <- struct{}{}:
				default:
				}
			}
		}()
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if !strings.HasPrefix(dc.Label(), "bulk/") {
			return
		}
		b := &bulkRecv{dc: dc}
		c.mu.Lock()
		c.bulks[dc.Label()] = b
		c.mu.Unlock()
		dc.OnMessage(func(m webrtc.DataChannelMessage) {
			c.mu.Lock()
			b.data = append(b.data, m.Data...)
			c.mu.Unlock()
		})
	})
	if c.dc, err = pc.CreateDataChannel("rpc", nil); err != nil {
		t.Fatal(err)
	}
	c.dc.OnOpen(func() { close(c.open) })
	c.dc.OnMessage(func(m webrtc.DataChannelMessage) {
		f := &rtcv1.Frame{}
		if proto.Unmarshal(m.Data, f) != nil {
			return
		}
		c.mu.Lock()
		c.frames[f.GetCallId()] = append(c.frames[f.GetCallId()], f)
		c.mu.Unlock()
		select {
		case c.notify <- struct{}{}:
		default:
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	sid, answer, _, err := h.m.Accept(t.Context(), pc.LocalDescription().SDP)
	if err != nil {
		t.Fatal(err)
	}
	c.sid = sid
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.open:
	case <-time.After(30 * time.Second): // ICE+DTLS+SCTP on a loaded CI runner
		t.Fatal("the rpc channel did not open")
	}
	return c
}

func (c *rtcClient) send(t *testing.T, f *rtcv1.Frame) {
	t.Helper()
	b, err := proto.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.dc.Send(b); err != nil {
		t.Fatal(err)
	}
}

// bulk waits for n bytes on call id's bulk channel, closes it as a client
// does once it has them all, and returns them.
func (c *rtcClient) bulk(t *testing.T, id uint64, n int) []byte {
	t.Helper()
	label := "bulk/" + strconv.FormatUint(id, 10)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		b := c.bulks[label]
		var got []byte
		if b != nil && len(b.data) >= n {
			got = append([]byte(nil), b.data...)
		}
		c.mu.Unlock()
		if got != nil {
			_ = b.dc.Close()
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s: fewer than %d bytes", label, n)
	return nil
}

// start opens a call with one request message and returns its id.
func (c *rtcClient) start(t *testing.T, procedure string, req proto.Message) uint64 {
	t.Helper()
	c.nextID++
	id := c.nextID
	b, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	c.send(t, &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Open{Open: &rtcv1.CallOpen{Procedure: procedure}}})
	c.send(t, &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Message{Message: b}})
	c.send(t, &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_HalfClose{HalfClose: &rtcv1.HalfClose{}}})
	return id
}

// wait waits for call id's close and returns its messages and status.
func (c *rtcClient) wait(t *testing.T, id uint64) ([][]byte, *commonv1.Status) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		c.mu.Lock()
		fs := c.frames[id]
		c.mu.Unlock()
		var msgs [][]byte
		var cur []byte
		for _, f := range fs {
			if cl := f.GetClose(); cl != nil {
				return msgs, cl.GetStatus()
			}
			cur = append(cur, f.GetMessage()...)
			if !f.GetContinued() {
				msgs, cur = append(msgs, cur), nil
			}
		}
		select {
		case <-c.notify:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("call %d did not close in 10 s", id)
		}
	}
}

// messages are call id's messages so far.
func (c *rtcClient) messages(id uint64) [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	var msgs [][]byte
	var cur []byte
	for _, f := range c.frames[id] {
		if f.GetClose() != nil {
			break
		}
		cur = append(cur, f.GetMessage()...)
		if !f.GetContinued() {
			msgs, cur = append(msgs, cur), nil
		}
	}
	return msgs
}

// call makes a unary call and decodes its response into res.
func (c *rtcClient) call(t *testing.T, procedure string, req, res proto.Message) *commonv1.Status {
	t.Helper()
	msgs, st := c.wait(t, c.start(t, procedure, req))
	if st.GetCode() == 0 && res != nil {
		if len(msgs) != 1 {
			t.Fatalf("%s: %d messages", procedure, len(msgs))
		}
		if err := proto.Unmarshal(msgs[0], res); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

// fingerprints are the client's and the hub's DTLS fingerprints, from the
// SDP.
func (c *rtcClient) fingerprints(t *testing.T) (client, hub []byte) {
	t.Helper()
	parse := func(sdp string) []byte {
		for line := range strings.SplitSeq(sdp, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "a=fingerprint:sha-256 "); ok {
				b, err := hex.DecodeString(strings.ReplaceAll(v, ":", ""))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
		}
		t.Fatal("no fingerprint")
		return nil
	}
	return parse(c.pc.LocalDescription().SDP), parse(c.pc.RemoteDescription().SDP)
}

// helloRequest is a Hello signed by key over the given fingerprints.
func (c *rtcClient) helloRequest(t *testing.T, key *ecdsa.PrivateKey, fpClient, fpHub []byte) *hubv1.HelloRequest {
	t.Helper()
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	sum := sha256.Sum256(crypto.HelloTranscript("client", c.sid, fpClient, fpHub, nonce))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return &hubv1.HelloRequest{Protocol: &commonv1.ProtocolInfo{Component: "app-android", ApiLevel: 1, MinPeerApiLevel: 1},
		DevicePublicKey: mustSPKI(t, &key.PublicKey), ClientNonce: nonce, Signature: sig}
}

// hello says Hello as the hub's owner and fails the test on an error.
func (c *rtcClient) hello(t *testing.T, h *rtcHub) *hubv1.HelloResponse {
	t.Helper()
	fc, fh := c.fingerprints(t)
	res := &hubv1.HelloResponse{}
	if st := c.call(t, helloProcedure, c.helloRequest(t, h.ownerKey, fc, fh), res); st.GetCode() != 0 {
		t.Fatalf("Hello: %v", st)
	}
	return res
}

// waitClosed waits until the hub forgot the session.
func waitClosed(t *testing.T, h *rtcHub, sid string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := h.m.Session(sid); errors.Is(err, session.ErrUnknownSession) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the session is still open after 10 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
