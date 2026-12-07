package recording

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rules"
)

const gib = int64(1) << 30

// diskEnv is a manager with a continuous camera and a disk of 100 GiB
// whose free space the test sets.
type diskEnv struct {
	m      *Manager
	rec    *fakeRecorder
	db     *catalog.DB
	free   int64
	health *healthLog
	st     Storage
}

func newDiskEnv(t *testing.T) *diskEnv {
	t.Helper()
	m, rec, lv, db := newTestManager(t)
	e := &diskEnv{m: m, rec: rec, db: db, free: 50 * gib, health: &healthLog{state: map[string]hubv1.ComponentState{}}}
	m.d.DiskSpace = func(string) (int64, int64, error) { return e.free, 100 * gib, nil }
	m.d.Health = e.health.set
	m.d.StateDir = t.TempDir()
	m.d.ReserveBytes = 1 << 20
	m.d.Storage = func(context.Context) (Storage, error) { return e.st, nil }
	addCamera(t, db, cam1, catalog.ModeContinuous)
	lv.set(cam1, live.StateLive)
	m.applyJobs(t.Context())
	return e
}

func (e *diskEnv) alert(t *testing.T, kind string) bool {
	t.Helper()
	open, err := e.db.OpenAlert(t.Context(), kind, "")
	if err != nil {
		t.Fatal(err)
	}
	return open
}

// TestDisk_ReserveFile: the reserve is made with room, deleted when the
// disk is full and recording stops, and made again above 15 GiB free.
func TestDisk_ReserveFile(t *testing.T) {
	e := newDiskEnv(t)
	e.st.WhenFull = rules.PauseKeepLocal
	reserve := filepath.Join(e.m.d.StateDir, "reserve.bin")
	e.m.checkSpace(t.Context())
	if info, err := os.Stat(reserve); err != nil || info.Size() != 1<<20 {
		t.Fatalf("reserve %v, %v; want 1 MiB", info, err)
	}
	if s := e.health.get("disk"); s != hubv1.ComponentState_COMPONENT_STATE_OK {
		t.Fatalf("disk %v; want OK", s)
	}
	e.free = 5 * gib
	e.m.checkSpace(t.Context())
	if _, err := os.Stat(reserve); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the reserve is still there: %v", err)
	}
	if !e.alert(t, AlertDiskFull) || len(e.rec.stopped) != 1 || e.rec.stopped[0] != catalog.GapDiskFull {
		t.Fatalf("alert %v, stops %v; want disk_full", e.alert(t, AlertDiskFull), e.rec.stopped)
	}
	if s := e.health.get("disk"); s != hubv1.ComponentState_COMPONENT_STATE_DOWN {
		t.Fatalf("disk %v; want DOWN", s)
	}
	e.m.applyJobs(t.Context())
	if j := e.rec.lastJobs(); len(j) != 0 {
		t.Fatalf("jobs while full: %v", j)
	}
	if st := e.m.DiskStatus(); !st.Stopped || !st.CleanupActive {
		t.Fatalf("status %+v", st)
	}
	e.free = 20 * gib
	e.m.checkSpace(t.Context())
	if _, err := os.Stat(reserve); err != nil || e.alert(t, AlertDiskFull) {
		t.Fatalf("reserve %v, alert %v after the space came back", err, e.alert(t, AlertDiskFull))
	}
	e.m.applyJobs(t.Context())
	if j := e.rec.lastJobs(); len(j) != 1 {
		t.Fatalf("jobs after the space came back: %v", j)
	}
}

// TestDisk_ReserveAtStartOnSmallDisk: a disk with less than 15 GiB free at
// the start still gets the reserve.
func TestDisk_ReserveAtStartOnSmallDisk(t *testing.T) {
	e := newDiskEnv(t)
	e.free = 5 * gib
	e.m.checkSpace(t.Context())
	if _, err := os.Stat(filepath.Join(e.m.d.StateDir, "reserve.bin")); err != nil {
		t.Fatalf("no reserve at the start with 5 GiB free: %v", err)
	}
}

