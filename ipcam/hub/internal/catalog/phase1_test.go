package catalog

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// phase1Columns are the Phase 1 tables (§4.6) and their columns, in order.
var phase1Columns = map[string][]string{
	"settings":         {"key", "value"},
	"config_revisions": {"revision", "at_ms", "actor", "diff"},
	"audit_log":        {"seq", "ts_ms", "device_id", "action", "target", "details", "prev_hash", "hash"},
	"alerts":           {"id", "kind", "camera_id", "raised_ms", "cleared_ms", "acked_ms"},
	"cameras": {"id", "name", "vendor", "model", "firmware", "host", "onvif_port", "source", "rtsp_path", "mode",
		"recording_enabled", "audio_enabled", "min_power_loss", "time_offset_ms", "caps", "secret_id", "created_ms", "pre_roll_s", "post_roll_s"},
	"events": {"id", "camera_id", "source", "kind", "start_ms", "end_ms", "received_ms"},
	"segments": {"id", "camera_id", "profile", "local_path", "start_ms", "end_ms", "bytes", "encrypted", "local_state", "verified_at_ms",
		"codec", "sha256", "has_event", "motion_fallback", "in_ring", "part_index"},
	"gaps":           {"id", "camera_id", "profile", "start_ms", "end_ms", "reason"},
	"thumbnails":     {"id", "camera_id", "at_ms", "path", "bytes"},
	"exports":        {"id", "camera_id", "from_ms", "to_ms", "path", "bytes", "sha256", "state", "created_ms", "finished_ms", "device_id"},
	"camera_streams": {"camera_id", "profile", "codec", "width", "height", "fps", "gop", "bitrate_kbps", "b_frames", "smart_codec", "onvif_token"},
}

// phase0Migrations is how many migrations the Phase 0 spikes wrote.
const phase0Migrations = 4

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
	migrations = all[:phase0Migrations]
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

// TestMigration_Cameras: a camera has F1-02's defaults, and its source,
// mode and stream profiles are checked.
func TestMigration_Cameras(t *testing.T) {
	db := openTest(t)
	ctx := t.Context()
	exec := func(q string, args ...any) error {
		_, err := db.sql.ExecContext(ctx, q, args...)
		return err
	}
	if err := exec("INSERT INTO cameras (id, name, host, source, created_ms) VALUES ('c1', 'Poarta', '10.0.0.2', 'onvif', 1)"); err != nil {
		t.Fatalf("a camera without credentials: %v", err)
	}
	var mode string
	var rec, audio, mpl int
	if err := db.sql.QueryRowContext(ctx, "SELECT mode, recording_enabled, audio_enabled, min_power_loss FROM cameras WHERE id = 'c1'").
		Scan(&mode, &rec, &audio, &mpl); err != nil {
		t.Fatal(err)
	}
	if mode != "continuous" || rec != 1 || audio != 0 || mpl != 1 {
		t.Fatalf("defaults = %s %d %d %d; want continuous 1 0 1", mode, rec, audio, mpl)
	}
	if err := exec("INSERT INTO cameras (id, name, host, source, mode, created_ms) VALUES ('c2', 'x', 'h', 'onvif', 'sometimes', 1)"); err == nil {
		t.Error("a camera with mode 'sometimes' was stored")
	}
	if err := exec("INSERT INTO cameras (id, name, host, source, created_ms) VALUES ('c3', 'x', 'h', 'ftp', 1)"); err == nil {
		t.Error("a camera with source 'ftp' was stored")
	}
	if err := exec("INSERT INTO camera_streams (camera_id, profile, codec) VALUES ('c1', 'sub', 'h264')"); err != nil {
		t.Fatal(err)
	}
	if err := exec("INSERT INTO camera_streams (camera_id, profile) VALUES ('c1', 'third')"); err == nil {
		t.Error("a stream with profile 'third' was stored")
	}
}

// TestMigration_TrustedDevices: a device key is trusted once, with the
// owner's role only, and the pinning path is checked.
func TestMigration_TrustedDevices(t *testing.T) {
	db := openTest(t)
	ctx := t.Context()
	exec := func(q string) error {
		_, err := db.sql.ExecContext(ctx, q)
		return err
	}
	if err := exec("INSERT INTO trusted_devices VALUES ('d1', x'01', 'Galaxy A54', 'owner', 'qr', 1)"); err != nil {
		t.Fatalf("the owner: %v", err)
	}
	if err := exec("INSERT INTO trusted_devices VALUES ('d2', x'01', 'again', 'owner', 'qr', 1)"); err == nil {
		t.Error("the same key was trusted twice")
	}
	if err := exec("INSERT INTO trusted_devices VALUES ('d3', x'02', 'x', 'viewer', 'qr', 1)"); err == nil {
		t.Error("a 'viewer' was stored")
	}
	if err := exec("INSERT INTO trusted_devices VALUES ('d4', x'03', 'x', 'owner', 'cloud', 1)"); err == nil {
		t.Error("a device pinned via 'cloud' was stored")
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

// TestMigration8_FromV7: a v7 catalog's segments keep their rows and state;
// 'evicted' is accepted, any other new state refused; events are indexed.
func TestMigration8_FromV7(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.db")
	all := migrations
	migrations = all[:7]
	db, err := Open(t.Context(), path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(t.Context(),
		"INSERT INTO segments VALUES ('s1', 'c1', 'main', 'rec/c1/main/a.mp4', 1, 2, 3, 0, 'complete', 5)"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	db, err = Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var state string
	var verified int64
	var hasEvent int
	if err := db.sql.QueryRowContext(t.Context(), "SELECT local_state, verified_at_ms, has_event FROM segments WHERE id = 's1'").
		Scan(&state, &verified, &hasEvent); err != nil || state != "complete" || verified != 5 || hasEvent != 0 {
		t.Fatalf("s1 after migration: %q %d %d, %v", state, verified, hasEvent, err)
	}
	exec := func(q string) error { _, err := db.sql.ExecContext(t.Context(), q); return err }
	if err := exec("UPDATE segments SET local_state = 'evicted' WHERE id = 's1'"); err != nil {
		t.Errorf("evicted: %v", err)
	}
	if err := exec("UPDATE segments SET local_state = 'bogus' WHERE id = 's1'"); err == nil {
		t.Error("the state 'bogus' was stored")
	}
	if err := exec("INSERT INTO events VALUES ('e1', 'c1', 'camera', 'motion', 1, NULL, 1)"); err == nil {
		t.Error("an event from source 'camera' was stored")
	}
	var plan string
	if err := db.sql.QueryRowContext(t.Context(),
		"EXPLAIN QUERY PLAN SELECT * FROM events WHERE camera_id = 'c1' AND start_ms > 0").Scan(new(int), new(int), new(int), &plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "events_camera") {
		t.Errorf("the events query plan %q does not use events_camera", plan)
	}
}
