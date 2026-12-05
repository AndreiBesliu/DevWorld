package onviftest

import (
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtp"
)

// ptzSOAP sends a PTZ request with the test account.
func ptzSOAP(t *testing.T, s *Sim, body string) (int, string) {
	t.Helper()
	return send(t, s.srv.URL+ptzPath, wsse(testPass, s.now()), body)
}

// TestSim_FakeZoomNeverMoves (Review Focus 2): a FakeZoom head announces a
// zoom, takes a zoom move, and its status never shows the zoom change; a
// real zoom does.
func TestSim_FakeZoomNeverMoves(t *testing.T) {
	for _, fake := range []bool{true, false} {
		s := newTestSim(t, Config{PTZ: &PTZ{Pan: true, Zoom: !fake, FakeZoom: fake}})
		if _, body := ptzSOAP(t, s, `<tptz:GetNodes/>`); !strings.Contains(body, "ContinuousZoomVelocitySpace") {
			t.Fatalf("fake=%v: GetNodes announces no zoom: %s", fake, body)
		}
		if code, body := ptzSOAP(t, s, `<tptz:ContinuousMove><tptz:ProfileToken>`+MainProfile+
			`</tptz:ProfileToken><tptz:Velocity><tt:Zoom x="1"/></tptz:Velocity></tptz:ContinuousMove>`); code != 200 {
			t.Fatalf("fake=%v: ContinuousMove = %d %s", fake, code, body)
		}
		time.Sleep(100 * time.Millisecond)
		_, _, zoom := s.PTZPosition()
		if fake && zoom != 0 {
			t.Errorf("a FakeZoom head zoomed to %v", zoom)
		}
		if !fake && zoom <= 0 {
			t.Errorf("a real zoom stayed at %v", zoom)
		}
		if calls := s.PTZCalls(); len(calls) != 1 || calls[0].Zoom != 1 || calls[0].At.IsZero() {
			t.Errorf("fake=%v: calls = %+v", fake, calls)
		}
	}
	fixed := newTestSim(t, Config{})
	if code, body := ptzSOAP(t, fixed, `<tptz:GetNodes/>`); code == 200 || !strings.Contains(body, "ActionNotSupported") {
		t.Errorf("a fixed camera's GetNodes = %d %s; want ActionNotSupported", code, body)
	}
}

// setEncoderBody is a SetVideoEncoderConfiguration of the substream.
func setEncoderBody(w, h, fps, gov, kbps int) string {
	e := Encoder{Codec: "H264", W: w, H: h, FPS: fps, GovLength: gov, BitrateKbps: kbps, Profile: "Main"}
	return `<trt:SetVideoEncoderConfiguration>` +
		encoderXML("trt:Configuration", SubProfile, e) +
		`<trt:ForcePersistence>true</trt:ForcePersistence></trt:SetVideoEncoderConfiguration>`
}

// TestSim_EncoderOptionsEnforced (FLW-08): a set within the options is
// applied, one outside them or on a ProfileLocked camera is refused and
// changes nothing.
func TestSim_EncoderOptionsEnforced(t *testing.T) {
	s := newTestSim(t, Config{})
	media := s.srv.URL + mediaPath
	hdr := func() string { return wsse(testPass, s.now()) }
	if _, body := send(t, media, hdr(), `<trt:GetVideoEncoderConfigurationOptions><trt:ConfigurationToken>enc-`+SubProfile+
		`</trt:ConfigurationToken></trt:GetVideoEncoderConfigurationOptions>`); !strings.Contains(body, "GovLengthRange") {
		t.Fatalf("options: %s", body)
	}
	if code, body := send(t, media, hdr(), setEncoderBody(640, 360, 15, 15, 768)); code != 200 {
		t.Fatalf("a set within the options = %d %s", code, body)
	}
	if got := s.Encoder(SubProfile); got.FPS != 15 || got.GovLength != 15 || got.BitrateKbps != 768 {
		t.Errorf("after the set: %+v", got)
	}
	for _, bad := range []string{
		setEncoderBody(641, 360, 15, 15, 768), setEncoderBody(640, 360, 60, 15, 768),
		setEncoderBody(640, 360, 15, 0, 768), setEncoderBody(640, 360, 15, 15, 100000),
	} {
		if code, _ := send(t, media, hdr(), bad); code == 200 {
			t.Errorf("a set outside the options was applied: %s", bad)
		}
	}
	if got := s.Encoder(SubProfile); got.FPS != 15 || got.W != 640 {
		t.Errorf("a refused set changed the encoder: %+v", got)
	}
	locked := newTestSim(t, Config{ProfileLocked: true})
	if code, body := send(t, locked.srv.URL+mediaPath, wsse(testPass, locked.now()), setEncoderBody(640, 360, 15, 15, 768)); code == 200 ||
		!strings.Contains(body, "ActionNotSupported") {
		t.Errorf("a locked camera's set = %d %s", code, body)
	}
	if locked.EncoderSets() != 1 || locked.Encoder(SubProfile).FPS != defaultEncoders[SubProfile].FPS {
		t.Errorf("a locked camera counted %d sets, substream %+v", locked.EncoderSets(), locked.Encoder(SubProfile))
	}
}

