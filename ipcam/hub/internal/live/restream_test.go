package live

import (
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// restreamed starts a restream over g and a second gateway that reads
// the camera profile through it, as MediaMTX does.
func restreamed(t *testing.T, g Gateway, p Profile, pass string) (*Restream, Gateway) {
	t.Helper()
	rs, err := NewRestream(g, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rs.Close)
	u, err := url.Parse(rs.URL("cam-1", p))
	if err != nil {
		t.Fatal(err)
	}
	user := u.User.Username()
	if pass == "" {
		pass, _ = u.User.Password()
	}
	u.User = nil
	reader := newGateway(t, &recorder{})
	if err := reader.Apply(t.Context(), []StreamSpec{{CameraID: "cam-1", Profile: p, URL: u.String(), User: user, Pass: pass}}); err != nil {
		t.Fatal(err)
	}
	return rs, reader
}

// readKey subscribes to g's stream and returns its first key frame and
// the next access unit.
func readKey(t *testing.T, g Gateway, p Profile) (AccessUnit, AccessUnit) {
	t.Helper()
	var st Stream
	eventually(t, "the restreamed stream", func() bool {
		s, err := g.Stream("cam-1", p)
		st = s
		return err == nil
	})
	cached, live, cancel := st.Subscribe()
	defer cancel()
	var key AccessUnit
	if len(cached) > 0 {
		key = cached[0]
	} else {
		key = recv(t, live)
	}
	if !key.Key {
		t.Fatalf("the first restreamed access unit is no key frame")
	}
	return key, recv(t, live)
}

// TestRestream_ReadsLiveStream: a reader of the restream gets the camera's
// H.264 stream from a key frame with its parameter sets, and the camera
// still serves one RTSP session (HUB-01).
func TestRestream_ReadsLiveStream(t *testing.T) {
	s := camera(t, nil)
	g := newGateway(t, &recorder{})
	if err := g.Apply(t.Context(), []StreamSpec{spec(s, ProfileMain)}); err != nil {
		t.Fatal(err)
	}
	rs, reader := restreamed(t, g, ProfileMain, "")
	key, _ := readKey(t, reader, ProfileMain)
	if len(key.NALUs) < 3 || key.NALUs[0][0]&0x1f != 7 || key.NALUs[1][0]&0x1f != 8 {
		t.Fatalf("the key frame does not begin with SPS and PPS: %d NAL units", len(key.NALUs))
	}
	st, _ := reader.Stream("cam-1", ProfileMain)
	if c := st.Codec(); c.Name != CodecH264 {
		t.Errorf("restreamed codec %+v", c)
	}
	if n := s.RTSPConns(); n != 1 {
		t.Errorf("%d RTSP sessions at the camera; want 1", n)
	}
	if rs.Readers() != 1 {
		t.Errorf("%d restream readers; want 1", rs.Readers())
	}
}

// TestRestream_H265: an H.265 camera is restreamed with VPS, SPS and PPS.
func TestRestream_H265(t *testing.T) {
	s := camera(t, map[string]onviftest.Encoder{onviftest.MainProfile: {Codec: "H265", W: 1920, H: 1080, FPS: 25, GovLength: 50, BitrateKbps: 4096}})
	g := newGateway(t, &recorder{})
	if err := g.Apply(t.Context(), []StreamSpec{spec(s, ProfileMain)}); err != nil {
		t.Fatal(err)
	}
	_, reader := restreamed(t, g, ProfileMain, "")
	key, _ := readKey(t, reader, ProfileMain)
	st, _ := reader.Stream("cam-1", ProfileMain)
	if c := st.Codec(); c.Name != CodecH265 {
		t.Fatalf("restreamed codec %+v", c)
	}
	if _, err := formatOf(CodecH265, key); err != nil {
		t.Fatalf("the restreamed key frame: %v", err)
	}
}

// TestRestream_WrongPasswordRefused: a reader without the account gets
// nothing.
func TestRestream_WrongPasswordRefused(t *testing.T) {
	s := camera(t, nil)
	g := newGateway(t, &recorder{})
	if err := g.Apply(t.Context(), []StreamSpec{spec(s, ProfileMain)}); err != nil {
		t.Fatal(err)
	}
	rs, reader := restreamed(t, g, ProfileMain, "wrong")
	time.Sleep(time.Second)
	if st := reader.Status("cam-1", ProfileMain); st.State == StateLive {
		t.Fatal("a reader with a wrong password is live")
	}
	if rs.Readers() != 0 {
		t.Fatalf("%d readers with a wrong password", rs.Readers())
	}
}

// TestRestream_LoopbackOnly: the restream listens on 127.0.0.1 and its
// accounts differ between two starts.
func TestRestream_LoopbackOnly(t *testing.T) {
	g := newGateway(t, &recorder{})
	a, err := NewRestream(g, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := NewRestream(g, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	host, _, _ := net.SplitHostPort(a.Addr())
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Fatalf("the restream listens on %s", a.Addr())
	}
	ua, _ := url.Parse(a.URL("c", ProfileMain))
	ub, _ := url.Parse(b.URL("c", ProfileMain))
	if ua.User.String() == ub.User.String() {
		t.Fatal("two restreams share an account")
	}
}

// TestRestream_UpstreamDropResumes: when the camera drops, the restream
// ends its reader (MediaMTX closes the segment there), the reader
// connects again and gets frames from the next key frame, and the camera
// still has one session.
func TestRestream_UpstreamDropResumes(t *testing.T) {
	s := camera(t, nil)
	g := newGateway(t, &recorder{})
	if err := g.Apply(t.Context(), []StreamSpec{spec(s, ProfileMain)}); err != nil {
		t.Fatal(err)
	}
	_, reader := restreamed(t, g, ProfileMain, "")
	readKey(t, reader, ProfileMain)
	s.RTSPDrop()
	st, _ := reader.Stream("cam-1", ProfileMain)
	_, live, cancel := st.Subscribe()
	defer cancel()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case au := <-live:
			if au.Key {
				if n := s.RTSPConns(); n != 1 {
					t.Errorf("%d RTSP sessions at the camera after the drop; want 1", n)
				}
				return
			}
		case <-deadline:
			t.Fatal("no key frame through the restream after the camera dropped")
		}
	}
}

// TestRTPClock_Break: the RTP timestamps follow the PTS, and a PTS from a
// new connection's clock is a break.
func TestRTPClock_Break(t *testing.T) {
	var c rtpClockMap
	if ts, ok := c.timestamp(10 * time.Second); ts != 0 || !ok {
		t.Fatalf("first timestamp %d %v", ts, ok)
	}
	if ts, ok := c.timestamp(10*time.Second + 40*time.Millisecond); ts != 3600 || !ok {
		t.Fatalf("40 ms later %d %v; want 3600", ts, ok)
	}
	if ts, ok := c.timestamp(10 * time.Second); ts != 0 || !ok {
		t.Fatalf("a B frame %d %v; want 0", ts, ok)
	}
	if _, ok := c.timestamp(time.Second); ok {
		t.Fatal("a new clock was no break")
	}
}