// TestDisk_CleanupDeletes: below 10 GiB free the oldest segments go, not
// the newest hour, with the disk_cleanup alert.
func TestDisk_CleanupDeletes(t *testing.T) {
	e := newDiskEnv(t)
	now := time.Now()
	var files []string
	for i := range 4 {
		files = append(files, putFile(t, e.m, e.db, cam1, fmt.Sprint("s", i), now, time.Duration(3-i)*time.Hour))
	}
	segs, _ := e.db.Segments(t.Context())
	for _, s := range segs {
		if err := e.db.PutSegment(t.Context(), catalog.Segment{Cam: s.Cam, Profile: s.Profile, Path: s.Path, StartMs: s.StartMs, EndMs: s.EndMs,
			Bytes: 3 * gib, State: catalog.StateComplete}); err != nil {
			t.Fatal(err)
		}
	}
	e.free = 9 * gib
	e.m.checkSpace(t.Context())
	if !e.alert(t, AlertDiskCleanup) {
		t.Fatal("no disk_cleanup alert")
	}
	// 9 + 3 + 3 = 15, not above 15 GiB: s0, s1 and s2 go; s3 is the newest
	// hour.
	for i, f := range files {
		if gone := !exists(f); gone != (i < 3) {
			t.Errorf("s%d gone %v", i, gone)
		}
	}
	e.free = 16 * gib
	e.m.checkSpace(t.Context())
	if e.alert(t, AlertDiskCleanup) {
		t.Fatal("the cleanup alert stays above 15 GiB")
	}
}

