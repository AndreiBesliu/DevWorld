package live

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

const (
	testUser = "admin"
	testPass = "SENT" + "INEL-pass"
)

// camera is a simulated camera with RTSP and an account.
func camera(t *testing.T, enc map[string]onviftest.Encoder) *onviftest.Sim {
	t.Helper()
	s := onviftest.New(onviftest.Config{User: testUser, Pass: testPass, RTSP: &onviftest.RTSP{}, Encoders: enc})
	t.Cleanup(s.Close)
	return s
}

func spec(s *onviftest.Sim, p Profile) StreamSpec {
	path := onviftest.MainProfile
	if p == ProfileSub {
		path = onviftest.SubProfile
	}
	return StreamSpec{CameraID: "cam-1", Profile: p, URL: s.RTSPURL(path), User: testUser, Pass: testPass}
}

// recorder keeps what the gateway logs and its health changes.
type recorder struct {
	mu     sync.Mutex
	log    bytes.Buffer
	states []StreamStatus
	waits  []time.Duration
	tries  []int
}

func (r *recorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.log.Write(b)
}

func (r *recorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.log.String()
}

func newGateway(t *testing.T, r *recorder) Gateway {
	t.Helper()
	g := New(Options{
		Log: slog.New(slog.NewTextHandler(r, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Health: func(_ string, _ Profile, st StreamStatus) {
			r.mu.Lock()
			r.states = append(r.states, st)
			r.mu.Unlock()
		},
		Backoff: func(n int) time.Duration {
			r.mu.Lock()
			r.tries = append(r.tries, n)
			r.mu.Unlock()
			return Backoff(n)
		},
		Sleep: func(ctx context.Context, d time.Duration) {
			r.mu.Lock()
			r.waits = append(r.waits, d)
			r.mu.Unlock()
			// A short real wait keeps the loop from spinning.
			t := time.NewTimer(20 * time.Millisecond)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
		},
	})
	t.Cleanup(g.Close)
	return g
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 10 s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// firstKey reads a subscription until its first access unit and checks
// that it is a key frame that carries the parameter sets.
func firstKey(t *testing.T, cached []AccessUnit, live <-chan AccessUnit) AccessUnit {
	t.Helper()
	au := AccessUnit{}
	if len(cached) > 0 {
		au = cached[0]
	} else {
		au = recv(t, live)
	}
	if !au.Key {
		t.Fatalf("the first access unit (seq %d) is no key frame", au.Seq)
	}
	if len(au.NALUs) < 3 || au.NALUs[0][0]&0x1f != 7 || au.NALUs[1][0]&0x1f != 8 {
		t.Fatalf("the key frame does not begin with SPS and PPS: %d NAL units", len(au.NALUs))
	}
	return au
}

// TestGateway_OneUpstreamPerProfile: six subscribers of one profile share
// one RTSP session, and each starts at a key frame (HUB-01).
func TestGateway_OneUpstreamPerProfile(t *testing.T) {
	s := camera(t, nil)
	r := &recorder{}
	g := newGateway(t, r)
	if err := g.Apply(t.Context(), []StreamSpec{spec(s, ProfileMain)}); err != nil {
		t.Fatal(err)
	}
	st, err := g.Stream("cam-1", ProfileMain)
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		cached, live, cancel := st.Subscribe()
		defer cancel()
		au := firstKey(t, cached, live)
		next := recv(t, live)
		if len(cached) == 0 && next.Seq != au.Seq+1 {
			t.Fatalf("after %d came %d", au.Seq, next.Seq)
		}
	}
	if n := s.RTSPConns(); n != 1 {
		t.Fatalf("%d RTSP sessions for 6 subscribers; want 1", n)
	}
	if c := st.Codec(); c.Name != CodecH264 || c.Profile == "" {
		t.Errorf("codec %+v", c)
	}
	eventually(t, "the frame rate", func() bool { return st.FPS() == 25 })
	eventually(t, "the status rates", func() bool {
		x := g.Status("cam-1", ProfileMain)
		return x.State == StateLive && x.FPS > 20 && x.BitrateKbps > 0 && !x.LastKeyframe.IsZero()
	})
}

// TestGateway_NewSubscriberStartsAtKeyframe: a subscriber that joins in
// the middle of a GOP gets the GOP from its key frame, in order.
func TestGateway_NewSubscriberStartsAtKeyframe(t *testing.T) {
	s := camera(t, map[string]onviftest.Encoder{onviftest.SubProfile: {Codec: "H264", W: 640, H: 360, FPS: 30, GovLength: 30, BitrateKbps: 512, Profile: "Main"}})
	g := newGateway(t, &recorder{})
	if err := g.Apply(t.Context(), []StreamSpec{spec(s, ProfileSub)}); err != nil {
		t.Fatal(err)
	}
	st, err := g.Stream("cam-1", ProfileSub)
	if err != nil {
		t.Fatal(err)
	}
	// Wait until the cache holds more than its key frame.
	eventually(t, "a GOP in progress", func() bool {
		cached, _, cancel := st.Subscribe()
		cancel()
		return len(cached) > 3
	})
	cached, live, cancel := st.Subscribe()
	defer cancel()
	firstKey(t, cached, live)
	for i := 1; i < len(cached); i++ {
		if cached[i].Key || cached[i].Seq != cached[i-1].Seq+1 {
			t.Fatalf("cached[%d] seq %d key %v after %d", i, cached[i].Seq, cached[i].Key, cached[i-1].Seq)
		}
	}
	if au := recv(t, live); au.Seq != cached[len(cached)-1].Seq+1 {
		t.Fatalf("first live seq %d after cached %d", au.Seq, cached[len(cached)-1].Seq)
	}
}

// TestBackoff_Policy: 1, 2, 4 s doubling to 60 s, each ±20 % (§13.2).
func TestBackoff_Policy(t *testing.T) {
	for _, c := range []struct {
		n    int
		want time.Duration
	}{{1, time.Second}, {2, 2 * time.Second}, {3, 4 * time.Second}, {6, 32 * time.Second}, {7, 60 * time.Second}, {50, 60 * time.Second}} {
		for range 50 {
			d := Backoff(c.n)
			if lo, hi := c.want*8/10, c.want*12/10; d < lo || d > hi {
				t.Fatalf("Backoff(%d) = %v; want %v ±20 %%", c.n, d, c.want)
			}
		}
	}
}

// TestGateway_ReconnectBackoff: each lost connection waits the next step of
// the policy, and the subscribers resume at the next connection's first key
// frame without resubscribing.
func TestGateway_ReconnectBackoff(t *testing.T) {
	s := camera(t, nil)
	r := &recorder{}
	g := newGateway(t, r)
	if err := g.Apply(t.Context(), []StreamSpec{spec(s, ProfileMain)}); err != nil {
		t.Fatal(err)
	}
	st, err := g.Stream("cam-1", ProfileMain)
	if err != nil {
		t.Fatal(err)
	}
	cached, live, cancel := st.Subscribe()
	defer cancel()
	firstKey(t, cached, live)
	for drop := 1; drop <= 3; drop++ {
		s.RTSPDrop()
		eventually(t, "the retry", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return len(r.tries) >= drop
		})
		// Everything queued before the drop, then the new connection's key frame.
		for {
			au := recv(t, live)
			if au.Key && len(au.NALUs) >= 3 {
				r.mu.Lock()
				n := len(r.tries)
				r.mu.Unlock()
				if n >= drop {
					break
				}
			}
		}
		eventually(t, "live again", func() bool { return g.Status("cam-1", ProfileMain).State == StateLive })
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.tries) != 3 || r.tries[0] != 1 || r.tries[1] != 2 || r.tries[2] != 3 {
		t.Fatalf("attempts %v; want 1, 2, 3", r.tries)
	}
	for i, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		if d := r.waits[i]; d < want*8/10 || d > want*12/10 {
			t.Errorf("wait %d is %v; want %v ±20 %%", i, d, want)
		}
	}
	var seen []State
	for _, x := range r.states {
		seen = append(seen, x.State)
	}
	if !containsRun(seen, StateLive, StateDown, StateConnecting, StateLive) {
		t.Errorf("health changes %v; want live, down, connecting, live", seen)
	}
}

