package recording

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/events"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
)

// fakeJPEG is a minimal JPEG of n bytes.
func fakeJPEG(n int) []byte {
	b := make([]byte, n)
	copy(b, jpegMagic)
	return b
}

// thumbManager is a test manager with thumbnails on; its snapshots return
// snap's result and count the calls.
func thumbManager(t *testing.T, snap func() ([]byte, error)) (*Manager, *catalog.DB, *atomic.Int32, *time.Duration) {
	t.Helper()
	m, _, _, db := newTestManager(t)
	var calls atomic.Int32
	m.d.ThumbsDir = t.TempDir()
	m.d.Snapshot = func(context.Context, string) ([]byte, error) {
		calls.Add(1)
		return snap()
	}
	mono := new(time.Duration)
	var mu sync.Mutex
	m.d.Monotonic = func() time.Duration { mu.Lock(); defer mu.Unlock(); return *mono }
	return m, db, &calls, mono
}

func thumbRows(t *testing.T, db *catalog.DB, cam string) []catalog.TimelineThumb {
	t.Helper()
	tl, err := db.Timeline(t.Context(), cam, 0, time.Now().Add(time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return tl.Thumbs
}

// TestThumbs_AtSegmentAndEventStart: a closed main segment (the next one's
// start) and a motion start each take a thumbnail: two rows and two JPEG
// files named by their ids, and no temporary file left.
func TestThumbs_AtSegmentAndEventStart(t *testing.T) {
	m, db, calls, mono := thumbManager(t, func() ([]byte, error) { return fakeJPEG(1000), nil })
	rec := m.d.Recorder.(*fakeRecorder) //nolint:forcetypeassert // the test's
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { m.indexLoop(ctx); close(done) }()
	rec.closed <- recorder.SegmentClosed{Cam: cam1, Profile: recorder.ProfileMain, Path: filepath.Join(m.d.RecDir, "x.mp4"), StartMs: 1, EndMs: 2}
	rec.closed <- recorder.SegmentClosed{Cam: cam1, Profile: recorder.ProfileSub, Path: filepath.Join(m.d.RecDir, "y.mp4"), StartMs: 1, EndMs: 2}
	close(rec.closed)
	<-done
	m.thWG.Wait()
	cancel()
	*mono += thumbEvery
	m.onEvent(t.Context(), cam1, events.Event{Cam: cam1, Topic: "tns1:VideoSource/MotionAlarm", AtMs: time.Now().UnixMilli(), Motion: true})
	m.thWG.Wait()
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d snapshots; want 2", n)
	}
	rows := thumbRows(t, db, cam1)
	if len(rows) != 2 {
		t.Fatalf("%d thumbnail rows; want 2", len(rows))
	}
	files, err := os.ReadDir(filepath.Join(m.d.ThumbsDir, cam1))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("files %v; want 2", files)
	}
	for _, r := range rows {
		b, err := os.ReadFile(filepath.Join(m.d.ThumbsDir, cam1, r.ID+".jpg"))
		if err != nil || !bytes.HasPrefix(b, jpegMagic) {
			t.Errorf("thumbnail %s: %v", r.ID, err)
		}
	}
}

// TestThumbs_RateLimited: within 30 s of a camera's thumbnail no other is
// taken; another camera's is.
func TestThumbs_RateLimited(t *testing.T) {
	m, db, calls, mono := thumbManager(t, func() ([]byte, error) { return fakeJPEG(100), nil })
	for range 3 {
		m.SegmentStarted(t.Context(), cam1)
		*mono += 5 * time.Second
	}
	m.SegmentStarted(t.Context(), "c2")
	*mono += thumbEvery
	m.SegmentStarted(t.Context(), cam1)
	m.thWG.Wait()
	if n := calls.Load(); n != 3 {
		t.Fatalf("%d snapshots; want 3", n)
	}
	if n := len(thumbRows(t, db, cam1)); n != 2 {
		t.Errorf("%d thumbnails of %s; want 2", n, cam1)
	}
}

