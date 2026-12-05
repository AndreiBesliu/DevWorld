package rpc

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/discovery"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/streamprobe"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
)

// The sentinel credentials, which no response may hold.
const (
	camUser = "SENT" + "INEL-user"
	camPass = "SENT" + "INEL-pass"
)

// camFixture is the camera services over a fresh catalog.
type camFixture struct {
	srv       *httptest.Server
	cams      hubv1connect.CameraServiceClient
	ptz       hubv1connect.PtzServiceClient
	discovery hubv1connect.DiscoveryServiceClient
	cfg       *config.Store
}

// newCamFixture serves the camera services; deps, when set, changes the
// cameras service's dependencies, and scan is the discovery scan.
func newCamFixture(t testing.TB, change func(*cameras.Deps), scan ScanFunc) *camFixture {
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
	d := cameras.Deps{Catalog: db, Config: store, Sealer: sealer, AnalyzeFor: 1500 * time.Millisecond}
	if change != nil {
		change(&d)
	}
	if scan == nil {
		scan = func(context.Context, func(discovery.Found)) {}
	}
	srv := httptest.NewServer(New(Deps{HubID: testHubID, Config: store, Catalog: db, Health: health.NewComponents(time.Now),
		Cameras: cameras.New(d), Scan: scan}))
	t.Cleanup(srv.Close)
	return &camFixture{srv: srv, cfg: store,
		cams:      hubv1connect.NewCameraServiceClient(srv.Client(), srv.URL),
		ptz:       hubv1connect.NewPtzServiceClient(srv.Client(), srv.URL),
		discovery: hubv1connect.NewDiscoveryServiceClient(srv.Client(), srv.URL)}
}

// startCamera starts a simulated camera with the sentinel credentials.
func startCamera(t *testing.T, cfg onviftest.Config) (*onviftest.Sim, *hubv1.OnvifTarget) {
	t.Helper()
	cfg.User, cfg.Pass = camUser, camPass
	if cfg.RTSP == nil && !cfg.OnvifOff {
		cfg.RTSP = &onviftest.RTSP{}
	}
	if cfg.Brand == "" {
		cfg.Brand = "Dahua"
	}
	sim := onviftest.New(cfg)
	t.Cleanup(sim.Close)
	u, err := url.Parse(sim.XAddr())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	return sim, &hubv1.OnvifTarget{Host: u.Hostname(), Port: uint32(port)} //nolint:gosec // G115: a port
}

