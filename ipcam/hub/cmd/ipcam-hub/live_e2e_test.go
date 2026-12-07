package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	rtcv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/rtc/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
)

// The e2e camera's login.
const (
	e2eUser = "admin"
	e2ePass = "e2e-" + "cam-pass"
)

// lanClient speaks LanService to a serve's LAN port and records the
// certificate's SPKI, as the app's lan-http plugin does.
type lanClient struct {
	hubv1connect.LanServiceClient

	mu   sync.Mutex
	spki []byte
}

func newLanClient(port int) *lanClient {
	c := &lanClient{}
	hc := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // G402: HIK's signature over the SPKI is checked instead (T42)
		VerifyConnection: func(cs tls.ConnectionState) error {
			c.mu.Lock()
			c.spki = cs.PeerCertificates[0].RawSubjectPublicKeyInfo
			c.mu.Unlock()
			return nil
		}}}}
	c.LanServiceClient = hubv1connect.NewLanServiceClient(hc, "https://127.0.0.1:"+strconv.Itoa(port))
	return c
}

// device is an app install: its key, and what pairing pinned.
type device struct {
	key   *ecdsa.PrivateKey
	spki  []byte
	hubID string
	hik   ed25519.PublicKey
}

func newDevice(t *testing.T) *device {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return &device{key: k, spki: spki}
}

// pair reads the ticket from data, checks GetIdentity against its key and
// claims the hub (§8.1, F1.X2).
func (d *device) pair(t *testing.T, lan *lanClient, data string) error {
	t.Helper()
	tk, err := pairing.ReadTicketFile(filepath.Join(data, "pairing", "ticket.txt"))
	if err != nil {
		t.Fatal(err)
	}
	d.hubID, d.hik = tk.GetHubId(), ed25519.PublicKey(tk.GetHubPublicKey())
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	id, err := lan.GetIdentity(t.Context(), connect.NewRequest(&hubv1.GetIdentityRequest{Nonce: nonce}))
	if err != nil {
		t.Fatalf("GetIdentity: %v", err)
	}
	lan.mu.Lock()
	spki := lan.spki
	lan.mu.Unlock()
	if id.Msg.GetHubId() != d.hubID || !ed25519.Verify(d.hik, crypto.LanIDTranscript(nonce, d.hubID, spki), id.Msg.GetSignature()) {
		t.Fatal("GetIdentity is not signed by the ticket's key over the certificate")
	}
	pn := make([]byte, 16)
	_, _ = rand.Read(pn)
	_, err = lan.PairDevice(t.Context(), connect.NewRequest(&hubv1.PairDeviceRequest{TicketId: tk.GetTicketId(), DevicePublicKey: d.spki,
		Nonce: pn, DeviceName: "Galaxy A54", Proof: pairing.Proof(tk.GetSecret(), d.hubID, "", d.spki, pn)}))
	return err
}

// e2eClient is a Pion viewer with slots video slots and the "rpc" channel.
type e2eClient struct {
	pc     *webrtc.PeerConnection
	dc     *webrtc.DataChannel
	sid    string
	nextID uint64

	mu      sync.Mutex
	frames  map[uint64][]*rtcv1.Frame
	firstAt map[string]time.Time // track id -> first RTP packet
	bulks   map[string]*e2eBulk  // the hub's bulk channels, by label
}

