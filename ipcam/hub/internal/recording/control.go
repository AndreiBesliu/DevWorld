package recording

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"google.golang.org/protobuf/proto"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rules"
)

// storageKey is the catalog settings key of hubv1.StorageSettings.
const storageKey = "storage"

// ErrUnknownCamera is the error of a camera that is not in the catalog.
var ErrUnknownCamera = errors.New("recording: unknown camera")

// Auditor appends an audit event on a transaction; audit.Writer is one.
type Auditor interface {
	AppendTx(ctx context.Context, tx *sql.Tx, e audit.Event) error
}

// StoredStorage reads the storage settings from the catalog: the defaults
// before any write. It is Deps.Storage for a hub.
func StoredStorage(db *catalog.DB) func(ctx context.Context) (Storage, error) {
	return func(ctx context.Context) (Storage, error) {
		var st *hubv1.StorageSettings
		err := db.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			st, err = readStorage(ctx, tx)
			return err
		})
		if err != nil {
			return Storage{}, err
		}
		return storageOf(st), nil
	}
}

func readStorage(ctx context.Context, tx *sql.Tx) (*hubv1.StorageSettings, error) {
	var value []byte
	st := &hubv1.StorageSettings{}
	switch err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", storageKey).Scan(&value); {
	case errors.Is(err, sql.ErrNoRows):
		return st, nil
	case err != nil:
		return nil, fmt.Errorf("recording: read the storage settings: %w", err)
	}
	if err := proto.Unmarshal(value, st); err != nil {
		return nil, fmt.Errorf("recording: decode the storage settings: %w", err)
	}
	return st, nil
}

