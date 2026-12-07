package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// deletedMergeMs is how far apart two deleted spans of a stream may be and
// still be one 'deleted' gap: a segment's boundary moves by a part or so.
const deletedMergeMs = 2_000

// Evicted is a segment that EvictSegments marked evicted.
type Evicted struct {
	Path, Cam, Profile string
	StartMs, EndMs     int64
}

// EvictSegments marks the complete segments of ids evicted in one
// transaction and returns them. Their files go next (RemoveEvicted's
// caller), then their rows (ForgetEvicted), so that a crash between the two
// leaves a row that says the file is to go. Their time becomes a 'deleted'
// gap, merged with the stream's deleted gap next to it, so that the
// timeline shows it (X1).
func (db *DB) EvictSegments(ctx context.Context, ids []string) ([]Evicted, error) {
	var out []Evicted
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			var path, cam, profile string
			var start, end int64
			err := tx.QueryRowContext(ctx,
				"UPDATE segments SET local_state = ? WHERE id = ? AND local_state = ? RETURNING local_path, camera_id, profile, start_ms, end_ms",
				StateEvicted, id, StateComplete).Scan(&path, &cam, &profile, &start, &end)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return err
			}
			out = append(out, Evicted{Path: path, Cam: cam, Profile: profile, StartMs: start, EndMs: end})
			if err := mergeDeleted(ctx, tx, cam, profile, start, end); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("catalog: evict segments: %w", err)
	}
	return out, nil
}

// EvictedPaths are the paths of the evicted segments whose rows are still
// there: their files may still be on the disk.
func (db *DB) EvictedPaths(ctx context.Context) ([]string, error) {
	rows, err := db.sql.QueryContext(ctx, "SELECT local_path FROM segments WHERE local_state = ? ORDER BY local_path", StateEvicted)
	if err != nil {
		return nil, fmt.Errorf("catalog: evicted segments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("catalog: evicted segments: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ForgetEvicted deletes the row of the evicted segment at path, and its tail
// reason, once its file is gone.
func (db *DB) ForgetEvicted(ctx context.Context, path string) error {
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM segments WHERE local_path = ? AND local_state = ?", path, StateEvicted); err != nil {
			return fmt.Errorf("catalog: forget %s: %w", path, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM tail_reasons WHERE local_path = ?", path); err != nil {
			return fmt.Errorf("catalog: forget %s: %w", path, err)
		}
		return nil
	})
}

// mergeDeleted adds [start, end) of the stream to its 'deleted' gaps: it
// widens the deleted gap that touches it (within deletedMergeMs), or
// writes a new one.
func mergeDeleted(ctx context.Context, tx *sql.Tx, cam, profile string, start, end int64) error {
	var id, gs, ge int64
	err := tx.QueryRowContext(ctx, `SELECT id, start_ms, end_ms FROM gaps
		WHERE camera_id = ? AND profile = ? AND reason = ? AND end_ms >= ? AND start_ms <= ?
		ORDER BY start_ms LIMIT 1`, cam, profile, string(GapDeleted), start-deletedMergeMs, end+deletedMergeMs).Scan(&id, &gs, &ge)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, "INSERT INTO gaps (camera_id, profile, start_ms, end_ms, reason) VALUES (?, ?, ?, ?, ?)",
			cam, profile, start, end, string(GapDeleted))
		return err
	case err != nil:
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE gaps SET start_ms = ?, end_ms = ? WHERE id = ?", min(gs, start), max(ge, end), id)
	return err
}