// TestThumbs_FailedSnapshotSkipped: a failed, slow, oversized or non-JPEG
// snapshot writes no row and no file, and is not retried.
func TestThumbs_FailedSnapshotSkipped(t *testing.T) {
	for name, snap := range map[string]func() ([]byte, error){
		"error":   func() ([]byte, error) { return nil, errors.New("boom") },
		"large":   func() ([]byte, error) { return fakeJPEG(thumbMaxBytes + 1), nil },
		"notjpeg": func() ([]byte, error) { return []byte("<html>"), nil },
	} {
		t.Run(name, func(t *testing.T) {
			m, db, calls, _ := thumbManager(t, snap)
			m.SegmentStarted(t.Context(), cam1)
			m.thWG.Wait()
			if calls.Load() != 1 || len(thumbRows(t, db, cam1)) != 0 {
				t.Fatalf("%d calls, rows %v", calls.Load(), thumbRows(t, db, cam1))
			}
			if files, _ := os.ReadDir(filepath.Join(m.d.ThumbsDir, cam1)); len(files) != 0 {
				t.Fatalf("files %v", files)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		m, db, _, _ := thumbManager(t, nil)
		m.d.Snapshot = func(ctx context.Context, _ string) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		start := time.Now()
		m.SegmentStarted(t.Context(), cam1)
		m.thWG.Wait()
		if d := time.Since(start); d < thumbTimeout || d > thumbTimeout+3*time.Second {
			t.Errorf("a hung snapshot took %v; want about %v", d, thumbTimeout)
		}
		if len(thumbRows(t, db, cam1)) != 0 {
			t.Error("a timed-out snapshot has a row")
		}
	})
}

// TestRetention_DeletesThumbnails: an evicted segment's thumbnails go,
// files and rows; a newer segment's stay.
func TestRetention_DeletesThumbnails(t *testing.T) {
	m, db, _, _ := thumbManager(t, nil)
	now := time.Now()
	var mono time.Duration
	fixedClock(m, &now, &mono)
	addCamera(t, db, cam1, catalog.ModeContinuous)
	putFile(t, m, db, cam1, "old", now, 8*24*time.Hour)
	putFile(t, m, db, cam1, "new", now, time.Hour)
	oldAt := now.Add(-8*24*time.Hour - time.Minute).UnixMilli()
	newAt := now.Add(-time.Hour - time.Minute).UnixMilli()
	var files []string
	for _, th := range []catalog.Thumbnail{{ID: "old", Cam: cam1, Path: cam1 + "/old.jpg", AtMs: oldAt}, {ID: "new", Cam: cam1, Path: cam1 + "/new.jpg", AtMs: newAt}} {
		abs := filepath.Join(m.d.ThumbsDir, filepath.FromSlash(th.Path))
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, fakeJPEG(10), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := db.PutThumbnail(t.Context(), th); err != nil {
			t.Fatal(err)
		}
		files = append(files, abs)
	}
	m.RunRetention(t.Context())
	if exists(files[0]) || !exists(files[1]) {
		t.Fatalf("old thumbnail there: %v, new there: %v; want false, true", exists(files[0]), exists(files[1]))
	}
	if rows := thumbRows(t, db, cam1); len(rows) != 1 || rows[0].ID != "new" {
		t.Fatalf("thumbnail rows %v; want [new]", rows)
	}
}

// TestThumbs_NoURLInLogs: a failed snapshot's error, which may hold the
// camera's snapshot URL and login, is not logged.
func TestThumbs_NoURLInLogs(t *testing.T) {
	const secret = "http://admin:SENTINEL-pass@192.0.2.7/onvif/snapshot" //nolint:gosec // G101: a sentinel
	m, _, _, _ := thumbManager(t, func() ([]byte, error) { return nil, errors.New("get " + secret + ": refused") })
	var buf bytes.Buffer
	var mu sync.Mutex
	m.d.Log = slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m.SegmentStarted(t.Context(), cam1)
	m.thWG.Wait()
	mu.Lock()
	defer mu.Unlock()
	out := buf.String()
	if !strings.Contains(out, "thumbnail skipped") {
		t.Fatalf("no debug line for the skipped thumbnail: %q", out)
	}
	for _, s := range []string{"SENTINEL", "192.0.2.7", "admin", "/onvif/"} {
		if strings.Contains(out, s) {
			t.Errorf("the log holds %q: %s", s, out)
		}
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
