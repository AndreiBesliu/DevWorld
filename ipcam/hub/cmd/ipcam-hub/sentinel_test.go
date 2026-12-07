package main

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// TestSentinel_CameraPassword (HUB-03, FLW-07): a hub that adds, probes,
// changes and removes cameras writes neither of their passwords nor the
// RTSP URL's user info to any file of its data folder (catalog, WAL,
// backups, logs, keys), and puts them in no response.
func TestSentinel_CameraPassword(t *testing.T) {
	const (
		user    = "SENT" + "INEL-cam-user"
		oldPass = "SENT" + "INEL-old-pass"
		newPass = "SENT" + "INEL-new-pass"
	)
	secrets := []string{user, oldPass, newPass}
	sim := onviftest.New(onviftest.Config{User: user, Pass: oldPass, Brand: "Hikvision", Model: "DS-2DE2A404IW",
		RTSP: &onviftest.RTSP{}, PTZ: &onviftest.PTZ{Pan: true, Tilt: true}})
	t.Cleanup(sim.Close)
	xu, err := url.Parse(sim.XAddr())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(xu.Port())

	data := t.TempDir()
	h := startServe(t, data)
	base := "http://" + h.addr
	cams := hubv1connect.NewCameraServiceClient(http.DefaultClient, base)
	ptz := hubv1connect.NewPtzServiceClient(http.DefaultClient, base)
	var responses bytes.Buffer
	keep := func(m proto.Message) {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		j, err := protojson.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		responses.Write(b)
		responses.Write(j)
	}
	probe := func(id string) {
		t.Helper()
		stream, err := cams.ProbeCamera(t.Context(), connect.NewRequest(&hubv1.ProbeCameraRequest{CameraId: id, AllowMotion: true}))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for stream.Receive() {
			keep(stream.Msg())
			n++
		}
		if err := stream.Err(); err != nil || n != 7 {
			t.Fatalf("probe: %d steps, %v", n, err)
		}
	}

	added, err := cams.AddCamera(t.Context(), connect.NewRequest(&hubv1.AddCameraRequest{
		Target:   &hubv1.AddCameraRequest_Onvif{Onvif: &hubv1.OnvifTarget{Host: xu.Hostname(), Port: uint32(port)}}, //nolint:gosec // G115: a port
		Username: user, Password: oldPass, Name: "Poarta"}))
	if err != nil {
		t.Fatalf("AddCamera: %v", err)
	}
	keep(added.Msg)
	id, rev := added.Msg.GetCamera().GetId(), added.Msg.GetConfigRevision()

	ru, err := url.Parse(sim.RTSPURL(onviftest.MainProfile))
	if err != nil {
		t.Fatal(err)
	}
	ru.User = url.UserPassword(user, oldPass)
	byURL, err := cams.AddCamera(t.Context(), connect.NewRequest(&hubv1.AddCameraRequest{
		Target: &hubv1.AddCameraRequest_RtspUrl{RtspUrl: ru.String()}, Name: "Curte", ExpectedConfigRevision: rev}))
	if err != nil {
		t.Fatalf("AddCamera by RTSP URL: %v", err)
	}
	keep(byURL.Msg)
	rev = byURL.Msg.GetConfigRevision()

	probe(id)
	applied, err := cams.ApplyStreamProfile(t.Context(), connect.NewRequest(&hubv1.ApplyStreamProfileRequest{CameraId: id,
		Profile: hubv1.StreamProfile_STREAM_PROFILE_SUB, Consent: true, ExpectedConfigRevision: rev}))
	if err != nil {
		t.Fatalf("ApplyStreamProfile: %v", err)
	}
	keep(applied.Msg)
	rev = applied.Msg.GetConfigRevision()

	if _, err := ptz.ContinuousMove(t.Context(), connect.NewRequest(&hubv1.ContinuousMoveRequest{CameraId: id,
		Velocity: &hubv1.Velocity{Pan: 0.3}, Timeout: durationpb.New(200 * time.Millisecond)})); err != nil {
		t.Fatalf("ContinuousMove: %v", err)
	}
	if _, err := ptz.Stop(t.Context(), connect.NewRequest(&hubv1.StopRequest{CameraId: id})); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	preset, err := ptz.SetPreset(t.Context(), connect.NewRequest(&hubv1.SetPresetRequest{CameraId: id, Name: "Poarta"}))
	if err != nil {
		t.Fatalf("SetPreset: %v", err)
	}
	keep(preset.Msg)

	// The owner changes the camera's password, then the hub's.
	sim.SetAccount(user, newPass)
	updated, err := cams.UpdateCamera(t.Context(), connect.NewRequest(&hubv1.UpdateCameraRequest{CameraId: id,
		Username: proto.String(user), Password: proto.String(newPass), ExpectedConfigRevision: rev}))
	if err != nil {
		t.Fatalf("UpdateCamera: %v", err)
	}
	keep(updated.Msg)
	rev = updated.Msg.GetConfigRevision()
	probe(id)
	snap, err := cams.GetSnapshot(t.Context(), connect.NewRequest(&hubv1.GetSnapshotRequest{CameraId: id}))
	if err != nil {
		t.Fatalf("GetSnapshot: %v", err)
	}
	keep(snap.Msg)
	warnings, err := cams.GetSecurityWarnings(t.Context(), connect.NewRequest(&hubv1.GetSecurityWarningsRequest{CameraId: id}))
	if err != nil {
		t.Fatalf("GetSecurityWarnings: %v", err)
	}
	keep(warnings.Msg)
	list, err := cams.ListCameras(t.Context(), connect.NewRequest(&hubv1.ListCamerasRequest{}))
	if err != nil {
		t.Fatalf("ListCameras: %v", err)
	}
	keep(list.Msg)
	removed, err := cams.RemoveCamera(t.Context(), connect.NewRequest(&hubv1.RemoveCameraRequest{CameraId: id, ExpectedConfigRevision: rev}))
	if err != nil {
		t.Fatalf("RemoveCamera: %v", err)
	}
	keep(removed.Msg)

	h.stop()
	if code := h.wait(t); code != exitOK {
		t.Fatalf("serve exited with %d", code)
	}
	// A backup of the catalog, as the daily one writes it.
	db, err := catalog.Open(t.Context(), filepath.Join(data, "state", "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Backup(t.Context(), filepath.Join(data, "state", "backup"), time.Now()); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	files := 0
	err = filepath.WalkDir(data, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own data folder
		if err != nil {
			return err
		}
		files++
		for _, s := range secrets {
			if bytes.Contains(b, []byte(s)) {
				rel, _ := filepath.Rel(data, path)
				t.Errorf("%s holds a camera credential", rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 3 {
		t.Fatalf("walked %d files; want the catalog, its backup and the logs", files)
	}
	for _, s := range secrets {
		if bytes.Contains(responses.Bytes(), []byte(s)) {
			t.Error("a response holds a camera credential")
		}
	}
}
