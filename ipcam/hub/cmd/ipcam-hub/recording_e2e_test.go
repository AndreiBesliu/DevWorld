package main

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rtsptest"
)

// recordingHub is a serve that records, with 2 s segments, and one
// simulated camera added.
type recordingHub struct {
	*runningHub
	data  string
	sim   *onviftest.Sim
	camID string
	rec   hubv1connect.RecordingServiceClient
}

// startRecordingHub starts serve with the MediaMTX fork and adds a camera.
// MediaMTX runs this test binary as the segment hook, so mainEnv makes it
// run the hook command.
func startRecordingHub(t *testing.T, extra ...string) *recordingHub {
	t.Helper()
	return startRecordingHubAs(t, e2eUser, e2ePass, extra...)
}

// startRecordingHubAs is startRecordingHub with the camera's credentials.
func startRecordingHubAs(t *testing.T, user, pass string, extra ...string) *recordingHub {
	t.Helper()
	bin := rtsptest.MediaMTX(t)
	t.Setenv(mainEnv, "1")
	sim := onviftest.New(onviftest.Config{User: user, Pass: pass, Brand: "Dahua", RTSP: &onviftest.RTSP{}})
	t.Cleanup(sim.Close)
	xu, err := url.Parse(sim.XAddr())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(xu.Port())
	data := t.TempDir()
	h := startServe(t, data, append([]string{"--mediamtx", bin, "--test-segment-secs", "2"}, extra...)...)
	cams := hubv1connect.NewCameraServiceClient(http.DefaultClient, "http://"+h.addr)
	added, err := cams.AddCamera(t.Context(), connect.NewRequest(&hubv1.AddCameraRequest{
		Target:   &hubv1.AddCameraRequest_Onvif{Onvif: &hubv1.OnvifTarget{Host: xu.Hostname(), Port: uint32(port)}}, //nolint:gosec // G115: a port
		Username: user, Password: pass, Name: "Poarta"}))
	if err != nil {
		t.Fatalf("AddCamera: %v", err)
	}
	return &recordingHub{runningHub: h, data: data, sim: sim, camID: added.Msg.GetCamera().GetId(),
		rec: hubv1connect.NewRecordingServiceClient(http.DefaultClient, "http://"+h.addr)}
}

// recordArgs are serve's arguments to record with the MediaMTX fork when
// MEDIAMTX_BIN names it, and none otherwise: the tests that take them run
// with recording on in CI, and without it where the fork was not built.
func recordArgs(t *testing.T) []string {
	t.Helper()
	bin := os.Getenv("MEDIAMTX_BIN")
	if bin == "" {
		return nil
	}
	t.Setenv(mainEnv, "1")
	return []string{"--mediamtx", bin}
}