// connect offers over LanService and checks the answer's signature.
func (d *device) connect(t *testing.T, lan *lanClient, slots int) *e2eClient {
	t.Helper()
	me := &webrtc.MediaEngine{}
	for i, plid := range []string{"42e01f", "4d001f", "640028"} {
		if err := me.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264,
			ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + plid},
			PayloadType: webrtc.PayloadType(102 + i)}, webrtc.RTPCodecTypeVideo); err != nil {
			t.Fatal(err)
		}
	}
	var se webrtc.SettingEngine
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	c := &e2eClient{pc: pc, frames: map[uint64][]*rtcv1.Frame{}, firstAt: map[string]time.Time{}, bulks: map[string]*e2eBulk{}}
	pc.OnDataChannel(c.onBulk)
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
				c.mu.Lock()
				if _, ok := c.firstAt[tr.ID()]; !ok {
					c.firstAt[tr.ID()] = time.Now()
				}
				c.mu.Unlock()
			}
		}()
	})
	open := make(chan struct{})
	if c.dc, err = pc.CreateDataChannel("rpc", nil); err != nil {
		t.Fatal(err)
	}
	c.dc.OnOpen(func() { close(open) })
	c.dc.OnMessage(func(m webrtc.DataChannelMessage) {
		f := &rtcv1.Frame{}
		if proto.Unmarshal(m.Data, f) == nil {
			c.mu.Lock()
			c.frames[f.GetCallId()] = append(c.frames[f.GetCallId()], f)
			c.mu.Unlock()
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
	sdp := pc.LocalDescription().SDP
	res, err := lan.Offer(t.Context(), connect.NewRequest(&hubv1.OfferRequest{OfferSdp: sdp}))
	if err != nil {
		t.Fatalf("Offer: %v", err)
	}
	c.sid = res.Msg.GetSessionId()
	if !ed25519.Verify(d.hik, crypto.AnswerTranscript(sdp, res.Msg.GetAnswerSdp(), c.sid), res.Msg.GetSignature()) {
		t.Fatal("the answer is not signed by the pinned key")
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: res.Msg.GetAnswerSdp()}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-open:
	case <-time.After(15 * time.Second):
		t.Fatal("the rpc channel did not open")
	}
	return c
}

// call makes a unary call on the channel and decodes its response.
func (c *e2eClient) call(t *testing.T, procedure string, req, res proto.Message) *commonv1.Status {
	t.Helper()
	c.nextID++
	id := c.nextID
	b, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*rtcv1.Frame{
		{CallId: id, Body: &rtcv1.Frame_Open{Open: &rtcv1.CallOpen{Procedure: procedure}}},
		{CallId: id, Body: &rtcv1.Frame_Message{Message: b}},
		{CallId: id, Body: &rtcv1.Frame_HalfClose{HalfClose: &rtcv1.HalfClose{}}},
	} {
		fb, err := proto.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.dc.Send(fb); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		fs := c.frames[id]
		c.mu.Unlock()
		var msg []byte
		for _, f := range fs {
			if cl := f.GetClose(); cl != nil {
				if cl.GetStatus().GetCode() == 0 && res != nil {
					if err := proto.Unmarshal(msg, res); err != nil {
						t.Fatal(err)
					}
				}
				return cl.GetStatus()
			}
			msg = append(msg, f.GetMessage()...)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not close in 15 s", procedure)
	return nil
}

// hello says Hello with the device's key over both DTLS fingerprints.
func (c *e2eClient) hello(t *testing.T, d *device) *hubv1.HelloResponse {
	t.Helper()
	fp := func(sdp string) []byte {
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
	fc, fh := fp(c.pc.LocalDescription().SDP), fp(c.pc.RemoteDescription().SDP)
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	sum := sha256.Sum256(crypto.HelloTranscript("client", c.sid, fc, fh, nonce))
	r, s, err := ecdsa.Sign(rand.Reader, d.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	res := &hubv1.HelloResponse{}
	if st := c.call(t, "/ipcam.hub.v1.SessionService/Hello", &hubv1.HelloRequest{
		Protocol:        &commonv1.ProtocolInfo{Component: "app-android", ApiLevel: 1, MinPeerApiLevel: 1},
		DevicePublicKey: d.spki, ClientNonce: nonce, Signature: sig}, res); st.GetCode() != 0 {
		t.Fatalf("Hello: %v", st)
	}
	if !ed25519.Verify(d.hik, crypto.HelloTranscript("hub", c.sid, fc, fh, nonce), res.GetSignature()) {
		t.Fatal("the hub's Hello is not signed by the pinned key")
	}
	return res
}

// TestE2E_PairAndWatch (F1-03): a new hub with one ONVIF camera is paired
// from its ticket over the LAN API, and a viewer sees the camera on four
// slots; from serve's start to the first frame takes at most 60 s (FLW-05,
// the lab part).
func TestE2E_PairAndWatch(t *testing.T) {
	sim := onviftest.New(onviftest.Config{User: e2eUser, Pass: e2ePass, Brand: "Dahua", RTSP: &onviftest.RTSP{}})
	t.Cleanup(sim.Close)
	xu, err := url.Parse(sim.XAddr())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(xu.Port())

	data := t.TempDir()
	start := time.Now()
	h := startServe(t, data)
	lan := newLanClient(h.ports.LAN)
	d := newDevice(t)
	if err := d.pair(t, lan, data); err != nil {
		t.Fatalf("PairDevice: %v", err)
	}

	cams := hubv1connect.NewCameraServiceClient(http.DefaultClient, "http://"+h.addr)
	added, err := cams.AddCamera(t.Context(), connect.NewRequest(&hubv1.AddCameraRequest{
		Target:   &hubv1.AddCameraRequest_Onvif{Onvif: &hubv1.OnvifTarget{Host: xu.Hostname(), Port: uint32(port)}}, //nolint:gosec // G115: a port
		Username: e2eUser, Password: e2ePass, Name: "Poarta"}))
	if err != nil {
		t.Fatalf("AddCamera: %v", err)
	}
	camID := added.Msg.GetCamera().GetId()

	c := d.connect(t, lan, 4)
	if g := c.hello(t, d).GetGrant(); len(g.GetPermissions()) == 0 {
		t.Fatalf("grant %v", g)
	}
	sub, main := hubv1.LiveQuality_LIVE_QUALITY_SUB, hubv1.LiveQuality_LIVE_QUALITY_MAIN
	views := []*hubv1.SlotView{{Slot: 0, CameraId: camID, Quality: sub}, {Slot: 1, CameraId: camID, Quality: sub},
		{Slot: 2, CameraId: camID, Quality: main}, {Slot: 3, CameraId: camID, Quality: main}}
	deadline := start.Add(60 * time.Second)
	for {
		// The camera's streams reach the live gateway a moment after
		// AddCamera.
		st := c.call(t, "/ipcam.hub.v1.LiveService/SetView", &hubv1.SetViewRequest{Slots: views}, nil)
		if st.GetCode() == 0 {
			break
		}
		if st.GetCode() != uint32(connect.CodeNotFound) || time.Now().After(deadline) {
			t.Fatalf("SetView: %v", st)
		}
		time.Sleep(200 * time.Millisecond)
	}
	for {
		c.mu.Lock()
		n := len(c.firstAt)
		var last time.Time
		for _, at := range c.firstAt {
			if at.After(last) {
				last = at
			}
		}
		c.mu.Unlock()
		if n == 4 {
			if d := last.Sub(start); d > 60*time.Second {
				t.Fatalf("the fourth slot's first frame came %v after the start; want at most 60 s", d)
			}
			t.Logf("first frame on all 4 slots %v after serve started", last.Sub(start).Round(time.Millisecond))
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("frames on %d of 4 slots after 60 s", n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestE2E_PairAgainRefused (X3): once the hub has an owner, a second
// device is refused with failed_precondition and the ticket is gone.
func TestE2E_PairAgainRefused(t *testing.T) {
	data := t.TempDir()
	h := startServe(t, data)
	lan := newLanClient(h.ports.LAN)
	tk, err := pairing.ReadTicketFile(filepath.Join(data, "pairing", "ticket.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := newDevice(t).pair(t, lan, data); err != nil {
		t.Fatalf("PairDevice: %v", err)
	}
	other := newDevice(t)
	pn := make([]byte, 16)
	_, _ = rand.Read(pn)
	_, err = lan.PairDevice(t.Context(), connect.NewRequest(&hubv1.PairDeviceRequest{TicketId: tk.GetTicketId(), DevicePublicKey: other.spki,
		Nonce: pn, DeviceName: "Pixel", Proof: pairing.Proof(tk.GetSecret(), tk.GetHubId(), "", other.spki, pn)}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("a second device: %v; want failed_precondition", err)
	}
	if _, err := pairing.ReadTicketFile(filepath.Join(data, "pairing", "ticket.txt")); err == nil {
		t.Fatal("ticket.txt survived the claim")
	}
}
