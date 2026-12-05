package cameras

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/streamprobe"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
)

// The sentinel credentials: no stored byte, log or response may hold them.
const (
	sentinelUser = "SENT" + "INEL-user"
	sentinelPass = "SENT" + "INEL-pass"
)

// clock is the hub's clock in a test: the real time, moved by shift, so
// that a WS-UsernameToken still matches the simulator's real clock.
type clock struct {
	mu    sync.Mutex
	shift time.Duration
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.shift)
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.shift += d
	c.mu.Unlock()
}

// env is a Service over a fresh catalog, with a simulated camera.
type env struct {
	svc   *Service
	db    *catalog.DB
	cfg   *config.Store
	dir   string
	clock *clock
	sim   *onviftest.Sim
}

// newEnv starts a camera of cfg (with the sentinel credentials and RTSP
// unless set) and a Service.
func newEnv(t *testing.T, cfg onviftest.Config) *env {
	t.Helper()
	if cfg.User == "" {
		cfg.User, cfg.Pass = sentinelUser, sentinelPass
	}
	if cfg.RTSP == nil {
		cfg.RTSP = &onviftest.RTSP{}
	}
	if cfg.Brand == "" {
		cfg.Brand, cfg.Model = "Hikvision", "DS-2CD2043G2-I"
	}
	e := &env{dir: t.TempDir(), clock: &clock{}}
	e.sim = onviftest.New(cfg)
	t.Cleanup(e.sim.Close)
	var err error
	if e.db, err = catalog.Open(t.Context(), filepath.Join(e.dir, "catalog.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.db.Close() })
	if e.cfg, err = config.Open(t.Context(), e.db, audit.Writer{}); err != nil {
		t.Fatal(err)
	}
	sealer, err := crypto.NewSealer(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	e.svc = New(Deps{Catalog: e.db, Config: e.cfg, Sealer: sealer, Now: e.clock.now, AnalyzeFor: 1500 * time.Millisecond})
	return e
}

// onvifTarget is the simulated camera's ONVIF host and port.
func (e *env) onvifTarget(t *testing.T) *hubv1.OnvifTarget {
	t.Helper()
	u, err := url.Parse(e.sim.XAddr())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	return &hubv1.OnvifTarget{Host: u.Hostname(), Port: uint32(port)} //nolint:gosec // G115: a port
}

// add adds the simulated camera by ONVIF with pass, at the current
// revision.
func (e *env) add(t *testing.T, pass string) (*hubv1.Camera, uint64, error) {
	t.Helper()
	rev, err := e.cfg.Revision(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return e.svc.Add(t.Context(), audit.LocalDevice, &hubv1.AddCameraRequest{
		Target: &hubv1.AddCameraRequest_Onvif{Onvif: e.onvifTarget(t)}, Username: sentinelUser, Password: pass, Name: "Poarta",
		ExpectedConfigRevision: rev})
}

// mustAdd adds the camera with the right password.
func (e *env) mustAdd(t *testing.T) (*hubv1.Camera, uint64) {
	t.Helper()
	cam, rev, err := e.add(t, sentinelPass)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	return cam, rev
}

// probe runs the probe and returns its steps.
func (e *env) probe(t *testing.T, id string, allowMotion bool) ([]*hubv1.ProbeCameraResponse, error) {
	t.Helper()
	var steps []*hubv1.ProbeCameraResponse
	err := e.svc.Probe(t.Context(), id, allowMotion, func(r *hubv1.ProbeCameraResponse) error {
		steps = append(steps, r)
		return nil
	})
	return steps, err
}

// stored is every byte of the catalog's files.
func (e *env) stored(t *testing.T) []byte {
	t.Helper()
	var all []byte
	for _, name := range []string{"catalog.db", "catalog.db-wal"} {
		b, err := os.ReadFile(filepath.Join(e.dir, name)) //nolint:gosec // G304: the test's own temp dir
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		all = append(all, b...)
	}
	return all
}

// count is the rows of a table.
func (e *env) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.WithTx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), query, args...).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestService_AddSealsPassword(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{})
	cam, rev := e.mustAdd(t)
	if rev != 1 || !cam.GetHasCredentials() || cam.GetVendor() != "Hikvision" || !cam.GetCaps().GetOnvif() {
		t.Fatalf("Add = %v, revision %d", cam, rev)
	}
	if bytes.Contains(e.stored(t), []byte(sentinelPass)) {
		t.Fatal("the catalog's files hold the password")
	}
	if e.count(t, "SELECT count(*) FROM secrets WHERE kind = 'camera'") != 1 {
		t.Fatal("no sealed secret row")
	}
	got, err := e.svc.Get(t.Context(), cam.GetId())
	if err != nil || got.GetName() != "Poarta" {
		t.Fatalf("Get = %v, %v", got, err)
	}
}

func TestService_RTSPURLStoredWithoutUserInfo(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{})
	u, err := url.Parse(e.sim.RTSPURL(onviftest.MainProfile))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(sentinelUser, sentinelPass)
	u.RawQuery = "channel=1"
	cam, _, err := e.svc.Add(t.Context(), audit.LocalDevice, &hubv1.AddCameraRequest{
		Target: &hubv1.AddCameraRequest_RtspUrl{RtspUrl: u.String()}, Name: "Curte"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if cam.GetSource() != hubv1.CameraSource_CAMERA_SOURCE_RTSP_URL || !cam.GetHasCredentials() || len(cam.GetStreams()) != 1 ||
		cam.GetStreams()[0].GetRtspPath() != "/"+onviftest.MainProfile+"?channel=1" {
		t.Fatalf("Add = %v", cam)
	}
	var path string
	if err := e.db.WithTx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), "SELECT rtsp_path FROM cameras").Scan(&path)
	}); err != nil {
		t.Fatal(err)
	}
	if pu, err := url.Parse(path); err != nil || pu.User != nil || pu.Path != "/"+onviftest.MainProfile {
		t.Fatalf("stored rtsp_path has user info or is wrong (%v)", err)
	}
	stored := e.stored(t)
	if bytes.Contains(stored, []byte(sentinelPass)) || bytes.Contains(stored, []byte(sentinelUser)) {
		t.Fatal("the catalog's files hold the RTSP user info")
	}
	steps, err := e.probe(t, cam.GetId(), false)
	if err != nil || len(steps) != 7 || steps[0].GetState() != hubv1.ProbeState_PROBE_STATE_OK ||
		steps[1].GetState() != hubv1.ProbeState_PROBE_STATE_SKIPPED {
		t.Fatalf("probe of an RTSP camera: %v, %v", steps, err)
	}
}

