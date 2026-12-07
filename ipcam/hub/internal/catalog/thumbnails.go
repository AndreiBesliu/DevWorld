package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Thumbnail is a camera's JPEG snapshot at a time (T18); Path is relative
// to <data>/thumbs.
type Thumbnail struct {
	ID, Cam, Path string
	AtMs, Bytes   int64
}

// PutThumbnail writes t's row.
func (db *DB) PutThumbnail(ctx context.Context, t Thumbnail) error {
	if _, err := db.sql.ExecContext(ctx, "INSERT INTO thumbnails (id, camera_id, at_ms, path, bytes) VALUES (?, ?, ?, ?, ?)",
		t.ID, t.Cam, t.AtMs, t.Path, t.Bytes); err != nil {
		return fmt.Errorf("catalog: put thumbnail: %w", err)
	}
	return nil
}

// NearestThumbnail returns cam's thumbnail nearest to atMs, no further than
// withinMs; ok is false when there is none.
func (db *DB) NearestThumbnail(ctx context.Context, cam string, atMs, withinMs int64) (t Thumbnail, ok bool, err error) {
	// The nearest before and the nearest after, each through the index.
	const q = `SELECT id, camera_id, at_ms, path, bytes FROM (
		SELECT * FROM (SELECT id, camera_id, at_ms, path, bytes FROM thumbnails WHERE camera_id = ? AND at_ms <= ? AND at_ms >= ? ORDER BY at_ms DESC LIMIT 1)
		UNION ALL
		SELECT * FROM (SELECT id, camera_id, at_ms, path, bytes FROM thumbnails WHERE camera_id = ? AND at_ms > ? AND at_ms <= ? ORDER BY at_ms LIMIT 1)
	) ORDER BY abs(at_ms - ?) LIMIT 1`
	err = db.sql.QueryRowContext(ctx, q, cam, atMs, atMs-withinMs, cam, atMs, atMs+withinMs, atMs).Scan(&t.ID, &t.Cam, &t.AtMs, &t.Path, &t.Bytes)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Thumbnail{}, false, nil
	case err != nil:
		return Thumbnail{}, false, fmt.Errorf("catalog: nearest thumbnail: %w", err)
	}
	return t, true, nil
}

// LastThumbnailAt is the time of cam's newest thumbnail; 0 when it has none.
func (db *DB) LastThumbnailAt(ctx context.Context, cam string) (int64, error) {
	var at sql.NullInt64
	if err := db.sql.QueryRowContext(ctx, "SELECT max(at_ms) FROM thumbnails WHERE camera_id = ?", cam).Scan(&at); err != nil {
		return 0, fmt.Errorf("catalog: last thumbnail: %w", err)
	}
	return at.Int64, nil
}

// DeleteThumbnails deletes the rows of cam's thumbnails in [fromMs, toMs)
// and returns their paths, whose files the caller removes.
func (db *DB) DeleteThumbnails(ctx context.Context, cam string, fromMs, toMs int64) ([]string, error) {
	rows, err := db.sql.QueryContext(ctx, "DELETE FROM thumbnails WHERE camera_id = ? AND at_ms >= ? AND at_ms < ? RETURNING path", cam, fromMs, toMs)
	if err != nil {
		return nil, fmt.Errorf("catalog: delete thumbnails: %w", err)
	}
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("catalog: delete thumbnails: %w", err)
		}
		out = append(out, p)
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("catalog: delete thumbnails: %w", err)
	}
	return out, nil
}
