package logging

import (
	"errors"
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
	)
	_ = closer.Close()
	b, err := os.ReadFile(filepath.Join(dir, "hub-20261129.jsonl")) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"x-secret-x", "tok-123", "u:p", "hunter2", "admin:", "bob:pw", "Bearer abc"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("the log holds %q: %s", leak, b)
		}
	}
	if !strings.Contains(string(b), "rtsp://redacted@cam/") {
		t.Errorf("the URL lost its host: %s", b)
	}
}