func TestService_ProbeFirstStepIsAuth(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{PTZ: &onviftest.PTZ{Pan: true, Tilt: true}})
	cam, _ := e.mustAdd(t)
	var order []hubv1.ProbeCheck
	var rtspAtAuth int
	err := e.svc.Probe(t.Context(), cam.GetId(), false, func(r *hubv1.ProbeCameraResponse) error {
		if len(order) == 0 {
			rtspAtAuth = len(e.sim.RTSPRequests())
		}
		order = append(order, r.GetCheck())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []hubv1.ProbeCheck{hubv1.ProbeCheck_PROBE_CHECK_AUTH, hubv1.ProbeCheck_PROBE_CHECK_CLOCK, hubv1.ProbeCheck_PROBE_CHECK_STREAMS,
		hubv1.ProbeCheck_PROBE_CHECK_SUBSTREAM, hubv1.ProbeCheck_PROBE_CHECK_EVENTS, hubv1.ProbeCheck_PROBE_CHECK_PTZ,
		hubv1.ProbeCheck_PROBE_CHECK_SECURITY}
	if len(order) != len(want) {
		t.Fatalf("steps = %v; want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("steps = %v; want %v", order, want)
		}
	}
	if rtspAtAuth != 0 {
		t.Errorf("the auth step came after %d RTSP requests; want it before the streams", rtspAtAuth)
	}
	got, err := e.svc.Get(t.Context(), cam.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetStreams()) != 2 || got.GetStreams()[1].GetSubstreamOk() || got.GetCaps().GetPtz().GetPan() {
		t.Errorf("after the probe: %v; want 2 streams, the default substream not ok, no PTZ confirmed without motion", got)
	}
}

func TestService_ClockSkewRaisesAlert(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{ClockSkew: 2 * time.Minute})
	cam, _ := e.mustAdd(t)
	steps, err := e.probe(t, cam.GetId(), false)
	if err != nil {
		t.Fatal(err)
	}
	clk := steps[1]
	if clk.GetCheck() != hubv1.ProbeCheck_PROBE_CHECK_CLOCK || clk.GetState() != hubv1.ProbeState_PROBE_STATE_WARNING ||
		clk.GetReason() != reasonClockSkew || clk.GetGuideId() != "hikvision.ntp" {
		t.Fatalf("clock step = %v", clk)
	}
	open := "SELECT count(*) FROM alerts WHERE kind = 'camera_clock' AND camera_id = ? AND cleared_ms IS NULL"
	if n := e.count(t, open, cam.GetId()); n != 1 {
		t.Fatalf("open camera_clock alerts = %d; want 1", n)
	}
	got, _ := e.svc.Get(t.Context(), cam.GetId())
	if got.GetHealth().GetState() != hubv1.CameraHealthState_CAMERA_HEALTH_STATE_DEGRADED || got.GetTimeOffsetMs() < 119000 {
		t.Fatalf("camera = %v; want DEGRADED with a 2 min offset", got)
	}
	// The hub's clock catches up: the next probe clears the alert.
	e.clock.advance(2 * time.Minute)
	if _, err := e.probe(t, cam.GetId(), false); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, open, cam.GetId()); n != 0 {
		t.Fatalf("open camera_clock alerts = %d; want it cleared", n)
	}
	if got, _ := e.svc.Get(t.Context(), cam.GetId()); got.GetHealth().GetState() != hubv1.CameraHealthState_CAMERA_HEALTH_STATE_OK {
		t.Fatalf("health = %v; want OK", got.GetHealth())
	}
}