func writeStorage(ctx context.Context, tx *sql.Tx, st *hubv1.StorageSettings) error {
	value, err := proto.MarshalOptions{Deterministic: true}.Marshal(st)
	if err != nil {
		return err
	}
	if value == nil {
		value = []byte{}
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value", storageKey, value)
	return err
}

// storageOf is st as the manager's Storage, with the defaults for what it
// leaves unset.
func storageOf(st *hubv1.StorageSettings) Storage {
	out := Storage{
		Retention: rules.LocalRetention{ContinuousDays: int(st.GetRetention().GetContinuousDays()), EventsDays: int(st.GetRetention().GetEventsDays())}.WithDefaults(),
		SDCardAck: st.GetSdCardAcknowledged(),
	}
	if st.GetWhenFull() == hubv1.WhenFull_WHEN_FULL_PAUSE_KEEP_LOCAL {
		out.WhenFull = rules.PauseKeepLocal
	}
	return out
}

// storageProto is s as the stored message.
func storageProto(s Storage) *hubv1.StorageSettings {
	wf := hubv1.WhenFull_WHEN_FULL_DELETE_OLDEST
	if s.WhenFull == rules.PauseKeepLocal {
		wf = hubv1.WhenFull_WHEN_FULL_PAUSE_KEEP_LOCAL
	}
	r := s.Retention.WithDefaults()
	return &hubv1.StorageSettings{
		Retention:          &hubv1.LocalRetention{ContinuousDays: uint32(r.ContinuousDays), EventsDays: uint32(r.EventsDays)}, //nolint:gosec // 1 to 30 days
		WhenFull:           wf,
		SdCardAcknowledged: s.SDCardAck,
	}
}

// modeProto and modeOf convert a camera's recording mode.
func modeProto(c catalog.CameraRecording) hubv1.RecordingMode {
	switch {
	case !c.Enabled || c.Mode == catalog.ModeOff:
		return hubv1.RecordingMode_RECORDING_MODE_OFF
	case c.Mode == catalog.ModeMotion:
		return hubv1.RecordingMode_RECORDING_MODE_MOTION
	}
	return hubv1.RecordingMode_RECORDING_MODE_CONTINUOUS
}

func modeOf(m hubv1.RecordingMode) string {
	switch m {
	case hubv1.RecordingMode_RECORDING_MODE_MOTION:
		return catalog.ModeMotion
	case hubv1.RecordingMode_RECORDING_MODE_OFF:
		return catalog.ModeOff
	}
	return catalog.ModeContinuous
}

// recordingConfig is a camera's RecordingConfig.
func (m *Manager) recordingConfig(c catalog.CameraRecording) *hubv1.RecordingConfig {
	return &hubv1.RecordingConfig{
		CameraId:        c.CameraID,
		Mode:            modeProto(c),
		PreRollS:        uint32(c.PreRollS),  //nolint:gosec // 5 to 10 s
		PostRollS:       uint32(c.PostRollS), //nolint:gosec // 15 to 20 s
		MinPowerLoss:    c.MinPowerLoss,
		EventsSupported: m.EventsSupported(c.CameraID),
		EventsOk:        m.EventsOK(c.CameraID),
	}
}

// cameraRecording reads one camera's settings.
func (m *Manager) cameraRecording(ctx context.Context, id string) (catalog.CameraRecording, error) {
	cams, err := m.d.Catalog.CameraRecordings(ctx)
	if err != nil {
		return catalog.CameraRecording{}, err
	}
	for _, c := range cams {
		if c.CameraID == id {
			return c, nil
		}
	}
	return catalog.CameraRecording{}, ErrUnknownCamera
}

// GetRecordingConfig is a camera's recording settings, what they cost and
// the configuration's revision (screen 11, §4.5).
func (m *Manager) GetRecordingConfig(ctx context.Context, id string) (*hubv1.GetRecordingConfigResponse, error) {
	c, err := m.cameraRecording(ctx, id)
	if err != nil {
		return nil, err
	}
	rev, err := m.d.Config.Revision(ctx)
	if err != nil {
		return nil, err
	}
	// Phase 1 records in clear: O17's padding does not apply yet.
	bytes, loss := Estimate(m.d.Live.Status(id, live.ProfileMain).BitrateKbps, c.MinPowerLoss, false)
	return &hubv1.GetRecordingConfigResponse{Config: m.recordingConfig(c), ConfigRevision: rev,
		Estimate: &hubv1.RecordingEstimate{BytesPerDay: bytes, LossOnPowerCutMs: loss}}, nil
}

// Estimate is what a stream of kbps costs a day on the disk and loses at
// most on a power cut (§4.5, O17). An encrypted part smaller than
// recorder.SmallPartBytes is padded to the age chunk with minPowerLoss on,
// and loses one part; with it off it is not padded and loses up to a
// chunk's worth of time more. 0 bytes while the bitrate is unknown.
func Estimate(kbps float64, minPowerLoss, encrypted bool) (bytesPerDay uint64, lossMs uint32) {
	const partSecs = 1
	lossMs = 1000 * partSecs
	if kbps <= 0 {
		return 0, lossMs
	}
	part := kbps * 1000 / 8 * partSecs
	if encrypted && part < recorder.SmallPartBytes {
		if minPowerLoss {
			part = math.Ceil(part/crypto.ChunkSize) * crypto.ChunkSize
		} else {
			lossMs += uint32(math.Ceil(crypto.ChunkSize / part * 1000)) //nolint:gosec // a few seconds
		}
	}
	return uint64(part * 86400 / partSecs), lossMs
}

// SetRecordingMode changes a camera's recording settings at revision
// expected, audited as recording.mode by actor, and applies them at once.
func (m *Manager) SetRecordingMode(ctx context.Context, actor string, expected uint64, req *hubv1.SetRecordingModeRequest) (*hubv1.SetRecordingModeResponse, error) {
	c, err := m.cameraRecording(ctx, req.GetCameraId())
	if err != nil {
		return nil, err
	}
	c.Mode = modeOf(req.GetMode())
	c.Enabled = req.GetMode() != hubv1.RecordingMode_RECORDING_MODE_OFF
	c.PreRollS, c.PostRollS = int(req.GetPreRollS()), int(req.GetPostRollS())
	c.MinPowerLoss = req.GetMinPowerLoss()
	cfg := m.recordingConfig(c)
	rev, err := m.d.Config.Apply(ctx, actor, expected, "recording.mode", c.CameraID, func(tx *sql.Tx) (proto.Message, error) {
		if err := catalog.SetCameraRecording(ctx, tx, c); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrUnknownCamera
			}
			return nil, err
		}
		return cfg, nil
	})
	if err != nil {
		return nil, err
	}
	m.Changed()
	return &hubv1.SetRecordingModeResponse{Config: cfg, ConfigRevision: rev}, nil
}

