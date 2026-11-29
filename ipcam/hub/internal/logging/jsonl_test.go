package logging

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	slices.Sort(out)
	return out
}

func TestLogger_RotatesBySizeAndDay(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 29, 23, 0, 0, 0, time.UTC)
	log, closer, err := New(dir, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 4096)
	for range (maxFileBytes / 4096) + 10 { // past 20 MB
		log.Info("fill", slog.String("pad", big))
	}
	if got, want := names(t, dir), []string{"hub-20261129.1.jsonl", "hub-20261129.jsonl"}; !slices.Equal(got, want) {
		t.Fatalf("after 20 MB: %v; want %v", got, want)
	}
	if fi, err := os.Stat(filepath.Join(dir, "hub-20261129.jsonl")); err != nil || fi.Size() > maxFileBytes {
		t.Fatalf("the first file: %v, %v; want at most 20 MB", fi.Size(), err)
	}
	now = now.Add(2 * time.Hour) // past midnight, UTC
	log.Info("next day")
	if got := names(t, dir); !slices.Contains(got, "hub-20261130.jsonl") {
		t.Fatalf("after midnight: %v; want hub-20261130.jsonl", got)
	}
	_ = closer.Close()

	// A small limit: many rotations keep ten files, the newest.
	w, err := newWriter(dir, func() time.Time { return now }, 100)
	if err != nil {
		t.Fatal(err)
	}
	for range 30 {
		if _, err := w.Write([]byte(strings.Repeat("y", 80) + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Close()
	got := names(t, dir)
	if len(got) != maxFiles || !slices.Contains(got, "hub-20261130.29.jsonl") || slices.Contains(got, "hub-20261129.jsonl") {
		t.Fatalf("after 30 rotations: %v; want the 10 newest", got)
	}
}

func TestLogger_Redacts(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	log, closer, err := New(dir, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	log.Info("camera added rtsp://admin:hunter2@10.0.0.9/stream",
		slog.String("password", "x-secret-x"),
		slog.String("Refresh_Token", "tok-123"),
		slog.String("rtsp", "rtsp://u:p@cam/"),
		slog.Any("error", errors.New("dial rtsp://bob:pw@cam: refused")),
		slog.Group("cam", slog.String("Authorization", "Bearer abc")),
		slog.String("raw", "rtsp://admin:p@ss#1@cam/live"),
		slog.Any("camera", struct { //nolint:gosec // G101: fake credentials that must not reach the log
			URL      string
			Password string
			Nested   map[string]string
		}{URL: "rtsp://a:b9@c/", Password: "pw-struct", Nested: map[string]string{"Authorization": "Bearer zzz"}}),
	)
	_ = closer.Close()
	b, err := os.ReadFile(filepath.Join(dir, "hub-20261129.jsonl")) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"x-secret-x", "tok-123", "u:p", "hunter2", "admin:", "bob:pw", "Bearer abc", "ss#1", "a:b9", "pw-struct", "Bearer zzz"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("the log holds %q: %s", leak, b)
		}
	}
	if !strings.Contains(string(b), "rtsp://redacted@cam/") || !strings.Contains(string(b), "rtsp://redacted@cam/live") {
		t.Errorf("the URL lost its host: %s", b)
	}
}

// TestLogger_UndeletableOldFileDoesNotStop: an old file that cannot be
// deleted (on Windows, one another program holds open) is skipped; the
// logger still opens, writes and keeps the rest pruned.
func TestLogger_UndeletableOldFileDoesNotStop(t *testing.T) {
	dir := t.TempDir()
	for i := range maxFiles + 2 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("hub-202011%02d.jsonl", i+1)), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stuck := filepath.Join(dir, "hub-20201101.jsonl")
	remove = func(name string) error {
		if name == stuck {
			return errors.New("in use")
		}
		return os.Remove(name)
	}
	t.Cleanup(func() { remove = os.Remove })
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	log, closer, err := New(dir, func() time.Time { return now })
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	log.Info("still logging")
	_ = closer.Close()
	got := names(t, dir)
	if len(got) != maxFiles || !slices.Contains(got, "hub-20201101.jsonl") || !slices.Contains(got, "hub-20261129.jsonl") {
		t.Fatalf("files = %v; want ten: the stuck one, today's and the newest others", got)
	}
}