func TestService_LockoutAfterThreeFailures(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{Basic: true})
	// Each Add tries several login methods: the camera sees 3 refused
	// logins in all, whatever the count of Adds, also at once.
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if _, _, err := e.add(t, "wrong"); !errors.Is(err, ErrAuth) {
				t.Errorf("Add with a wrong password: %v; want ErrAuth", err)
			}
		})
	}
	wg.Wait()
	if n := e.sim.Refused(); n != maxLoginFailures {
		t.Fatalf("the camera refused %d logins; want %d", n, maxLoginFailures)
	}
	before := len(e.sim.Requests())
	_, _, err := e.add(t, sentinelPass)
	var locked *LockedError
	if !errors.As(err, &locked) || locked.RetryAfter <= 0 || locked.RetryAfter > time.Minute {
		t.Fatalf("Add after 3 refusals: %v; want a LockedError", err)
	}
	if n := len(e.sim.Requests()); n != before {
		t.Fatalf("the camera got %d requests during the lockout; want 0", n-before)
	}
	// The same host however spelt shares the lockout.
	if hostKey("onvif", "CAM.lan.", 80) != hostKey("onvif", "cam.lan", 80) {
		t.Fatal("a host's spellings get lockouts of their own")
	}
	e.clock.advance(61 * time.Second)
	if _, _, err := e.add(t, sentinelPass); err != nil {
		t.Fatalf("Add after the lockout: %v", err)
	}
}