func (f *camFixture) add(t *testing.T, target *hubv1.OnvifTarget, pass string) (*hubv1.AddCameraResponse, error) {
	t.Helper()
	rev, err := f.cfg.Revision(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.cams.AddCamera(t.Context(), connect.NewRequest(&hubv1.AddCameraRequest{
		Target: &hubv1.AddCameraRequest_Onvif{Onvif: target}, Username: camUser, Password: pass, Name: "Poarta",
		ExpectedConfigRevision: rev}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// probe runs ProbeCamera and returns its steps.
func (f *camFixture) probe(t *testing.T, id string, allowMotion bool) ([]*hubv1.ProbeCameraResponse, error) {
	t.Helper()
	stream, err := f.cams.ProbeCamera(t.Context(), connect.NewRequest(&hubv1.ProbeCameraRequest{CameraId: id, AllowMotion: allowMotion}))
	if err != nil {
		return nil, err
	}
	var steps []*hubv1.ProbeCameraResponse
	for stream.Receive() {
		steps = append(steps, stream.Msg())
	}
	return steps, stream.Err()
}

// holdsSecret reports whether m, as protobuf bytes or as JSON, holds the
// password.
func holdsSecret(t *testing.T, m proto.Message) bool {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	j, err := protojson.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Contains(b, []byte(camPass)) || bytes.Contains(j, []byte(camPass))
}

func TestCameraService_AddListGetHidePassword(t *testing.T) {
	t.Parallel()
	f := newCamFixture(t, nil, nil)
	_, target := startCamera(t, onviftest.Config{})
	added, err := f.add(t, target, camPass)
	if err != nil {
		t.Fatal(err)
	}
	id := added.GetCamera().GetId()
	list, err := f.cams.ListCameras(t.Context(), connect.NewRequest(&hubv1.ListCamerasRequest{}))
	if err != nil || len(list.Msg.GetCameras()) != 1 {
		t.Fatalf("ListCameras = %v, %v", list, err)
	}
	got, err := f.cams.GetCamera(t.Context(), connect.NewRequest(&hubv1.GetCameraRequest{CameraId: id}))
	if err != nil || got.Msg.GetCamera().GetVendor() != "Dahua" || !got.Msg.GetCamera().GetHasCredentials() {
		t.Fatalf("GetCamera = %v, %v", got, err)
	}
	ws, err := f.cams.GetSecurityWarnings(t.Context(), connect.NewRequest(&hubv1.GetSecurityWarningsRequest{CameraId: id}))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := f.cams.GetSnapshot(t.Context(), connect.NewRequest(&hubv1.GetSnapshotRequest{CameraId: id}))
	if err != nil || !bytes.Equal(snap.Msg.GetJpeg(), onviftest.SnapshotJPEG) {
		t.Fatalf("GetSnapshot = %v, %v", snap, err)
	}
	for _, m := range []proto.Message{added, list.Msg, got.Msg, ws.Msg} {
		if holdsSecret(t, m) {
			t.Fatalf("a response holds the password: %T", m)
		}
	}
}

func TestCameraService_ProbeStreams(t *testing.T) {
	t.Parallel()
	f := newCamFixture(t, nil, nil)
	_, target := startCamera(t, onviftest.Config{})
	added, err := f.add(t, target, camPass)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := f.probe(t, added.GetCamera().GetId(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 7 || steps[0].GetCheck() != hubv1.ProbeCheck_PROBE_CHECK_AUTH || steps[0].GetState() != hubv1.ProbeState_PROBE_STATE_OK ||
		steps[6].GetCheck() != hubv1.ProbeCheck_PROBE_CHECK_SECURITY {
		t.Fatalf("steps = %v", steps)
	}
	for _, s := range steps {
		if holdsSecret(t, s) {
			t.Fatalf("step %v holds the password", s.GetCheck())
		}
	}
}

// reasonOf is err's code and ErrorInfo reason.
func reasonOf(t *testing.T, err error) (connect.Code, *commonv1.ErrorInfo) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	return errorInfo(t, err)
}

func TestCameraService_ErrorsCarryReasons(t *testing.T) {
	t.Parallel()
	f := newCamFixture(t, nil, nil)
	_, target := startCamera(t, onviftest.Config{PTZ: &onviftest.PTZ{Pan: true}})
	// Each Add tries two methods: the second Add's first refusal is the
	// camera's third, which starts the lockout.
	for i := range 2 {
		_, err := f.add(t, target, "wrong")
		if code, info := reasonOf(t, err); code != connect.CodeUnauthenticated ||
			info.GetReason() != commonv1.ErrorReason_ERROR_REASON_CAMERA_AUTH_FAILED {
			t.Fatalf("wrong password %d: %v %v", i, code, info)
		}
	}
	_, err := f.add(t, target, camPass)
	if code, info := reasonOf(t, err); code != connect.CodeUnavailable || info.GetReason() != commonv1.ErrorReason_ERROR_REASON_CAMERA_AUTH_FAILED ||
		info.GetRetryAfter().AsDuration() <= 0 {
		t.Fatalf("locked: %v %v", code, info)
	}

	_, offTarget := startCamera(t, onviftest.Config{OnvifOff: true})
	_, err = f.add(t, offTarget, camPass)
	if code, info := reasonOf(t, err); code != connect.CodeFailedPrecondition ||
		info.GetReason() != commonv1.ErrorReason_ERROR_REASON_CAMERA_ONVIF_DISABLED {
		t.Fatalf("ONVIF off: %v %v", code, info)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	_, err = f.add(t, &hubv1.OnvifTarget{Host: "127.0.0.1", Port: uint32(port)}, camPass) //nolint:gosec // G115: a port
	if code, info := reasonOf(t, err); code != connect.CodeUnavailable || info.GetReason() != commonv1.ErrorReason_ERROR_REASON_CAMERA_UNREACHABLE {
		t.Fatalf("unreachable: %v %v", code, info)
	}

	unknown := "0190f5a4-7b2c-7def-8abc-0123456789ab"
	_, err = f.cams.GetCamera(t.Context(), connect.NewRequest(&hubv1.GetCameraRequest{CameraId: unknown}))
	if code, _ := reasonOf(t, err); code != connect.CodeNotFound {
		t.Fatalf("unknown camera: %v", code)
	}
	// A streaming request is validated too.
	_, err = f.probe(t, "not-a-uuid", false)
	if code, _ := reasonOf(t, err); code != connect.CodeInvalidArgument {
		t.Fatalf("invalid probe: %v", code)
	}

	// A PTZ camera probed without motion confirmed no axis.
	_, ptzTarget := startCamera(t, onviftest.Config{PTZ: &onviftest.PTZ{Pan: true}})
	added, err := f.add(t, ptzTarget, camPass)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.probe(t, added.GetCamera().GetId(), false); err != nil {
		t.Fatal(err)
	}
	_, err = f.ptz.ContinuousMove(t.Context(), connect.NewRequest(&hubv1.ContinuousMoveRequest{CameraId: added.GetCamera().GetId(),
		Velocity: &hubv1.Velocity{Pan: 0.5}}))
	if code, info := reasonOf(t, err); code != connect.CodeFailedPrecondition ||
		info.GetReason() != commonv1.ErrorReason_ERROR_REASON_PTZ_NOT_SUPPORTED {
		t.Fatalf("unconfirmed PTZ: %v %v", code, info)
	}
}

func TestCameraService_SessionLimitReason(t *testing.T) {
	t.Parallel()
	f := newCamFixture(t, func(d *cameras.Deps) {
		d.Analyze = func(context.Context, string, string, string, time.Duration) (streamprobe.Report, error) {
			return streamprobe.Report{}, streamprobe.ErrSessionLimit
		}
	}, nil)
	_, err := f.cams.AddCamera(t.Context(), connect.NewRequest(&hubv1.AddCameraRequest{
		Target: &hubv1.AddCameraRequest_RtspUrl{RtspUrl: "rtsp://127.0.0.1:1/x"}, Name: "x"}))
	if code, info := reasonOf(t, err); code != connect.CodeResourceExhausted ||
		info.GetReason() != commonv1.ErrorReason_ERROR_REASON_CAMERA_SESSION_LIMIT {
		t.Fatalf("session limit: %v %v", code, info)
	}
}

func TestDiscoveryService_StreamsFound(t *testing.T) {
	t.Parallel()
	hosts := []discovery.Found{
		{Host: netip.MustParseAddr("192.168.1.20"), Ports: []int{80, 554}, Vendor: "Hikvision", Onvif: discovery.StateOn, OnvifPort: 80,
			RTSP: discovery.StateOn, RTSPPort: 554, OUI: "44:19:B6"},
		{Host: netip.MustParseAddr("192.168.1.21"), Ports: []int{37777}, Vendor: "Dahua"},
	}
	f := newCamFixture(t, nil, func(_ context.Context, found func(discovery.Found)) {
		for _, h := range hosts {
			found(h)
		}
	})
	stream, err := f.discovery.StartScan(t.Context(), connect.NewRequest(&hubv1.StartScanRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	var got []*hubv1.StartScanResponse
	for stream.Receive() {
		got = append(got, stream.Msg())
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].GetHost() != "192.168.1.20" || got[0].GetOnvif() != hubv1.ServiceState_SERVICE_STATE_ON ||
		got[0].GetMacOui() != "44:19:B6" || got[1].GetOnvif() != hubv1.ServiceState_SERVICE_STATE_UNKNOWN || len(got[1].GetPorts()) != 1 {
		t.Fatalf("StartScan = %v", got)
	}
	guide, err := f.discovery.GetVendorGuide(t.Context(), connect.NewRequest(&hubv1.GetVendorGuideRequest{Vendor: "Hikvision",
		Topic: hubv1.GuideTopic_GUIDE_TOPIC_MANUAL_SUBSTREAM}))
	if err != nil || guide.Msg.GetGuideId() != "hikvision.substream_manual" {
		t.Fatalf("GetVendorGuide = %v, %v", guide, err)
	}
}

// TestDiscoveryService_CancelStopsScan: the client's cancel ends the scan.
func TestDiscoveryService_CancelStopsScan(t *testing.T) {
	t.Parallel()
	ended := make(chan struct{})
	f := newCamFixture(t, nil, func(ctx context.Context, found func(discovery.Found)) {
		defer close(ended)
		found(discovery.Found{Host: netip.MustParseAddr("192.168.1.20")})
		<-ctx.Done()
	})
	ctx, cancel := context.WithCancel(t.Context())
	stream, err := f.discovery.StartScan(ctx, connect.NewRequest(&hubv1.StartScanRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !stream.Receive() {
		t.Fatalf("no first host: %v", stream.Err())
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the scan did not end after the cancel")
	}
}

func TestPtzService_AutoStop(t *testing.T) {
	t.Parallel()
	f := newCamFixture(t, nil, nil)
	sim, target := startCamera(t, onviftest.Config{PTZ: &onviftest.PTZ{Pan: true, Tilt: true}})
	added, err := f.add(t, target, camPass)
	if err != nil {
		t.Fatal(err)
	}
	id := added.GetCamera().GetId()
	if _, err := f.probe(t, id, true); err != nil {
		t.Fatal(err)
	}
	caps, err := f.ptz.GetPtzCapabilities(t.Context(), connect.NewRequest(&hubv1.GetPtzCapabilitiesRequest{CameraId: id}))
	if err != nil || !caps.Msg.GetCaps().GetPan() || caps.Msg.GetCaps().GetZoom() {
		t.Fatalf("caps = %v, %v", caps, err)
	}
	before := len(sim.PTZCalls())
	start := time.Now()
	if _, err := f.ptz.ContinuousMove(t.Context(), connect.NewRequest(&hubv1.ContinuousMoveRequest{CameraId: id,
		Velocity: &hubv1.Velocity{Pan: 0.5}, Timeout: durationpb.New(300 * time.Millisecond)})); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		for _, c := range sim.PTZCalls()[before:] {
			if c.Op == "Stop" {
				if d := c.At.Sub(start); d < 300*time.Millisecond || d > 800*time.Millisecond {
					t.Fatalf("the hub stopped the head after %v; want about 300 ms", d)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no Stop without the client's; calls %v", sim.PTZCalls()[before:])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// FuzzCameraService_AddCamera: any body is answered with OK, 400 or 409,
// or with a camera error that carries an ErrorInfo; never a 5xx without
// one. The cameras are unreachable at once: no dial leaves the test.
func FuzzCameraService_AddCamera(f *testing.F) {
	noDial := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no network in the fuzz test")
	}}}
	fx := newCamFixture(f, func(d *cameras.Deps) {
		d.ONVIF = onvif.Options{HTTP: noDial, CallTimeout: time.Second}
		d.Analyze = func(context.Context, string, string, string, time.Duration) (streamprobe.Report, error) {
			return streamprobe.Report{}, streamprobe.ErrUnreachable
		}
	}, nil)
	f.Add([]byte{})
	f.Add([]byte{0x0a, 0x0b, 0x0a, 0x09, '1', '2', '7', '.', '0', '.', '0', '.', '1', 0x2a, 0x01, 'x'})
	f.Add([]byte{0x12, 0x0e, 'r', 't', 's', 'p', ':', '/', '/', 'h', '/', 'a', '?', 'b', '=', '1', 0x2a, 0x01, 'x'})
	f.Add(bytes.Repeat([]byte{0xff}, 100))
	url := fx.srv.URL + hubv1connect.CameraServiceAddCameraProcedure
	f.Fuzz(func(t *testing.T, body []byte) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/proto")
		resp, err := fx.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		switch resp.StatusCode {
		case http.StatusOK, http.StatusBadRequest, http.StatusConflict:
		case http.StatusServiceUnavailable, http.StatusUnauthorized, http.StatusPreconditionFailed, http.StatusTooManyRequests:
			if !bytes.Contains(readAll(t, resp), []byte("ipcam.common.v1.ErrorInfo")) {
				t.Fatalf("status %d without an ErrorInfo for body %x", resp.StatusCode, body)
			}
		default:
			t.Fatalf("status %d for body %x", resp.StatusCode, body)
		}
	})
}

func readAll(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	var b bytes.Buffer
	if _, err := b.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