// catalogOf reads the hub's catalog while the hub runs.
func (r *recordingHub) catalogOf(t *testing.T) *catalog.DB {
	t.Helper()
	cat, err := catalog.OpenReadOnly(t.Context(), filepath.Join(r.data, "state", "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

// indexedSegments counts the camera's closed main segments whose part
// index was written.
func (r *recordingHub) indexedSegments(t *testing.T) int {
	t.Helper()
	cat := r.catalogOf(t)
	defer func() { _ = cat.Close() }()
	segs, err := cat.Segments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, s := range segs {
		if s.Cam != r.camID || s.Profile != "main" || s.State != catalog.StateComplete {
			continue
		}
		if idx, err := cat.GetSegmentIndex(t.Context(), s.Path); err == nil && len(idx.Parts) > 0 {
			n++
		}
	}
	return n
}

// waitFor polls cond every 250 ms until it holds or d passes.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not after %v", what, d)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// TestE2E_RecordContinuous (F1-04 Task 9): a camera added to a recording
// hub is recorded continuously, and its closed segments reach the catalog
// with their part index.
func TestE2E_RecordContinuous(t *testing.T) {
	r := startRecordingHub(t)
	waitFor(t, 60*time.Second, "two indexed segments", func() bool { return r.indexedSegments(t) >= 2 })
	st, err := r.rec.GetStorageStatus(t.Context(), connect.NewRequest(&hubv1.GetStorageStatusRequest{}))
	if err != nil {
		t.Fatalf("GetStorageStatus: %v", err)
	}
	if st.Msg.GetTotalBytes() == 0 || st.Msg.GetRecordingStopped() {
		t.Errorf("storage status %v", st.Msg)
	}
}

// TestE2E_CameraOfflineGap (F1-04 Task 9): a camera that stops sending
// gets a camera_offline gap.
func TestE2E_CameraOfflineGap(t *testing.T) {
	r := startRecordingHub(t)
	waitFor(t, 60*time.Second, "an indexed segment", func() bool { return r.indexedSegments(t) >= 1 })
	r.sim.Close()
	waitFor(t, 60*time.Second, "a camera_offline gap", func() bool {
		cat := r.catalogOf(t)
		defer func() { _ = cat.Close() }()
		gaps, err := cat.Gaps(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range gaps {
			if g.Cam == r.camID && g.Reason == catalog.GapCameraOffline {
				return true
			}
		}
		return false
	})
}

// TestE2E_SDCardGate (T40): on an SD card nothing is recorded until the
// owner acknowledges the warning.
func TestE2E_SDCardGate(t *testing.T) {
	r := startRecordingHub(t, "--test-sd-card")
	var st *connect.Response[hubv1.GetStorageStatusResponse]
	waitFor(t, 30*time.Second, "rec/ seen on an SD card", func() bool {
		var err error
		if st, err = r.rec.GetStorageStatus(t.Context(), connect.NewRequest(&hubv1.GetStorageStatusRequest{})); err != nil {
			t.Fatalf("GetStorageStatus: %v", err)
		}
		return st.Msg.GetOnSdCard()
	})
	if st.Msg.GetSdCardAcknowledged() {
		t.Fatal("the warning is acknowledged before the owner did")
	}
	time.Sleep(6 * time.Second) // three segments' worth
	if n := r.indexedSegments(t); n != 0 {
		t.Fatalf("%d segments recorded before the acknowledgement", n)
	}
	if _, err := r.rec.AcknowledgeSdCardWarning(t.Context(), connect.NewRequest(&hubv1.AcknowledgeSdCardWarningRequest{
		ExpectedConfigRevision: st.Msg.GetConfigRevision()})); err != nil {
		t.Fatalf("AcknowledgeSdCardWarning: %v", err)
	}
	waitFor(t, 60*time.Second, "an indexed segment after the acknowledgement", func() bool { return r.indexedSegments(t) >= 1 })
}

// TestSentinel_Recording (F1-04 Task 9): once a camera was recorded, no
// file under the data folder (MediaMTX's configuration in state/run, the
// catalog, the logs, the recordings) and no line of serve's stderr holds
// the camera's credentials.
func TestSentinel_Recording(t *testing.T) {
	const (
		user = "SENT" + "INEL-rec-user"
		pass = "SENT" + "INEL-rec-pass"
	)
	r := startRecordingHubAs(t, user, pass)
	waitFor(t, 60*time.Second, "two indexed segments", func() bool { return r.indexedSegments(t) >= 2 })
	// An export and a thumbnail (F1-05) are on the disk too.
	exp := hubv1connect.NewExportServiceClient(http.DefaultClient, "http://"+r.addr)
	now := time.Now()
	created, err := exp.CreateExport(t.Context(), connect.NewRequest(&hubv1.CreateExportRequest{CameraId: r.camID,
		Range: &hubv1.CreateExportRequest_Interval{Interval: &commonv1.TimeRange{
			Start: timestamppb.New(now.Add(-time.Minute)), End: timestamppb.New(now)}}}))
	if err != nil {
		t.Fatalf("CreateExport: %v", err)
	}
	watch, err := exp.WatchExport(t.Context(), connect.NewRequest(&hubv1.WatchExportRequest{ExportId: created.Msg.GetExportId()}))
	if err != nil {
		t.Fatalf("WatchExport: %v", err)
	}
	for watch.Receive() {
	}
	if err := watch.Err(); err != nil {
		t.Fatalf("WatchExport: %v", err)
	}
	waitFor(t, 30*time.Second, "a thumbnail", func() bool {
		ents, _ := os.ReadDir(filepath.Join(r.data, "thumbs", r.camID))
		return len(ents) > 0
	})
	r.stop()
	if code := r.wait(t); code != exitOK {
		t.Fatalf("serve exited with %d", code)
	}
	var walked []string
	err = filepath.WalkDir(r.data, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own data folder
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(r.data, path)
		walked = append(walked, rel)
		for _, s := range []string{user, pass} {
			if bytes.Contains(b, []byte(s)) {
				t.Errorf("%s holds a camera credential", rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	run := false
	for _, p := range walked {
		run = run || strings.HasPrefix(filepath.ToSlash(p), "state/run/")
	}
	if !run {
		t.Errorf("no file under state/run in %v; want MediaMTX's configuration", walked)
	}
	for _, dir := range []string{"exports/", "thumbs/"} {
		found := false
		for _, p := range walked {
			found = found || strings.HasPrefix(filepath.ToSlash(p), dir)
		}
		if !found {
			t.Errorf("no file under %s in %v", dir, walked)
		}
	}
	for _, s := range []string{user, pass} {
		if strings.Contains(r.stderr.String(), s) {
			t.Error("serve's stderr holds a camera credential")
		}
	}
}