// TestService_RTSPQueryCredentialsSealed: a URL that carries its login in
// the query keeps it sealed, not in rtsp_path nor in a response, and the
// stream is still asked with it.
func TestService_RTSPQueryCredentialsSealed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{})
	var asked string
	e.svc.d.Analyze = func(_ context.Context, rawURL, _, _ string, _ time.Duration) (streamprobe.Report, error) {
		asked = rawURL
		return streamprobe.Report{Codec: streamprobe.CodecH264, Width: 640, Height: 360, FPS: 12, GOPFrames: 12, Keyframes: 2, Frames: 24}, nil
	}
	cam, _, err := e.svc.Add(t.Context(), audit.LocalDevice, &hubv1.AddCameraRequest{
		Target: &hubv1.AddCameraRequest_RtspUrl{RtspUrl: "rtsp://192.0.2.9:88/videoMain?usr=admin&pwd=" + sentinelPass + "&ch=1"}, Name: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := url.Parse(asked); u.Query().Get("pwd") != sentinelPass || u.Query().Get("ch") != "1" {
		t.Fatalf("the stream was asked without its query login")
	}
	if bytes.Contains(e.stored(t), []byte(sentinelPass)) || bytes.Contains([]byte(cam.String()), []byte(sentinelPass)) ||
		cam.GetStreams()[0].GetRtspPath() != "/videoMain?ch=1" || !cam.GetHasCredentials() {
		t.Fatalf("the query login leaked or was lost: %v", cam.GetStreams())
	}
}

// TestService_RemoveTellsHealth: a removed camera's health is withdrawn.
func TestService_RemoveTellsHealth(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{ClockSkew: 2 * time.Minute})
	var mu sync.Mutex
	states := map[string]*hubv1.CameraHealth{}
	e.svc.d.OnHealth = func(id string, h *hubv1.CameraHealth) {
		mu.Lock()
		defer mu.Unlock()
		if h == nil {
			delete(states, id)
			return
		}
		states[id] = h
	}
	cam, rev := e.mustAdd(t)
	if _, err := e.probe(t, cam.GetId(), false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	n := len(states)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("health known of %d cameras; want 1", n)
	}
	if _, err := e.svc.Remove(t.Context(), audit.LocalDevice, cam.GetId(), rev); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(states) != 0 {
		t.Fatalf("a removed camera keeps its health: %v", states)
	}
}

// TestService_StreamURIRebasedOnCameraHost: a stream URI that names another
// host is asked on the camera's own host, with its port.
func TestService_StreamURIRebasedOnCameraHost(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{StreamURIs: map[string]string{"main": "rtsp://10.9.9.9:8554/main", "sub": "rtsp://10.9.9.9:8554/sub"}})
	var mu sync.Mutex
	var hosts []string
	e.svc.d.Analyze = func(_ context.Context, rawURL, _, _ string, _ time.Duration) (streamprobe.Report, error) {
		u, _ := url.Parse(rawURL)
		mu.Lock()
		hosts = append(hosts, u.Host)
		mu.Unlock()
		return streamprobe.Report{}, streamprobe.ErrNoMedia
	}
	cam, _ := e.mustAdd(t)
	if _, err := e.probe(t, cam.GetId(), false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hosts) == 0 {
		t.Fatal("no stream was asked")
	}
	for _, h := range hosts {
		if h != "127.0.0.1:8554" {
			t.Fatalf("a stream was asked at %s; want the camera's host with the URI's port", h)
		}
	}
}

func TestService_ProfileNeedsConsent(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{})
	cam, rev := e.mustAdd(t)
	_, _, err := e.svc.ApplyStreamProfile(t.Context(), audit.LocalDevice, cam.GetId(), false, rev)
	var inv *config.InvalidError
	if !errors.As(err, &inv) {
		t.Fatalf("ApplyStreamProfile without consent: %v; want an InvalidError", err)
	}
	if n := e.sim.EncoderSets(); n != 0 {
		t.Fatalf("the camera got %d SetVideoEncoderConfiguration; want 0", n)
	}
}

func TestService_ProfileAppliedAndReanalysed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{})
	cam, rev := e.mustAdd(t)
	info, rev2, err := e.svc.ApplyStreamProfile(t.Context(), audit.LocalDevice, cam.GetId(), true, rev)
	if err != nil {
		t.Fatal(err)
	}
	if rev2 != rev+1 || !info.GetSubstreamOk() || info.GetCodec() != "h264" || info.GetFps() < 11.5 || info.GetFps() > 12.5 ||
		info.GetGopFrames() < 11 || info.GetGopFrames() > 13 || info.GetBFrames() {
		t.Fatalf("ApplyStreamProfile = %v, revision %d", info, rev2)
	}
	enc := e.sim.Encoder(onviftest.SubProfile)
	if enc.W != 640 || enc.H != 360 || enc.FPS != 12 || enc.GovLength != 12 || enc.BitrateKbps != 512 || enc.Profile != "Main" {
		t.Fatalf("the camera's substream encoder = %+v; want T22's", enc)
	}
	got, _ := e.svc.Get(t.Context(), cam.GetId())
	if len(got.GetStreams()) != 1 || !got.GetStreams()[0].GetSubstreamOk() {
		t.Fatalf("stored streams = %v", got.GetStreams())
	}
}

