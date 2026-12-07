package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
)

// The sources and kinds of events (§4.6).
const (
	EventSourceONVIF = "onvif"
	EventKindMotion  = "motion"
)

// Event is a motion event of a camera. EndMs is 0 while it is open.
type Event struct {
	ID, Cam, Source, Kind string
	StartMs, EndMs        int64
	ReceivedMs            int64
}

// StartMotion records that motion started on cam at startMs (§8.4 step 4):
// an open motion event stays as it is; one that ended less than postRollMs
// before startMs is open again, so its post-roll and the new motion are one
// event; otherwise a new event newID starts. It returns the event's id.
func (db *DB) StartMotion(ctx context.Context, cam string, startMs, receivedMs, postRollMs int64, newID string) (string, error) {
	var id string
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var end sql.NullInt64
		err := tx.QueryRowContext(ctx, "SELECT id, end_ms FROM events WHERE camera_id = ? AND kind = ? ORDER BY start_ms DESC, rowid DESC LIMIT 1",
			cam, EventKindMotion).Scan(&id, &end)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case !end.Valid:
			return nil
		case end.Int64+postRollMs >= startMs:
			_, err = tx.ExecContext(ctx, "UPDATE events SET end_ms = NULL WHERE id = ?", id)
			return err
		}
		id = newID
		_, err = tx.ExecContext(ctx, "INSERT INTO events (id, camera_id, source, kind, start_ms, end_ms, received_ms) VALUES (?, ?, ?, ?, ?, NULL, ?)",
			id, cam, EventSourceONVIF, EventKindMotion, startMs, receivedMs)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("catalog: start motion of %s: %w", cam, err)
	}
	return id, nil
}

// EndMotion ends cam's open motion event at endMs, or at its start if that
// is later.
func (db *DB) EndMotion(ctx context.Context, cam string, endMs int64) error {
	if _, err := db.sql.ExecContext(ctx, "UPDATE events SET end_ms = max(?, start_ms) WHERE camera_id = ? AND kind = ? AND end_ms IS NULL",
		endMs, cam, EventKindMotion); err != nil {
		return fmt.Errorf("catalog: end motion of %s: %w", cam, err)
	}
	return nil
}

// EndOpenMotion ends every open motion event at endMs, as the hub starts:
// an event a stop left open would otherwise never end.
func (db *DB) EndOpenMotion(ctx context.Context, endMs int64) error {
	if _, err := db.sql.ExecContext(ctx, "UPDATE events SET end_ms = max(?, start_ms) WHERE kind = ? AND end_ms IS NULL",
		endMs, EventKindMotion); err != nil {
		return fmt.Errorf("catalog: end open motion: %w", err)
	}
	return nil
}

// Events returns cam's events, oldest first.
func (db *DB) Events(ctx context.Context, cam string) ([]Event, error) {
	rows, err := db.sql.QueryContext(ctx,
		"SELECT id, camera_id, source, kind, start_ms, coalesce(end_ms, 0), received_ms FROM events WHERE camera_id = ? ORDER BY start_ms, rowid", cam)
	if err != nil {
		return nil, fmt.Errorf("catalog: events of %s: %w", cam, err)
	}
	defer func() { _ = rows.Close() }()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.Cam, &e.Source, &e.Kind, &e.StartMs, &e.EndMs, &e.ReceivedMs); err != nil {
			return nil, fmt.Errorf("catalog: events of %s: %w", cam, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: events of %s: %w", cam, err)
	}
	return out, nil
}

// MarkEventSegments sets has_event on each of cam's segments that ends after
// sinceMs and overlaps an event widened by its pre-roll and post-roll: the
// segments that motion mode keeps (§8.4 step 4).
func (db *DB) MarkEventSegments(ctx context.Context, cam string, preRollMs, postRollMs, sinceMs int64) error {
	if _, err := db.sql.ExecContext(ctx, `UPDATE segments SET has_event = 1
		WHERE camera_id = ? AND has_event = 0 AND end_ms > ? AND EXISTS (
			SELECT 1 FROM events e WHERE e.camera_id = segments.camera_id
			AND e.start_ms - ? < segments.end_ms AND (e.end_ms IS NULL OR e.end_ms + ? > segments.start_ms))`,
		cam, sinceMs, preRollMs, postRollMs); err != nil {
		return fmt.Errorf("catalog: mark the event segments of %s: %w", cam, err)
	}
	return nil
}

// MarkFallback sets motion_fallback on each of cam's segments that overlaps
// [fromMs, toMs); toMs 0 is open-ended. Such a segment of a motion camera
// whose events were lost is kept with the continuous retention (FLW-16).
func (db *DB) MarkFallback(ctx context.Context, cam string, fromMs, toMs int64) error {
	if toMs == 0 {
		toMs = math.MaxInt64
	}
	if _, err := db.sql.ExecContext(ctx, "UPDATE segments SET motion_fallback = 1 WHERE camera_id = ? AND motion_fallback = 0 AND end_ms > ? AND start_ms < ?",
		cam, fromMs, toMs); err != nil {
		return fmt.Errorf("catalog: mark the fallback segments of %s: %w", cam, err)
	}
	return nil
}

// MarkRing sets in_ring on cam's segments within [fromMs, toMs]: they were
// recorded in motion mode.
func (db *DB) MarkRing(ctx context.Context, cam string, fromMs, toMs int64) error {
	if _, err := db.sql.ExecContext(ctx, "UPDATE segments SET in_ring = 1 WHERE camera_id = ? AND in_ring = 0 AND start_ms >= ? AND end_ms <= ?",
		cam, fromMs, toMs); err != nil {
		return fmt.Errorf("catalog: mark the ring segments of %s: %w", cam, err)
	}
	return nil
}

// RaiseAlert opens an alert of kind for cam (empty for the hub) with id,
// unless one is open. It reports whether it opened one.
func (db *DB) RaiseAlert(ctx context.Context, id, kind, cam string, atMs int64) (bool, error) {
	raised := false
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		var open int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM alerts WHERE kind = ? AND coalesce(camera_id, '') = ? AND cleared_ms IS NULL", kind, cam).
			Scan(&open); err != nil || open > 0 {
			return err
		}
		var camID any
		if cam != "" {
			camID = cam
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO alerts (id, kind, camera_id, raised_ms) VALUES (?, ?, ?, ?)", id, kind, camID, atMs)
		raised = err == nil
		return err
	})
	if err != nil {
		return false, fmt.Errorf("catalog: raise %s: %w", kind, err)
	}
	return raised, nil
}

// ClearAlert clears the open alerts of kind for cam (empty for the hub).
func (db *DB) ClearAlert(ctx context.Context, kind, cam string, atMs int64) error {
	if _, err := db.sql.ExecContext(ctx, "UPDATE alerts SET cleared_ms = ? WHERE kind = ? AND coalesce(camera_id, '') = ? AND cleared_ms IS NULL",
		atMs, kind, cam); err != nil {
		return fmt.Errorf("catalog: clear %s: %w", kind, err)
	}
	return nil
}

// OpenAlert reports whether an alert of kind is open for cam (empty for
// the hub).
func (db *DB) OpenAlert(ctx context.Context, kind, cam string) (bool, error) {
	var n int
	if err := db.sql.QueryRowContext(ctx, "SELECT count(*) FROM alerts WHERE kind = ? AND coalesce(camera_id, '') = ? AND cleared_ms IS NULL",
		kind, cam).Scan(&n); err != nil {
		return false, fmt.Errorf("catalog: alert %s: %w", kind, err)
	}
	return n > 0, nil
}
