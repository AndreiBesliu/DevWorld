package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtcp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
)

// fakeStream is a live.Stream that the test feeds: it caches the GOP since
// the last key frame and fans every access unit out, as live's gop does.
type fakeStream struct {
	mu    sync.Mutex
	codec live.Codec
	fps   int
	gop   []live.AccessUnit
	subs  map[chan live.AccessUnit]struct{}
}

func newFakeStream(c live.Codec, fps int) *fakeStream {
	return &fakeStream{codec: c, fps: fps, subs: map[chan live.AccessUnit]struct{}{}}
}

func (f *fakeStream) Codec() live.Codec { f.mu.Lock(); defer f.mu.Unlock(); return f.codec }
func (f *fakeStream) FPS() int          { return f.fps }

func (f *fakeStream) Subscribe() ([]live.AccessUnit, <-chan live.AccessUnit, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan live.AccessUnit, 256)
	f.subs[ch] = struct{}{}
	return slices.Clone(f.gop), ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.subs[ch]; ok {
			delete(f.subs, ch)
			close(ch)
		}
	}
}

func (f *fakeStream) push(au live.AccessUnit) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if au.Key {
		f.gop = f.gop[:0]
	}
	f.gop = append(f.gop, au)
	for ch := range f.subs {
		select {
		case ch <- au:
		default:
		}
	}
}

// camera is a fake camera that sends synthetic H.264 or H.265 frames
// tagged with its index and the frame number until stopped.
type camera struct {
	idx    byte
	stream *fakeStream
	plid   string // H.264 profile-level-id, or "" for H.265
	gopLen int
	mu     sync.Mutex
	frame  int
	sentAt map[int]time.Time
}

func newCamera(idx byte, plid string, fps, gopLen int) *camera {
	c := live.Codec{Name: live.CodecH264, Profile: plid}
	if plid == "" {
		c = live.Codec{Name: live.CodecH265, Profile: "017b"}
	}
	return &camera{idx: idx, stream: newFakeStream(c, fps), plid: plid, gopLen: gopLen, sentAt: map[int]time.Time{}}
}

func frameTag(cam byte, frame int) []byte {
	return []byte{0x80 | cam, 0x80 | byte(frame>>7&0x7f), 0x80 | byte(frame&0x7f), 0xff}
}

// next sends the camera's next frame.
func (c *camera) next() {
	c.mu.Lock()
	i := c.frame
	c.frame++
	c.sentAt[i] = time.Now()
	c.mu.Unlock()
	key := i%c.gopLen == 0
	var nalus [][]byte
	if c.plid != "" {
		plid, _ := hex.DecodeString(c.plid)
		sps := append(append([]byte{0x67}, plid...), 0xac, 0xd9)
		pps := []byte{0x68, 0xee, 0x3c, 0x80}
		if key {
			nalus = [][]byte{sps, pps, append([]byte{0x65, 0x88}, frameTag(c.idx, i)...)}
		} else {
			nalus = [][]byte{append([]byte{0x41, 0x9a}, frameTag(c.idx, i)...)}
		}
	} else {
		vps := []byte{0x40, 0x01, 0x0c, 0x01, 0xff, 0xff, 0x01, 0x60}
		sps := []byte{0x42, 0x01, 0x01, 0x01, 0x60, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x7b, 0xa0}
		pps := []byte{0x44, 0x01, 0xc1, 0x72, 0xb4}
		if key {
			nalus = [][]byte{vps, sps, pps, append([]byte{0x26, 0x01, 0xaf}, frameTag(c.idx, i)...)}
		} else {
			nalus = [][]byte{append([]byte{0x02, 0x01, 0xaf}, frameTag(c.idx, i)...)}
		}
	}
	c.stream.push(live.AccessUnit{NALUs: nalus, Key: key, Seq: uint64(i)}) //nolint:gosec // G115: a test's frame count
}

func (c *camera) sent(frame int) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sentAt[frame]
}

