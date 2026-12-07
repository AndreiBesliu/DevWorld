package rpc

import (
	"context"
	"database/sql"
	"math"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recording"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

const recCam = "11111111-1111-4111-8111-111111111111"

type nopRecorder struct{}

func (nopRecorder) Apply(context.Context, []recorder.Job) error { return nil }
func (nopRecorder) Closed(context.Context) <-chan recorder.SegmentClosed {
	return make(chan recorder.SegmentClosed)
}

func (nopRecorder) Status(context.Context, recorder.CameraID, recorder.Profile) recorder.RecStatus {
	return recorder.RecStatus{LastPartAgoMs: -1, LastSegmentAgoMs: -1}
}

func (nopRecorder) Stop(context.Context, recorder.CameraID, recorder.Profile, catalog.GapReason) error {
	return nil
}

type bitrateLive struct{ kbps float64 }

func (l bitrateLive) Status(string, live.Profile) live.StreamStatus {
	return live.StreamStatus{State: live.StateLive, BitrateKbps: l.kbps}
}

func (bitrateLive) Stream(string, live.Profile) (live.Stream, error) { return nil, live.ErrUnknownStream }

type nopRestream struct{}

func (nopRestream) URL(string, live.Profile) string { return "rtsp://127.0.0.1:1/x" }

type recFixture struct {
	rec hubv1connect.RecordingServiceClient
	db  *catalog.DB
}

func newRecFixture(t *testing.T, kbps float64) *recFixture {
	t.Helper()
	db, err := catalog.Open(t.Context(), filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := config.Open(t.Context(), db, audit.Writer{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO cameras (id, name, host, source, created_ms) VALUES (?, 'x', 'h', 'onvif', 1)", recCam)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	m := recording.New(recording.Deps{Catalog: db, Recorder: nopRecorder{}, Live: bitrateLive{kbps}, Restream: nopRestream{},
		RecDir: t.TempDir(), Config: store, Audit: audit.Writer{}, Storage: recording.StoredStorage(db),
		DiskSpace: func(string) (int64, int64, error) { return 50 << 30, 100 << 30, nil },
		SDCard:    func() bool { return false }, ReadOnly: func() bool { return false }})
	srv := httptest.NewServer(New(Deps{HubID: testHubID, StartedAt: started, Config: store, Catalog: db,
		Health: health.NewComponents(time.Now), Recording: m}))
	t.Cleanup(srv.Close)
	return &recFixture{rec: hubv1connect.NewRecordingServiceClient(srv.Client(), srv.URL), db: db}
}

func setMode(mode hubv1.RecordingMode, pre, post uint32, expected uint64) *connect.Request[hubv1.SetRecordingModeRequest] {
	return connect.NewRequest(&hubv1.SetRecordingModeRequest{CameraId: recCam, Mode: mode, PreRollS: pre, PostRollS: post,
		MinPowerLoss: true, ExpectedConfigRevision: expected})
}

// TestRecording_SetModeAudited: a mode change is stored, read back and
// audited as recording.mode.
func TestRecording_SetModeAudited(t *testing.T) {
	f := newRecFixture(t, 0)
	resp, err := f.rec.SetRecordingMode(t.Context(), setMode(hubv1.RecordingMode_RECORDING_MODE_MOTION, 5, 15, 0))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetConfigRevision() != 1 || resp.Msg.GetConfig().GetMode() != hubv1.RecordingMode_RECORDING_MODE_MOTION {
		t.Fatalf("response %v", resp.Msg)
	}
	got, err := f.rec.GetRecordingConfig(t.Context(), connect.NewRequest(&hubv1.GetRecordingConfigRequest{CameraId: recCam}))
	if err != nil {
		t.Fatal(err)
	}
	if c := got.Msg.GetConfig(); c.GetMode() != hubv1.RecordingMode_RECORDING_MODE_MOTION || c.GetPreRollS() != 5 || c.GetPostRollS() != 15 ||
		got.Msg.GetConfigRevision() != 1 {
		t.Fatalf("config %v", got.Msg)
	}
	var n int
	if err := f.db.WithTx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), "SELECT count(*) FROM audit_log WHERE action = 'recording.mode' AND target = ?", recCam).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("%d audit rows, %v; want 1", n, err)
	}
	// Off, then the storage settings and the card's acknowledgement.
	if _, err := f.rec.SetRecordingMode(t.Context(), setMode(hubv1.RecordingMode_RECORDING_MODE_OFF, 10, 20, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.rec.SetLocalRetention(t.Context(), connect.NewRequest(&hubv1.SetLocalRetentionRequest{
		Retention: &hubv1.LocalRetention{ContinuousDays: 3, EventsDays: 9}, WhenFull: hubv1.WhenFull_WHEN_FULL_PAUSE_KEEP_LOCAL, ExpectedConfigRevision: 2})); err != nil {
		t.Fatal(err)
	}
	if _, err := f.rec.AcknowledgeSdCardWarning(t.Context(), connect.NewRequest(&hubv1.AcknowledgeSdCardWarningRequest{ExpectedConfigRevision: 3})); err != nil {
		t.Fatal(err)
	}
	st, err := f.rec.GetStorageStatus(t.Context(), connect.NewRequest(&hubv1.GetStorageStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if s := st.Msg; s.GetRetention().GetContinuousDays() != 3 || s.GetRetention().GetEventsDays() != 9 ||
		s.GetWhenFull() != hubv1.WhenFull_WHEN_FULL_PAUSE_KEEP_LOCAL || !s.GetSdCardAcknowledged() || s.GetConfigRevision() != 4 {
		t.Fatalf("storage %v", s)
	}
}

// TestRecording_ConfigConflict: a change at a stale revision is refused
// with CONFIG_CONFLICT (CTR-17).
func TestRecording_ConfigConflict(t *testing.T) {
	f := newRecFixture(t, 0)
	if _, err := f.rec.SetRecordingMode(t.Context(), setMode(hubv1.RecordingMode_RECORDING_MODE_CONTINUOUS, 10, 20, 0)); err != nil {
		t.Fatal(err)
	}
	_, err := f.rec.SetRecordingMode(t.Context(), setMode(hubv1.RecordingMode_RECORDING_MODE_OFF, 10, 20, 0))
	if code, info := errorInfo(t, err); code != connect.CodeAborted || info.GetReason() != commonv1.ErrorReason_ERROR_REASON_CONFIG_CONFLICT {
		t.Fatalf("code %v reason %v; want CONFIG_CONFLICT", code, info.GetReason())
	}
}

// TestRecording_PreRollRange: a pre-roll of 4 or 11 s is refused.
func TestRecording_PreRollRange(t *testing.T) {
	f := newRecFixture(t, 0)
	for _, pre := range []uint32{4, 11} {
		_, err := f.rec.SetRecordingMode(t.Context(), setMode(hubv1.RecordingMode_RECORDING_MODE_MOTION, pre, 20, 0))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("pre-roll %d: %v; want invalid_argument", pre, err)
		}
	}
}

// TestRecording_Estimate: a 256 kbps stream costs ≈ 5.7 GB a day encrypted
// with min_power_loss on, ≈ 2.8 GB off or in clear (§4.5, O17).
func TestRecording_Estimate(t *testing.T) {
	near := func(got uint64, wantGB float64) bool { return math.Abs(float64(got)/1e9-wantGB) < 0.1 }
	if b, loss := recording.Estimate(256, true, true); !near(b, 5.7) || loss != 1000 {
		t.Errorf("encrypted, on: %d bytes, %d ms; want ≈ 5.7 GB, 1 s", b, loss)
	}
	if b, loss := recording.Estimate(256, false, true); !near(b, 2.8) || loss < 3000 || loss > 4000 {
		t.Errorf("encrypted, off: %d bytes, %d ms; want ≈ 2.8 GB, 3–4 s", b, loss)
	}
	f := newRecFixture(t, 256)
	got, err := f.rec.GetRecordingConfig(t.Context(), connect.NewRequest(&hubv1.GetRecordingConfigRequest{CameraId: recCam}))
	if err != nil {
		t.Fatal(err)
	}
	if e := got.Msg.GetEstimate(); !near(e.GetBytesPerDay(), 2.8) || e.GetLossOnPowerCutMs() != 1000 {
		t.Fatalf("estimate in clear %v; want ≈ 2.8 GB, 1 s", e)
	}
}

// TestRecording_PermissionDenied: the changes need RECORDING_CONTROL (the
// retention STORAGE_ADMIN), which a viewer's grant lacks; the reads need
// LIVE_VIEW.
func TestRecording_PermissionDenied(t *testing.T) {
	viewer := session.Grant{Permissions: []commonv1.Permission{commonv1.Permission_PERMISSION_LIVE_VIEW}}
	for proc, want := range map[string]commonv1.Permission{
		"/ipcam.hub.v1.RecordingService/GetRecordingConfig":       commonv1.Permission_PERMISSION_LIVE_VIEW,
		"/ipcam.hub.v1.RecordingService/GetStorageStatus":         commonv1.Permission_PERMISSION_LIVE_VIEW,
		"/ipcam.hub.v1.RecordingService/SetRecordingMode":         commonv1.Permission_PERMISSION_RECORDING_CONTROL,
		"/ipcam.hub.v1.RecordingService/AcknowledgeSdCardWarning": commonv1.Permission_PERMISSION_RECORDING_CONTROL,
		"/ipcam.hub.v1.RecordingService/ConfirmRetention":         commonv1.Permission_PERMISSION_RECORDING_CONTROL,
		"/ipcam.hub.v1.RecordingService/SetLocalRetention":        commonv1.Permission_PERMISSION_STORAGE_ADMIN,
	} {
		p, ok := RequiredPermission(proc)
		if !ok || p != want {
			t.Errorf("%s needs %v; want %v", proc, p, want)
		}
		if viewer.Has(p) != (want == commonv1.Permission_PERMISSION_LIVE_VIEW) {
			t.Errorf("a viewer's grant for %s: %v", proc, viewer.Has(p))
		}
	}
	f := newRecFixture(t, 0)
	_, err := f.rec.ConfirmRetention(t.Context(), connect.NewRequest(&hubv1.ConfirmRetentionRequest{PassId: recCam}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("confirm of no pass: %v", err)
	}
}
