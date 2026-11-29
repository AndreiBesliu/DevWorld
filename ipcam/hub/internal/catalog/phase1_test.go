package catalog

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// phase1Columns are the Phase 1 tables (§4.6) and their columns, in order.
var phase1Columns = map[string][]string{
	"settings":         {"key", "value"},
	"config_revisions": {"revision", "at_ms", "actor", "diff"},
	"audit_log":        {"seq", "ts_ms", "device_id", "action", "target", "details", "prev_hash", "hash"},
	"alerts":           {"id", "kind", "camera_id", "raised_ms", "cleared_ms", "acked_ms"},
}

func tableColumns(t *testing.T, db *DB, table string) []string {
	t.Helper()
	rows, err := db.sql.QueryContext(t.Context(), "SELECT name FROM pragma_table_info(?) ORDER BY cid", table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return cols
}

// TestMigration_Phase1Tables: a fresh catalog has the settings, revisions,
// audit and alerts tables with §4.6's columns.
func TestMigration_Phase1Tables(t *testing.T) {
	db := openTest(t)
	for table, want := range phase1Columns {
		if got := tableColumns(t, db, table); !slices.Equal(got, want) {
			t.Errorf("%s columns = %v; want %v", table, got, want)
		}
	}
	// The hash columns hold exactly 32 bytes.
	_, err := db.sql.ExecContext(t.Context(),
		"INSERT INTO audit_log (seq, ts_ms, device_id, action, target, details, prev_hash, hash) VALUES (1, 0, '', 'a', '', x'', x'00', x'00')")
	if err == nil {
		t.Error("an audit row with 1-byte hashes was stored; want the CHECK to refuse it")
	}
}

// TestMigration_Phase1OnSpikeCatalog: a catalog written by the Phase 0
// migrations opens, gains the Phase 1 tables and keeps its segments.
func TestMigration_Phase1OnSpikeCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.db")
	all := migrations
	migrations = all[:len(all)-1]
	old, err := Open(t.Context(), path)
	migrations = all
	if err != nil {
		t.Fatalf("Open with the Phase 0 migrations: %v", err)
	}
	if err := old.PutSegment(t.Context(), Segment{Cam: "c1", Profile: "main", Path: "c1/main/a.mp4", StartMs: 1, EndMs: 2, Bytes: 3}); err != nil {
		t.Fatal(err)
	}
	if got := tableColumns(t, old, "settings"); len(got) != 0 {
		t.Fatalf("the Phase 0 catalog already has settings: %v", got)
	}
	_ = old.Close()

	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for table, want := range phase1Columns {
		if got := tableColumns(t, db, table); !slices.Equal(got, want) {
			t.Errorf("%s columns = %v; want %v", table, got, want)
		}
	}
	if segs, err := db.Segments(t.Context()); err != nil || len(segs) != 1 {
		t.Fatalf("segments after the migration: %d, %v; want the 1 row", len(segs), err)
	}
}

// TestBackup_KeepsSeven: a backup a day for nine days leaves the newest
// seven copies, each an openable catalog.
func TestBackup_KeepsSeven(t *testing.T) {
	db := openTest(t)
	dir := filepath.Join(t.TempDir(), "state", "backup")
	day := time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)
	for i := range 9 {
		now := day.AddDate(0, 0, i)
		got, err := db.Backup(t.Context(), dir, now)
		if err != nil {
			t.Fatalf("Backup day %d: %v", i, err)
		}
		if want := filepath.Join(dir, fmt.Sprintf("catalog-%s.db", now.Format("20060102"))); got != want {
			t.Fatalf("Backup returned %s; want %s", got, want)
		}
	}
	// A crash's temporary file of another day goes at the next backup.
	if err := os.WriteFile(filepath.Join(dir, "catalog-20261020.db.tmp"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A second backup on the same day replaces that day's copy.
	if _, err := db.Backup(t.Context(), dir, day.AddDate(0, 0, 8).Add(time.Hour)); err != nil {
		t.Fatalf("a second Backup on the same day: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	var want []string
	for i := 2; i < 9; i++ {
		want = append(want, fmt.Sprintf("catalog-%s.db", day.AddDate(0, 0, i).Format("20060102")))
	}
	if !slices.Equal(names, want) {
		t.Fatalf("backup files = %v; want %v", names, want)
	}
	for _, n := range names {
		b, err := OpenReadOnly(t.Context(), filepath.Join(dir, n))
		if err != nil {
			t.Fatalf("OpenReadOnly %s: %v", n, err)
		}
		_ = b.Close()
	}
}

func TestNewestBackup(t *testing.T) {
	dir := t.TempDir()
	if _, ok := NewestBackup(dir); ok {
		t.Fatal("an empty folder has a backup")
	}
	db := openTest(t)
	before := time.Now().Add(-time.Minute)
	if _, err := db.Backup(t.Context(), dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	if at, ok := NewestBackup(dir); !ok || at.Before(before) {
		t.Fatalf("NewestBackup = %v, %v; want the new copy", at, ok)
	}
}