func TestService_ProfileLockedOpensGuide(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{ProfileLocked: true})
	cam, rev := e.mustAdd(t)
	_, _, err := e.svc.ApplyStreamProfile(t.Context(), audit.LocalDevice, cam.GetId(), true, rev)
	var locked *ProfileLockedError
	if !errors.As(err, &locked) || locked.GuideID != "hikvision.substream_manual" {
		t.Fatalf("ApplyStreamProfile on a locked camera: %v; want the guide", err)
	}
	if r, _ := e.cfg.Revision(t.Context()); r != rev {
		t.Fatalf("revision = %d; want %d unchanged", r, rev)
	}
	steps, err := e.probe(t, cam.GetId(), false)
	if err != nil {
		t.Fatal(err)
	}
	if sub := steps[3]; sub.GetCheck() != hubv1.ProbeCheck_PROBE_CHECK_SUBSTREAM || sub.GetGuideId() != "hikvision.substream_manual" {
		t.Fatalf("substream step = %v; want the vendor guide", sub)
	}
}

func TestService_RemoveDeletesSecret(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{})
	cam, rev := e.mustAdd(t)
	if _, err := e.probe(t, cam.GetId(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Remove(t.Context(), audit.LocalDevice, cam.GetId(), rev); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"SELECT count(*) FROM secrets", "SELECT count(*) FROM cameras", "SELECT count(*) FROM camera_streams"} {
		if n := e.count(t, q); n != 0 {
			t.Errorf("%s = %d; want 0", q, n)
		}
	}
	if _, err := e.svc.Get(t.Context(), cam.GetId()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Remove: %v; want ErrNotFound", err)
	}
}

func TestService_RevisionConflict(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{})
	_, _, err := e.svc.Add(t.Context(), audit.LocalDevice, &hubv1.AddCameraRequest{
		Target: &hubv1.AddCameraRequest_Onvif{Onvif: e.onvifTarget(t)}, Username: sentinelUser, Password: sentinelPass, Name: "x",
		ExpectedConfigRevision: 5})
	if !errors.Is(err, config.ErrConflict) {
		t.Fatalf("Add at a stale revision: %v; want ErrConflict", err)
	}
	if e.count(t, "SELECT count(*) FROM cameras") != 0 || e.count(t, "SELECT count(*) FROM secrets") != 0 {
		t.Fatal("the refused Add stored rows")
	}
	cam, rev := e.mustAdd(t)
	if _, err := e.svc.Remove(t.Context(), audit.LocalDevice, cam.GetId(), rev-1); !errors.Is(err, config.ErrConflict) {
		t.Fatalf("Remove at a stale revision: %v; want ErrConflict", err)
	}
	if _, _, err := e.svc.ApplyStreamProfile(t.Context(), audit.LocalDevice, cam.GetId(), true, rev-1); !errors.Is(err, config.ErrConflict) ||
		e.sim.EncoderSets() != 0 {
		t.Fatalf("ApplyStreamProfile at a stale revision: %v, %d sets; want ErrConflict before the camera", err, e.sim.EncoderSets())
	}
}

func TestProposeSubstream_NearestWithinOptions(t *testing.T) {
	t.Parallel()
	got := ProposeSubstream(onvifEncoder("t", 704, 576), onvifOptions())
	if got.W != 640 || got.H != 360 || got.FPS != 12 || got.GovLength != 12 || got.BitrateKbps != 512 || got.Profile != "Main" ||
		got.Token != "t" {
		t.Fatalf("ProposeSubstream = %+v", got)
	}
}

func onvifEncoder(token string, w, h int) onvif.Encoder {
	return onvif.Encoder{Token: token, Codec: "H264", W: w, H: h, FPS: 25, GovLength: 50, BitrateKbps: 1024, Profile: "High"}
}

func onvifOptions() onvif.EncoderOptions {
	return onvif.EncoderOptions{Resolutions: []onvif.Resolution{{W: 1920, H: 1080}, {W: 704, H: 576}, {W: 640, H: 360}, {W: 352, H: 288}},
		FPSMin: 1, FPSMax: 25, GovMin: 1, GovMax: 100, BitrateMin: 64, BitrateMax: 4096, Profiles: []string{"Baseline", "Main", "High"}}
}
