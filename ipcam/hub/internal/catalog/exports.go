package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// The states of an export.
const (
	ExportQueued  = "queued"
	ExportRunning = "running"
	ExportDone    = "done"
	ExportFailed  = "failed"
)

// ErrNoExport is an export id with no row.
var ErrNoExport = errors.New("catalog: no such export")

// Export is an MP4 export (§8.5 step 6); Path is relative to
// <data>/exports.
type Export struct {
	ID, Cam, Path, State, DeviceID string
	FromMs, ToMs, Bytes            int64
	SHA256                         []byte
	CreatedMs, FinishedMs          int64 // FinishedMs 0 until it ends
}

const exportColumns = "id, camera_id, from_ms, to_ms, path, bytes, sha256, state, created_ms, coalesce(finished_ms, 0), device_id"

func scanExport(row rowScanner) (Export, error) {
	var e Export
	err := row.Scan(&e.ID, &e.Cam, &e.FromMs, &e.ToMs, &e.Path, &e.Bytes, &e.SHA256, &e.State, &e.CreatedMs, &e.FinishedMs, &e.DeviceID)
	return e, err
}

// PutExport writes e, inserted or replaced by its id.
func (db *DB) PutExport(ctx context.Context, e Export) error {
	var finished any
	if e.FinishedMs != 0 {
		finished = e.FinishedMs
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO exports (id, camera_id, from_ms, to_ms, path, bytes, sha256, state, created_ms, finished_ms, device_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET from_ms = excluded.from_ms, to_ms = excluded.to_ms, path = excluded.path, bytes = excluded.bytes,
			sha256 = excluded.sha256, state = excluded.state, finished_ms = excluded.finished_ms`,
		e.ID, e.Cam, e.FromMs, e.ToMs, e.Path, e.Bytes, e.SHA256, e.State, e.CreatedMs, finished, e.DeviceID); err != nil {
		return fmt.Errorf("catalog: put export: %w", err)
	}
	return nil
}

// ExportByID returns the export id, or ErrNoExport.
func (db *DB) ExportByID(ctx context.Context, id string) (Export, error) {
	e, err := scanExport(db.sql.QueryRowContext(ctx, "SELECT "+exportColumns+" FROM exports WHERE id = ?", id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Export{}, ErrNoExport
	case err != nil:
		return Export{}, fmt.Errorf("catalog: export %s: %w", id, err)
	}
	return e, nil
}

// Exports lists every export, oldest first.
func (db *DB) Exports(ctx context.Context) ([]Export, error) {
	return db.listExports(ctx, "SELECT "+exportColumns+" FROM exports ORDER BY created_ms, id")
}

// ExpiredExports lists the exports that ended before beforeMs, done or
// failed, oldest first.
func (db *DB) ExpiredExports(ctx context.Context, beforeMs int64) ([]Export, error) {
	return db.listExports(ctx, "SELECT "+exportColumns+" FROM exports WHERE state IN ('done', 'failed') AND finished_ms < ? ORDER BY finished_ms, id", beforeMs)
}

func (db *DB) listExports(ctx context.Context, q string, args ...any) ([]Export, error) {
	rows, err := db.sql.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: exports: %w", err)
	}
	var out []Export
	for rows.Next() {
		e, err := scanExport(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("catalog: exports: %w", err)
		}
		out = append(out, e)
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("catalog: exports: %w", err)
	}
	return out, nil
}

// DeleteExport deletes the export id's row.
func (db *DB) DeleteExport(ctx context.Context, id string) error {
	if _, err := db.sql.ExecContext(ctx, "DELETE FROM exports WHERE id = ?", id); err != nil {
		return fmt.Errorf("catalog: delete export: %w", err)
	}
	return nil
}
