// Package logging writes the hub's logs as JSON lines under <data>/logs
// (§4.9, §13): hub-YYYYMMDD.jsonl by UTC day, a new file past 20 MB
// (hub-YYYYMMDD.1.jsonl, .2, …), and at most ten files kept. Secrets never
// reach a file: an attribute whose key names a secret is written as
// "[redacted]", and the user info of every URL in a string becomes
// "redacted@".
package logging

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"
)

const (
	maxFileBytes = 20 << 20
	maxFiles     = 10
	redacted     = "[redacted]"
)

// secretKey matches the keys whose values are never written.
var secretKey = regexp.MustCompile(`(?i)password|passwd|secret|token|authorization|cookie|private_key|credential`)

// urlUserInfo matches the user info of a URL: rtsp://u:p@cam/ → rtsp://redacted@cam/.
var urlUserInfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/?#@\s]+@`)

// fileName matches the log files: the day, and the part number after the first.
var fileName = regexp.MustCompile(`^hub-([0-9]{8})(?:\.([0-9]+))?\.jsonl$`)

// RedactString returns s with the user info of every URL in it replaced.
func RedactString(s string) string { return urlUserInfo.ReplaceAllString(s, "${1}redacted@") }

// Redact is a slog ReplaceAttr that hides secrets: the value of a key that
// names one, and the user info of URLs in strings and errors.
func Redact(_ []string, a slog.Attr) slog.Attr {
	if secretKey.MatchString(a.Key) && a.Value.Kind() != slog.KindGroup {
		return slog.String(a.Key, redacted)
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, RedactString(a.Value.String()))
	case slog.KindAny:
		switch v := a.Value.Any().(type) {
		case error:
			return slog.String(a.Key, RedactString(v.Error()))
		case fmt.Stringer:
			return slog.String(a.Key, RedactString(v.String()))
		}
	}
	return a
}

// NewJSONHandler is a JSON handler on w with Redact.
func NewJSONHandler(w io.Writer, level slog.Leveler) slog.Handler {
	return slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: Redact})
}

// New returns a logger that writes to dir, and the closer of its file. now
// gives the day of each line's file.
func New(dir string, now func() time.Time) (*slog.Logger, io.Closer, error) {
	w, err := newWriter(dir, now, maxFileBytes)
	if err != nil {
		return nil, nil, err
	}
	return slog.New(NewJSONHandler(w, slog.LevelInfo)), w, nil
}

// writer is the rotating file. slog's JSON handler writes each line with
// one Write, so a line never spans two files.
type writer struct {
	dir   string
	now   func() time.Time
	limit int64

	mu   sync.Mutex
	f    *os.File
	day  string
	part int
	size int64
}

func newWriter(dir string, now func() time.Time, limit int64) (*writer, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("logging: %w", err)
	}
	w := &writer{dir: dir, now: now, limit: limit}
	// Continue today's newest file.
	day := now().UTC().Format("20060102")
	files, err := w.files()
	if err != nil {
		return nil, err
	}
	part := 0
	for _, f := range files {
		if f.day == day && f.part > part {
			part = f.part
		}
	}
	if err := w.open(day, part); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return 0, errors.New("logging: closed")
	}
	day := w.now().UTC().Format("20060102")
	switch {
	case day != w.day:
		if err := w.open(day, 0); err != nil {
			return 0, err
		}
	case w.size > 0 && w.size+int64(len(p)) > w.limit:
		if err := w.open(day, w.part+1); err != nil {
			return 0, err
		}
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// Close closes the current file.
func (w *writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

func name(day string, part int) string {
	if part == 0 {
		return "hub-" + day + ".jsonl"
	}
	return "hub-" + day + "." + strconv.Itoa(part) + ".jsonl"
}

// open makes day's part the current file, appending to it, then deletes the
// oldest files beyond maxFiles.
func (w *writer) open(day string, part int) error {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	path := filepath.Join(w.dir, name(day, part))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // G304: under the hub's logs folder
	if err != nil {
		return fmt.Errorf("logging: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("logging: %w", err)
	}
	w.f, w.day, w.part, w.size = f, day, part, fi.Size()
	return w.prune()
}

type logFile struct {
	name string
	day  string
	part int
}

// files returns the log files in dir, oldest first.
func (w *writer) files() ([]logFile, error) {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return nil, fmt.Errorf("logging: %w", err)
	}
	var out []logFile
	for _, e := range entries {
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		part := 0
		if m[2] != "" {
			part, _ = strconv.Atoi(m[2])
		}
		out = append(out, logFile{name: e.Name(), day: m[1], part: part})
	}
	slices.SortFunc(out, func(a, b logFile) int {
		if a.day != b.day {
			if a.day < b.day {
				return -1
			}
			return 1
		}
		return a.part - b.part
	})
	return out, nil
}

func (w *writer) prune() error {
	files, err := w.files()
	if err != nil {
		return err
	}
	for len(files) > maxFiles {
		if err := os.Remove(filepath.Join(w.dir, files[0].name)); err != nil {
			return fmt.Errorf("logging: delete an old log: %w", err)
		}
		files = files[1:]
	}
	return nil
}
