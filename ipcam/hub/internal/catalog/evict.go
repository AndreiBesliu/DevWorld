package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// EvictSegments marks the complete segments of ids evicted in one
// transaction and returns their paths. Their files go next (RemoveEvicted's
// caller), then their rows (ForgetEvicted), so that a crash between the two
// leaves a row that says the file is to go.
func (db *DB) EvictSegments(ctx context.Context, ids []string) ([]string, error) {
	var paths []string
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			var path string
			err := tx.QueryRowContext(ctx, "UPDATE segments SET local_state = ? WHERE id = ? AND local_state = ? RETURNING local_path",
				StateEvicted, id, StateComplete).Scan(&path)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return err
			}
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("catalog: evict segments: %w", err)
	}
	return paths, nil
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