// TestSim_DiscoveryAnswersProbe: a unicast Probe for a
// NetworkVideoTransmitter gets a ProbeMatch with the camera's XAddr and
// scopes, related to the probe; a Probe for another type and garbage get
// nothing.
func TestSim_DiscoveryAnswersProbe(t *testing.T) {
	s := newTestSim(t, Config{Discovery: true, Brand: "Acme Cam", Model: "X1"})
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	to, err := net.ResolveUDPAddr("udp4", s.DiscoveryAddr())
	if err != nil {
		t.Fatal(err)
	}
	probe := func(id, types string) string {
		msg := `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" ` +
			`xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" xmlns:dn="http://www.onvif.org/ver10/network/wsdl"><s:Header>` +
			`<a:MessageID>` + id + `</a:MessageID><a:To>urn:schemas-xmlsoap-org:ws:2005:04:discovery</a:To><a:Action>` + actionProbe +
			`</a:Action></s:Header><s:Body><d:Probe><d:Types>` + types + `</d:Types></d:Probe></s:Body></s:Envelope>`
		if _, err := conn.WriteToUDP([]byte(msg), to); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64<<10)
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return ""
		}
		return string(buf[:n])
	}
	_, _ = conn.WriteToUDP([]byte("not xml"), to)
	if got := probe("urn:uuid:other", "dn:Printer"); got != "" {
		t.Errorf("a Probe for a printer got %q", got)
	}
	got := probe("urn:uuid:probe-1", "dn:NetworkVideoTransmitter")
	for _, want := range []string{"<a:RelatesTo>urn:uuid:probe-1</a:RelatesTo>", "<d:XAddrs>" + s.XAddr() + "</d:XAddrs>",
		"onvif://www.onvif.org/name/Acme%20Cam", "onvif://www.onvif.org/hardware/X1", "dn:NetworkVideoTransmitter"} {
		if !strings.Contains(got, want) {
			t.Errorf("ProbeMatch %q lacks %q", got, want)
		}
	}
	if s.Probes() != 1 {
		t.Errorf("Probes() = %d; want 1", s.Probes())
	}
}

// au is an access unit read from the camera: its NAL units and RTP time.
type au struct {
	nalus [][]byte
	ts    uint32
}

// readStream reads n access units of the camera's stream at rawURL, with
// the camera's account.
func readStream(t *testing.T, rawURL, user, pass string, n int) ([]au, error) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(user, pass)
	bu, err := base.ParseURL(u.String())
	if err != nil {
		t.Fatal(err)
	}
	c := gortsplib.Client{Scheme: bu.Scheme, Host: bu.Host}
	if err := c.Start(); err != nil {
		return nil, err
	}
	defer c.Close()
	desc, _, err := c.Describe(bu)
	if err != nil {
		return nil, err
	}
	if err := c.SetupAll(desc.BaseURL, desc.Medias); err != nil {
		return nil, err
	}
	var forma *format.H264
	medi := desc.FindFormat(&forma)
	if medi == nil {
		t.Fatal("no H.264 track")
	}
	dec, err := forma.CreateDecoder()
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan au, n+64)
	c.OnPacketRTP(medi, forma, func(p *rtp.Packet) {
		nalus, err := dec.Decode(p)
		if err == nil {
			select {
			case got <- au{nalus: nalus, ts: p.Timestamp}:
			default:
			}
		}
	})
	if _, err := c.Play(nil); err != nil {
		return nil, err
	}
	var out []au
	deadline := time.After(10 * time.Second)
	for len(out) < n {
		select {
		case a := <-got:
			out = append(out, a)
		case <-deadline:
			t.Fatalf("read %d of %d access units", len(out), n)
		}
	}
	return out, nil
}