func containsRun(xs []State, run ...State) bool {
	for i := 0; i+len(run) <= len(xs); i++ {
		ok := true
		for j := range run {
			ok = ok && xs[i+j] == run[j]
		}
		if ok {
			return true
		}
	}
	return false
}

// TestGateway_ApplyKeepsUnchanged: an unchanged spec keeps its stream and
// connection; a removed one is stopped and its subscribers' channels close.
func TestGateway_ApplyKeepsUnchanged(t *testing.T) {
	s := camera(t, nil)
	g := newGateway(t, &recorder{})
	main := spec(s, ProfileMain)
	if err := g.Apply(t.Context(), []StreamSpec{main}); err != nil {
		t.Fatal(err)
	}
	before, err := g.Stream("cam-1", ProfileMain)
	if err != nil {
		t.Fatal(err)
	}
	cached, live, cancel := before.Subscribe()
	defer cancel()
	firstKey(t, cached, live)
	if err := g.Apply(t.Context(), []StreamSpec{main, spec(s, ProfileSub)}); err != nil {
		t.Fatal(err)
	}
	after, err := g.Stream("cam-1", ProfileMain)
	if err != nil || after != before {
		t.Fatalf("an unchanged spec got a new stream (%v)", err)
	}
	eventually(t, "two sessions", func() bool { return s.RTSPConns() == 2 })
	if err := g.Apply(t.Context(), []StreamSpec{spec(s, ProfileSub)}); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, live)
	if _, err := g.Stream("cam-1", ProfileMain); err != ErrUnknownStream { //nolint:errorlint // the sentinel itself
		t.Fatalf("a removed stream: %v; want ErrUnknownStream", err)
	}
	eventually(t, "one session", func() bool { return s.RTSPConns() == 1 })
	if x := g.Status("cam-1", ProfileMain); x != (StreamStatus{}) {
		t.Errorf("status of a removed stream %+v", x)
	}
}