// run sends frames at the stream's rate until the test ends.
func (c *camera) run(t *testing.T) {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	t.Cleanup(func() { close(stop); <-done })
	c.next() // a key frame at once
	go func() {
		defer close(done)
		tk := time.NewTicker(time.Second / time.Duration(c.stream.fps))
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				c.next()
			}
		}
	}()
}

// gateway is a fake live.Gateway over cameras by id and profile.
type gateway struct {
	mu      sync.Mutex
	streams map[string]live.Stream
}

func (g *gateway) add(cam string, p live.Profile, s live.Stream) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.streams == nil {
		g.streams = map[string]live.Stream{}
	}
	g.streams[cam+"/"+string(p)] = s
}

func (g *gateway) Apply(context.Context, []live.StreamSpec) error { return nil }
func (g *gateway) Status(string, live.Profile) live.StreamStatus  { return live.StreamStatus{} }
func (g *gateway) Close()                                          {}

func (g *gateway) Stream(cam string, p live.Profile) (live.Stream, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s, ok := g.streams[cam+"/"+string(p)]
	if !ok {
		return nil, live.ErrUnknownStream
	}
	return s, nil
}

func camID(i int) string { return fmt.Sprintf("0193a4b2-7c11-7d2e-9f00-%012d", i) }

func identity(t *testing.T) *crypto.Identity {
	t.Helper()
	dir := t.TempDir()
	s, err := crypto.NewSealer(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := crypto.LoadOrCreateIdentity(t.Context(), s, filepath.Join(dir, "keys"), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func newManager(t *testing.T, g live.Gateway, tier health.Tier) *Manager {
	t.Helper()
	if tier == "" {
		tier = health.TierH2
	}
	m, err := New(Options{Live: g, Identity: identity(t), Tier: tier, ConnectTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	return m
}

// rxAU is an access unit the test client received.
type rxAU struct {
	mime   string
	pt     uint8
	ts     uint32
	key    bool
	camera int
	frame  int
	at     time.Time
}

func (a rxAU) String() string {
	return fmt.Sprintf("cam %d frame %d key %v pt %d ts %d", a.camera, a.frame, a.key, a.pt, a.ts)
}

func parseAU(mime string, annexB []byte) (rxAU, bool) {
	au := rxAU{mime: mime}
	for _, n := range bytes.Split(annexB, []byte{0, 0, 0, 1}) {
		if len(n) == 0 {
			continue
		}
		var tag []byte
		if strings.EqualFold(mime, webrtc.MimeTypeH265) {
			typ := n[0] >> 1 & 0x3f
			if typ > 31 || len(n) < 6 {
				continue
			}
			au.key, tag = typ >= 19 && typ <= 21, n[3:]
		} else {
			typ := n[0] & 0x1f
			if (typ != 1 && typ != 5) || len(n) < 5 {
				continue
			}
			au.key, tag = typ == 5, n[2:]
		}
		au.camera = int(tag[0] & 0x7f)
		au.frame = int(tag[1]&0x7f)<<7 | int(tag[2]&0x7f)
		return au, true
	}
	return au, false
}

// codecOffer is what the test client offers.
type codecOffer struct {
	h264 []string
	h265 bool
}

var chromeLike = codecOffer{h264: []string{"42001f", "42e01f", "4d001f", "f4001f", "64001f", "640c1f"}, h265: true}

// client is an in-process Pion peer playing the app: recvonly video
// transceivers and the "rpc" data channel.
type client struct {
	pc    *webrtc.PeerConnection
	dc    *webrtc.DataChannel
	offer string
	open  chan struct{}
	aus   []chan rxAU
}

func newClient(t *testing.T, slots int, offer codecOffer) *client {
	t.Helper()
	me := &webrtc.MediaEngine{}
	pt := webrtc.PayloadType(96)
	register := func(mime, fmtp string) {
		fb := []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}
		if err := me.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: mime, ClockRate: 90000, SDPFmtpLine: fmtp, RTCPFeedback: fb},
			PayloadType:        pt,
		}, webrtc.RTPCodecTypeVideo); err != nil {
			t.Fatal(err)
		}
		pt++
	}
	register(webrtc.MimeTypeVP8, "")
	for _, plid := range offer.h264 {
		register(webrtc.MimeTypeH264, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id="+plid)
	}
	if offer.h265 {
		register(webrtc.MimeTypeH265, "level-id=93;profile-id=1;tier-flag=0;tx-mode=SRST")
	}
	var se webrtc.SettingEngine
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	c := &client{pc: pc, open: make(chan struct{})}
	for range slots {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
		c.aus = append(c.aus, make(chan rxAU, 4096))
	}
	pc.OnTrack(c.onTrack)
	if c.dc, err = pc.CreateDataChannel("rpc", nil); err != nil {
		t.Fatal(err)
	}
	c.dc.OnOpen(func() { close(c.open) })
	o, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(o); err != nil {
		t.Fatal(err)
	}
	<-gathered
	c.offer = pc.LocalDescription().SDP
	return c
}

func (c *client) onTrack(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
	slot := -1
	for i, tr := range c.pc.GetTransceivers() {
		if tr.Receiver() == receiver {
			slot = i
		}
	}
	if slot < 0 || slot >= len(c.aus) {
		return
	}
	mimes := map[uint8]string{}
	for _, codec := range receiver.GetParameters().Codecs {
		mimes[uint8(codec.PayloadType)] = codec.MimeType
	}
	go func() {
		var (
			h264   codecs.H264Packet
			h265   codecs.H265Depacketizer
			annexB []byte
		)
		for {
			pkt, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			mime := mimes[pkt.PayloadType]
			var out []byte
			if strings.EqualFold(mime, webrtc.MimeTypeH265) {
				out, err = h265.Unmarshal(pkt.Payload)
			} else {
				out, err = h264.Unmarshal(pkt.Payload)
			}
			if err != nil {
				continue
			}
			annexB = append(annexB, out...)
			if !pkt.Marker {
				continue
			}
			if au, ok := parseAU(mime, annexB); ok {
				au.pt, au.ts, au.at = pkt.PayloadType, pkt.Timestamp, time.Now()
				c.aus[slot] <- au
			}
			annexB = nil
		}
	}()
}

// connect answers the client's offer and waits for the rpc channel.
func connect(t *testing.T, m *Manager, c *client) *Session {
	t.Helper()
	id, answer, _, err := m.Accept(t.Context(), c.offer)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.open:
	case <-time.After(10 * time.Second):
		t.Fatal("the rpc channel did not open")
	}
	s, err := m.Session(id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// au is the next access unit slot received.
func (c *client) au(t *testing.T, slot int) rxAU {
	t.Helper()
	select {
	case au := <-c.aus[slot]:
		return au
	case <-time.After(10 * time.Second):
		t.Fatalf("slot %d received nothing for 10 s", slot)
	}
	return rxAU{}
}

// auOf waits for slot's first access unit of camera cam.
func (c *client) auOf(t *testing.T, slot, cam int) rxAU {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case au := <-c.aus[slot]:
			if au.camera == cam {
				return au
			}
		case <-deadline:
			t.Fatalf("slot %d got no frame of camera %d in 10 s", slot, cam)
		}
	}
}

// wireProfile is the profile-level-id of the payload type that carried au.
func (c *client) wireProfile(slot int, au rxAU) string {
	for _, codec := range c.pc.GetTransceivers()[slot].Receiver().GetParameters().Codecs {
		if uint8(codec.PayloadType) == au.pt {
			return fmtpValue(codec.SDPFmtpLine, "profile-level-id")
		}
	}
	return ""
}

// pli asks the hub for a key frame on slot.
func (c *client) pli(t *testing.T, slot int) {
	t.Helper()
	tr := c.pc.GetTransceivers()[slot]
	ssrc := tr.Receiver().Track().SSRC()
	if err := c.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(ssrc)}}); err != nil {
		t.Fatal(err)
	}
}

const (
	webrtcVideo = webrtc.RTPCodecTypeVideo
)

var recvonly = webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}

func answerDesc(sdp string) webrtc.SessionDescription {
	return webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}
}