// sliceType is a slice NAL unit's slice_type mod 5: 0 P, 1 B, 2 I.
func sliceType(t *testing.T, nalu []byte) int {
	t.Helper()
	rbsp := h264.EmulationPreventionRemove(nalu[1:])
	pos := 0
	ue := func() int {
		zeros := 0
		for (rbsp[pos/8]>>(7-uint(pos%8)))&1 == 0 {
			zeros++
			pos++
		}
		pos++
		v := 0
		for range zeros {
			v = v<<1 | int((rbsp[pos/8]>>(7-uint(pos%8)))&1)
			pos++
		}
		return (1 << zeros) - 1 + v
	}
	ue() // first_mb_in_slice
	return ue() % 5
}

// TestSim_RTSPGopAndBFrames (Review Focus 5): the profile's stream has the
// encoder's resolution and frame rate in its SPS, an IDR every GovLength
// frames, and B frames only when asked.
func TestSim_RTSPGopAndBFrames(t *testing.T) {
	for _, bFrames := range []bool{false, true} {
		s := newTestSim(t, Config{RTSP: &RTSP{BFrames: bFrames},
			Encoders: map[string]Encoder{SubProfile: {FPS: 30, GovLength: 9}}})
		aus, err := readStream(t, s.RTSPURL(SubProfile), testUser, testPass, 20)
		if err != nil {
			t.Fatalf("bFrames=%v: %v", bFrames, err)
		}
		var idrs []int
		sawB := false
		for i, a := range aus {
			for _, n := range a.nalus {
				switch h264.NALUType(n[0] & 0x1f) {
				case h264.NALUTypeSPS:
					var sps h264.SPS
					if err := sps.Unmarshal(n); err != nil {
						t.Fatalf("SPS: %v", err)
					}
					if sps.Width() != 640 || sps.Height() != 360 || sps.FPS() != 30 {
						t.Errorf("SPS says %dx%d at %v fps; want 640x360 at 30", sps.Width(), sps.Height(), sps.FPS())
					}
				case h264.NALUTypeIDR:
					idrs = append(idrs, i)
				case h264.NALUTypeNonIDR:
					sawB = sawB || sliceType(t, n) == 1
				}
			}
		}
		if len(idrs) < 2 || idrs[1]-idrs[0] != 9 {
			t.Errorf("bFrames=%v: IDRs at %v; want 9 frames apart", bFrames, idrs)
		}
		if sawB != bFrames {
			t.Errorf("bFrames=%v: saw B frames %v", bFrames, sawB)
		}
		if !bFrames {
			if d := aus[2].ts - aus[1].ts; d != 3000 {
				t.Errorf("RTP time step %d; want 3000 (30 fps)", d)
			}
		}
	}
}

// TestSim_SessionLimit (CAMERA_SESSION_LIMIT): past MaxSessions a SETUP
// gets 453 Not Enough Bandwidth, a wrong password 401, and the stream URI
// that GetStreamUri gives is the RTSP server's, without credentials.
func TestSim_SessionLimit(t *testing.T) {
	s := newTestSim(t, Config{RTSP: &RTSP{MaxSessions: 1}})
	if _, body := send(t, s.srv.URL+mediaPath, wsse(testPass, s.now()), `<trt:GetStreamUri><trt:ProfileToken>`+MainProfile+
		`</trt:ProfileToken></trt:GetStreamUri>`); !strings.Contains(body, s.RTSPURL(MainProfile)) || strings.Contains(body, testPass) {
		t.Errorf("GetStreamUri = %s; want %s", body, s.RTSPURL(MainProfile))
	}
	if _, err := readStream(t, s.RTSPURL(MainProfile), testUser, "wrong", 1); err == nil {
		t.Error("a wrong password read the stream")
	} else if !strings.Contains(err.Error(), "401") {
		t.Errorf("wrong password: %v; want 401", err)
	}

	first := make(chan struct{})
	release := make(chan struct{})
	go func() {
		u, _ := url.Parse(s.RTSPURL(MainProfile))
		u.User = url.UserPassword(testUser, testPass)
		bu, _ := base.ParseURL(u.String())
		c := gortsplib.Client{Scheme: bu.Scheme, Host: bu.Host}
		if c.Start() != nil {
			close(first)
			return
		}
		defer c.Close()
		desc, _, err := c.Describe(bu)
		if err == nil {
			err = c.SetupAll(desc.BaseURL, desc.Medias)
		}
		close(first)
		if err == nil {
			<-release
		}
	}()
	<-first
	_, err := readStream(t, s.RTSPURL(MainProfile), testUser, testPass, 1)
	close(release)
	var bad liberrors.ErrClientBadStatusCode
	if !errors.As(err, &bad) || bad.Code != base.StatusNotEnoughBandwidth {
		t.Errorf("a second session: %v; want 453", err)
	}
	if s.RTSPRefused() != 1 {
		t.Errorf("RTSPRefused() = %d; want 1", s.RTSPRefused())
	}
}