// TestGateway_H265: an H.265 profile is played with VPS, SPS and PPS before
// its key frames.
func TestGateway_H265(t *testing.T) {
	s := camera(t, map[string]onviftest.Encoder{onviftest.MainProfile: {Codec: "H265", W: 1920, H: 1080, FPS: 25, GovLength: 50, BitrateKbps: 4096}})
	g := newGateway(t, &recorder{})
	if err := g.Apply(t.Context(), []StreamSpec{spec(s, ProfileMain)}); err != nil {
		t.Fatal(err)
	}
	st, err := g.Stream("cam-1", ProfileMain)
	if err != nil {
		t.Fatal(err)
	}
	cached, live, cancel := st.Subscribe()
	defer cancel()
	au := AccessUnit{}
	if len(cached) > 0 {
		au = cached[0]
	} else {
		au = recv(t, live)
	}
	types := []byte{}
	for _, n := range au.NALUs[:3] {
		types = append(types, (n[0]>>1)&0x3f)
	}
	if !au.Key || !bytes.Equal(types, []byte{32, 33, 34}) {
		t.Fatalf("first access unit key %v, NAL types %v; want a key frame with VPS, SPS, PPS", au.Key, types)
	}
	if c := st.Codec(); c.Name != CodecH265 {
		t.Errorf("codec %+v", c)
	}
}

// TestGateway_StatusHasNoCredentials: a refused login is a down stream
// whose error and logs hold neither the account nor the camera's address.
func TestGateway_StatusHasNoCredentials(t *testing.T) {
	s := camera(t, nil)
	r := &recorder{}
	g := newGateway(t, r)
	bad := spec(s, ProfileMain)
	bad.Pass = "WRONG" + "SENTINEL-pw"
	bad.User = "SENTINEL" + "user"
	if err := g.Apply(t.Context(), []StreamSpec{bad}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "two refused attempts", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.tries) >= 2
	})
	x := g.Status("cam-1", ProfileMain)
	if x.State == StateLive || x.LastError == "" {
		t.Fatalf("status %+v; want a down stream with an error", x)
	}
	host := strings.TrimPrefix(bad.URL, "rtsp://")
	host = host[:strings.IndexByte(host, '/')]
	ip := host[:strings.LastIndexByte(host, ':')]
	for _, where := range []string{x.LastError, r.text()} {
		for _, secret := range []string{bad.Pass, bad.User, bad.URL, host, ip} {
			if strings.Contains(where, secret) {
				t.Errorf("%q appears in %q", secret, where)
			}
		}
	}
}
