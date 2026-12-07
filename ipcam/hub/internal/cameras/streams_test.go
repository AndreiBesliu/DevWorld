package cameras

import (
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
)

// TestCameras_StreamSourcesCarryCreds: an ONVIF camera gives its main and
// sub streams and an RTSP-URL camera its URL, each without user info and
// with the sealed login; every change is announced; a source prints no
// secret.
func TestCameras_StreamSourcesCarryCreds(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{})
	var changes atomic.Int32
	e.svc.d.OnStreamsChanged = func() { changes.Add(1) }
	cam, rev := e.mustAdd(t)
	u, err := url.Parse(e.sim.RTSPURL(onviftest.MainProfile))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(sentinelUser, sentinelPass)
	u.RawQuery = "channel=1&pwd=" + sentinelPass
	rtspCam, _, err := e.svc.Add(t.Context(), audit.LocalDevice, &hubv1.AddCameraRequest{
		Target: &hubv1.AddCameraRequest_RtspUrl{RtspUrl: u.String()}, Name: "Curte", ExpectedConfigRevision: rev})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if n := changes.Load(); n != 2 {
		t.Fatalf("%d change notices after two adds; want 2", n)
	}
	srcs, err := e.svc.StreamSources(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]StreamSource{}
	for _, s := range srcs {
		got[s.CameraID+"/"+s.Profile] = s
	}
	if len(got) != 3 {
		t.Fatalf("sources %v; want main and sub of the ONVIF camera and main of the RTSP one", srcs)
	}
	for _, want := range []struct {
		key, path string
	}{
		{cam.GetId() + "/" + StreamMain, "/" + onviftest.MainProfile},
		{cam.GetId() + "/" + StreamSub, "/" + onviftest.SubProfile},
		{rtspCam.GetId() + "/" + StreamMain, "/" + onviftest.MainProfile},
	} {
		s, ok := got[want.key]
		if !ok {
			t.Fatalf("no source %s", want.key)
		}
		su, err := url.Parse(s.URL)
		if err != nil || su.User != nil || su.Path != want.path || s.User != sentinelUser || s.Pass != sentinelPass {
			t.Errorf("source %s: path %q, user info %v, login %v (%v)", want.key, su.Path, su.User != nil, s.User == sentinelUser, err)
		}
		if strings.Contains(fmt.Sprint(s), sentinelPass) || strings.Contains(fmt.Sprintf("%+v", s), sentinelPass) {
			t.Errorf("source %s prints its password", want.key)
		}
	}
	if q := got[rtspCam.GetId()+"/"+StreamMain].URL; !strings.Contains(q, "pwd=") || !strings.Contains(q, "channel=1") {
		t.Errorf("the RTSP camera's credential query was not added back")
	}
	rev, err = e.cfg.Revision(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Remove(t.Context(), audit.LocalDevice, cam.GetId(), rev); err != nil {
		t.Fatal(err)
	}
	if n := changes.Load(); n != 3 {
		t.Fatalf("%d change notices after the removal; want 3", n)
	}
}

// TestCameras_EventSources: an ONVIF camera with events gives its ref with
// the sealed login; the ref prints no secret.
func TestCameras_EventSources(t *testing.T) {
	t.Parallel()
	e := newEnv(t, onviftest.Config{})
	cam, _ := e.mustAdd(t)
	refs, err := e.svc.EventSources(t.Context())
	if err != nil || len(refs) != 0 {
		t.Fatalf("refs %v, %v before the probe found events", refs, err)
	}
	if _, err := e.probe(t, cam.GetId(), false); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if refs, err = e.svc.EventSources(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].ID != cam.GetId() || refs[0].User != sentinelUser || refs[0].Pass != sentinelPass || refs[0].XAddr == "" {
		t.Fatalf("refs %v", refs)
	}
	if s := fmt.Sprintf("%v %+v %#v", refs[0], refs[0], refs[0]); strings.Contains(s, sentinelPass) {
		t.Error("a ref prints its password")
	}
}
