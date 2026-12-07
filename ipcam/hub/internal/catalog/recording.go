package catalog

import (
	"context"
	"database/sql"
	"fmt"
)

// The recording modes of a camera, as the catalog spells them (migration
// 6): "events" is RecordingService's MOTION.
const (
	ModeContinuous = "continuous"
	ModeMotion     = "events"
	ModeOff        = "off"
)

// CameraRecording is a camera's recording settings (§4.6, §8.4).
type CameraRecording struct {
	CameraID            string
	Mode                string
	Enabled             bool
	MinPowerLoss        bool
	PreRollS, PostRollS int
}

// CameraRecordings returns every camera's recording settings, by id.
func (db *DB) CameraRecordings(ctx context.Context) ([]CameraRecording, error) {
	rows, err := db.sql.QueryContext(ctx,
		"SELECT id, mode, recording_enabled, min_power_loss, pre_roll_s, post_roll_s FROM cameras ORDER BY id")
	if err != nil {
		return nil, fmt.Errorf("catalog: camera recordings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []CameraRecording
	for rows.Next() {
		var c CameraRecording
		if err := rows.Scan(&c.CameraID, &c.Mode, &c.Enabled, &c.MinPowerLoss, &c.PreRollS, &c.PostRollS); err != nil {
			return nil, fmt.Errorf("catalog: camera recordings: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: camera recordings: %w", err)
	}
	return out, nil
}

// SetCameraRecording stores a camera's recording settings in tx; it
// returns sql.ErrNoRows for an unknown camera.
func SetCameraRecording(ctx context.Context, tx *sql.Tx, c CameraRecording) error {
	res, err := tx.ExecContext(ctx,
		"UPDATE cameras SET mode = ?, recording_enabled = ?, min_power_loss = ?, pre_roll_s = ?, post_roll_s = ? WHERE id = ?",
		c.Mode, c.Enabled, c.MinPowerLoss, c.PreRollS, c.PostRollS, c.CameraID)
	if err != nil {
		return fmt.Errorf("catalog: set the recording of %s: %w", c.CameraID, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return sql.ErrNoRows
	}
	return nil
}