// TestDisk_FullResumesAfterCleanup: with DeleteOldest, recording stopped
// for a full disk resumes once the cleanup leaves 2 GiB free, below the
// 15 GiB that ends the cleanup.
func TestDisk_FullResumesAfterCleanup(t *testing.T) {
	e := newDiskEnv(t)
	now := time.Now()
	sized := func(name string, ago time.Duration) {
		putFile(t, e.m, e.db, cam1, name, now, ago)
		segs, _ := e.db.Segments(t.Context())
		for _, s := range segs {
			if s.Path == cam1+"/main/"+name+".mp4" {
				s.Bytes = 3 * gib
				if err := e.db.PutSegment(t.Context(), s); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	sized("old", 2*time.Hour)
	e.free = gib / 2
	e.m.checkSpace(t.Context())
	if !e.alert(t, AlertDiskFull) {
		t.Fatal("no disk_full with the newest hour only and 0.5 GiB free")
	}
	// A newer segment moves the newest hour on: old can go, 3.5 GiB free.
	sized("new", 0)
	e.m.checkSpace(t.Context())
	if e.alert(t, AlertDiskFull) || e.m.DiskStatus().Stopped {
		t.Fatal("recording still stopped after the cleanup freed 3 GiB")
	}
}

// TestDisk_IOErrorsAlert: 3 I/O errors on rec/ in 60 s raise disk_faulty.
func TestDisk_IOErrorsAlert(t *testing.T) {
	e := newDiskEnv(t)
	now := time.Now()
	e.m.d.Now = func() time.Time { return now }
	e.m.IOError(t.Context())
	now = now.Add(70 * time.Second)
	e.m.IOError(t.Context())
	e.m.IOError(t.Context())
	if e.alert(t, AlertDiskFaulty) {
		t.Fatal("disk_faulty after 2 errors in 60 s")
	}
	now = now.Add(time.Second)
	e.m.IOError(t.Context())
	if !e.alert(t, AlertDiskFaulty) {
		t.Fatal("no disk_faulty after 3 errors in 60 s")
	}
	now = now.Add(11 * time.Minute)
	e.m.checkMount(t.Context())
	if e.alert(t, AlertDiskFaulty) {
		t.Fatal("disk_faulty stays after a quiet time")
	}
}

// TestSDCard_GateUntilAck: on an SD card nothing records until the owner
// acknowledges it.
func TestSDCard_GateUntilAck(t *testing.T) {
	e := newDiskEnv(t)
	e.m.d.SDCard = func() bool { return true }
	e.m.checkMount(t.Context())
	e.m.applyJobs(t.Context())
	if j := e.rec.lastJobs(); len(j) != 0 {
		t.Fatalf("jobs on an unacknowledged card: %v", j)
	}
	if !e.m.DiskStatus().OnSDCard {
		t.Fatal("the status does not say SD card")
	}
	e.st.SDCardAck = true
	e.m.applyJobs(t.Context())
	if j := e.rec.lastJobs(); len(j) != 1 {
		t.Fatalf("jobs after the acknowledgement: %v", j)
	}
}

// TestSDCard_Health: a slow fsync or an I/O error makes the card DEGRADED,
// 3 errors in 60 s FAILED with the alert and a card gap; a read-only
// remount is FAILED at once.
func TestSDCard_Health(t *testing.T) {
	e := newDiskEnv(t)
	e.st.SDCardAck = true
	e.m.d.SDCard = func() bool { return true }
	now := time.Now()
	e.m.d.Now = func() time.Time { return now }
	var probeErr error
	e.m.d.ProbeFile = func(string) (time.Duration, error) { return 10 * time.Millisecond, probeErr }
	e.m.checkMount(t.Context())
	e.m.probeCard(t.Context())
	if s := e.health.get("sdcard"); s != hubv1.ComponentState_COMPONENT_STATE_OK {
		t.Fatalf("sdcard %v; want OK", s)
	}
	probeErr = errors.New("input/output error")
	e.m.probeCard(t.Context())
	if s := e.health.get("sdcard"); s != hubv1.ComponentState_COMPONENT_STATE_DEGRADED {
		t.Fatalf("sdcard %v after an error; want DEGRADED", s)
	}
	for range 2 {
		now = now.Add(10 * time.Second)
		e.m.probeCard(t.Context())
	}
	if s := e.health.get("sdcard"); s != hubv1.ComponentState_COMPONENT_STATE_DOWN {
		t.Fatalf("sdcard %v after 3 errors; want DOWN", s)
	}
	if !e.alert(t, AlertSDCard) || len(e.rec.stopped) != 1 || e.rec.stopped[0] != catalog.GapCard {
		t.Fatalf("alert %v, stops %v", e.alert(t, AlertSDCard), e.rec.stopped)
	}
	e.m.applyJobs(t.Context())
	if j := e.rec.lastJobs(); len(j) != 0 {
		t.Fatalf("jobs on a failed card: %v", j)
	}

	r := newDiskEnv(t)
	r.st.SDCardAck = true
	r.m.d.SDCard = func() bool { return true }
	r.m.d.ReadOnly = func() bool { return true }
	r.m.checkMount(t.Context())
	if s := r.health.get("sdcard"); s != hubv1.ComponentState_COMPONENT_STATE_DOWN {
		t.Fatalf("sdcard %v on a read-only remount; want DOWN", s)
	}
}

// TestDisk_ExportsGoFirst: the emergency cleanup deletes the exports
// first; when that frees enough, no recording is deleted.
func TestDisk_ExportsGoFirst(t *testing.T) {
	e := newDiskEnv(t)
	f := putFile(t, e.m, e.db, cam1, "s0", time.Now(), 3*time.Hour)
	calls := 0
	e.m.d.FreeExports = func(context.Context) int64 {
		calls++
		e.free += 7 * gib
		return 7 * gib
	}
	e.free = 9 * gib
	e.m.checkSpace(t.Context())
	if calls != 1 || !exists(f) || e.alert(t, AlertDiskCleanup) {
		t.Fatalf("%d calls, recording kept %v", calls, exists(f))
	}
	e.m.checkSpace(t.Context()) // 16 GiB free: nothing to clean
	if calls != 1 {
		t.Fatalf("%d calls with room", calls)
	}
}