// GetStorageStatus is the local disk's state and settings.
func (m *Manager) GetStorageStatus(ctx context.Context) (*hubv1.GetStorageStatusResponse, error) {
	st, err := m.storage(ctx)
	if err != nil {
		return nil, err
	}
	rev, err := m.d.Config.Revision(ctx)
	if err != nil {
		return nil, err
	}
	ds := m.DiskStatus()
	pending, _ := m.PendingRetention()
	sp := storageProto(st)
	return &hubv1.GetStorageStatusResponse{
		TotalBytes: uint64(max(ds.Total, 0)), FreeBytes: uint64(max(ds.Free, 0)), HoursToFull: uint32(max(ds.HoursToFull, 0)), //nolint:gosec // non-negative
		OnSdCard: ds.OnSDCard, SdCardAcknowledged: st.SDCardAck, Retention: sp.GetRetention(), WhenFull: sp.GetWhenFull(),
		CleanupActive: ds.CleanupActive, RecordingStopped: ds.Stopped, PendingRetentionPass: pending, ConfigRevision: rev,
		RecPath: m.d.RecDir,
	}, nil
}

// updateStorage changes the stored storage settings with change, at
// revision expected, audited as action.
func (m *Manager) updateStorage(ctx context.Context, actor string, expected uint64, action string, change func(*hubv1.StorageSettings)) (uint64, error) {
	rev, err := m.d.Config.Apply(ctx, actor, expected, action, storageKey, func(tx *sql.Tx) (proto.Message, error) {
		st, err := readStorage(ctx, tx)
		if err != nil {
			return nil, err
		}
		st = storageProto(storageOf(st))
		change(st)
		if err := writeStorage(ctx, tx, st); err != nil {
			return nil, err
		}
		return st, nil
	})
	if err != nil {
		return 0, err
	}
	m.Changed()
	m.RetentionNow()
	return rev, nil
}

// SetLocalRetention changes the local retention and the full-disk policy.
func (m *Manager) SetLocalRetention(ctx context.Context, actor string, expected uint64, ret *hubv1.LocalRetention, wf hubv1.WhenFull) (uint64, error) {
	return m.updateStorage(ctx, actor, expected, "recording.retention", func(st *hubv1.StorageSettings) {
		st.Retention = proto.CloneOf(ret)
		st.WhenFull = wf
	})
}

// AcknowledgeSdCardWarning lets the hub record on an SD card (T40).
func (m *Manager) AcknowledgeSdCardWarning(ctx context.Context, actor string, expected uint64) (uint64, error) {
	return m.updateStorage(ctx, actor, expected, "recording.sd_card_ack", func(st *hubv1.StorageSettings) {
		st.SdCardAcknowledged = true
	})
}

// ConfirmRetentionAudited is ConfirmRetention, audited as
// recording.retention_confirmed by actor.
func (m *Manager) ConfirmRetentionAudited(ctx context.Context, actor, id string) error {
	_, reason := m.PendingRetention()
	if err := m.ConfirmRetention(ctx, id); err != nil {
		return err
	}
	if m.d.Audit == nil {
		return nil
	}
	return m.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		return m.d.Audit.AppendTx(ctx, tx, audit.Event{AtMs: m.d.Now().UnixMilli(), DeviceID: actor, Action: "recording.retention_confirmed",
			Target: id, Details: &hubv1.RetentionConfirmed{PassId: id, Reason: string(reason)}})
	})
}
