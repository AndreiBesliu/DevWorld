package recording

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rules"
)

// putFile writes a segment's file and row, ending ago before now.
func putFile(t *testing.T, m *Manager, db *catalog.DB, cam, name string, now time.Time, ago time.Duration) string {
	t.Helper()
	rel := cam + "/main/" + name + ".mp4"
	abs := filepath.Join(m.d.RecDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	end := now.Add(-ago).UnixMilli()
	if err := db.PutSegment(t.Context(), catalog.Segment{Cam: cam, Profile: "main", Path: rel, StartMs: end - 300_000, EndMs: end, Bytes: 4,
		State: catalog.StateComplete}); err != nil {
		t.Fatal(err)
	}
	return abs
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func fixedClock(m *Manager, now *time.Time, mono *time.Duration) {
	m.d.Now = func() time.Time { return *now }
	m.d.Monotonic = func() time.Duration { return *mono }
	m.wall0 = now.Round(0).Add(-*mono)
}

// TestRetention_DeletesFileAndRow: a pass deletes an old segment's file and
// row, and keeps the new ones.
func TestRetention_DeletesFileAndRow(t *testing.T) {
	m, _, _, db := newTestManager(t)
	now := time.Now()
	var mono time.Duration
	fixedClock(m, &now, &mono)
	addCamera(t, db, cam1, catalog.ModeContinuous)
	old := putFile(t, m, db, cam1, "old", now, 8*24*time.Hour)
	var keep []string
	for i := range 5 {
		keep = append(keep, putFile(t, m, db, cam1, fmt.Sprint("new", i), now, time.Duration(i)*time.Hour))
	}
	m.RunRetention(t.Context())
	if exists(old) {
		t.Fatal("the old file is still there")
	}
	for _, k := range keep {
		if !exists(k) {
			t.Fatalf("%s was deleted", k)
		}
	}
	segs, err := db.Segments(t.Context())
	if err != nil || len(segs) != 5 {
		t.Fatalf("%d rows, %v; want 5", len(segs), err)
	}
}

// TestRetention_CrashBetweenRowAndFile: a segment evicted whose file stayed
// (a crash after the row) loses its file and row at the next pass, and
// reconcile does not bring it back meanwhile.
func TestRetention_CrashBetweenRowAndFile(t *testing.T) {
	m, _, _, db := newTestManager(t)
	now := time.Now()
	var mono time.Duration
	fixedClock(m, &now, &mono)
	abs := putFile(t, m, db, cam1, "a", now, time.Hour)
	segs, err := db.Segments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EvictSegments(t.Context(), []string{segs[0].ID}); err != nil {
		t.Fatal(err)
	}
	d, err := db.DiffFiles(t.Context(), []catalog.FileFact{{Cam: cam1, Profile: "main", Path: segs[0].Path, Bytes: 4}})
	if err != nil || d.Count() != 0 {
		t.Fatalf("reconcile of an evicted row with its file: %+v, %v", d, err)
	}
	m.RunRetention(t.Context())
	if exists(abs) {
		t.Fatal("the evicted file is still there")
	}
	if segs, _ = db.Segments(t.Context()); len(segs) != 0 {
		t.Fatalf("rows %+v", segs)
	}
}

// TestRetention_Brake: a pass that would delete most segments waits for
// ConfirmRetention, with its alert, then deletes them.
func TestRetention_Brake(t *testing.T) {
	m, _, _, db := newTestManager(t)
	now := time.Now()
	var mono time.Duration
	fixedClock(m, &now, &mono)
	m.d.Storage = func(context.Context) (Storage, error) {
		return Storage{Retention: rules.LocalRetention{ContinuousDays: 1}}, nil
	}
	var old []string
	for i := range 6 {
		old = append(old, putFile(t, m, db, cam1, fmt.Sprint("old", i), now, time.Duration(2+i)*24*time.Hour))
	}
	putFile(t, m, db, cam1, "new", now, 0)
	m.RunRetention(t.Context())
	id, reason := m.PendingRetention()
	if id == "" || reason != rules.StopBrake || !exists(old[0]) {
		t.Fatalf("pending %q %q; old file there %v", id, reason, exists(old[0]))
	}
	if open, _ := db.OpenAlert(t.Context(), AlertRetentionPaused, ""); !open {
		t.Fatal("no retention_paused alert")
	}
	if err := m.ConfirmRetention(t.Context(), "nope"); !errors.Is(err, ErrUnknownPass) {
		t.Fatalf("confirm of another pass: %v", err)
	}
	if err := m.ConfirmRetention(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	for _, o := range old {
		if exists(o) {
			t.Fatalf("%s still there after the confirmation", o)
		}
	}
	if open, _ := db.OpenAlert(t.Context(), AlertRetentionPaused, ""); open {
		t.Fatal("the alert is still open")
	}
}

// TestRetention_ConfirmUsesSettingsNow: a braked pass confirmed after the
// owner raised the retention deletes only what the new retention deletes.
func TestRetention_ConfirmUsesSettingsNow(t *testing.T) {
	m, _, _, db := newTestManager(t)
	now := time.Now()
	var mono time.Duration
	fixedClock(m, &now, &mono)
	days := 1
	m.d.Storage = func(context.Context) (Storage, error) {
		return Storage{Retention: rules.LocalRetention{ContinuousDays: days}}, nil
	}
	var old []string
	for i := range 6 {
		old = append(old, putFile(t, m, db, cam1, fmt.Sprint("old", i), now, time.Duration(2+i)*24*time.Hour))
	}
	putFile(t, m, db, cam1, "new", now, 0)
	m.RunRetention(t.Context())
	id, _ := m.PendingRetention()
	if id == "" {
		t.Fatal("not braked")
	}
	days = 4 // old0..old2 (2-4 days old) are kept now
	if err := m.ConfirmRetention(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	for i, o := range old {
		if want := i < 3; exists(o) != want {
			t.Errorf("old%d there %v; want %v", i, exists(o), want)
		}
	}
}

// TestRetention_ClockJumpSuspends: a wall clock 30 days ahead of the
// monotonic one deletes nothing until confirmed.
func TestRetention_ClockJumpSuspends(t *testing.T) {
	m, _, _, db := newTestManager(t)
	now := time.Now()
	var mono time.Duration
	fixedClock(m, &now, &mono)
	addCamera(t, db, cam1, catalog.ModeContinuous)
	for i := range 20 {
		putFile(t, m, db, cam1, fmt.Sprint("s", i), now, time.Duration(i)*time.Hour)
	}
	mono += time.Minute
	now = now.Add(30 * 24 * time.Hour)
	m.RunRetention(t.Context())
	id, reason := m.PendingRetention()
	if reason != rules.StopClockJump {
		t.Fatalf("reason %q; want clock_jump", reason)
	}
	if segs, _ := db.Segments(t.Context()); len(segs) != 20 {
		t.Fatalf("%d rows after a clock jump; want 20", len(segs))
	}
	if err := m.ConfirmRetention(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	m.RunRetention(t.Context())
	if id, _ := m.PendingRetention(); id == "" {
		// All 20 are older than 7 days now: the brake holds them.
		t.Fatal("the pass after the confirmation was not braked")
	}
}
