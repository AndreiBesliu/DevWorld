package recording

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// The thumbnails' limits (T18, §8.5 step 1).
const (
	// thumbEvery is the shortest time between two of a camera's thumbnails.
	thumbEvery = 30 * time.Second
	// thumbTimeout is how long a snapshot may take; a slower one is skipped.
	thumbTimeout = 5 * time.Second
	// thumbMaxBytes is the largest JPEG kept, so that GetThumbnail fits on
	// the rpc channel.
	thumbMaxBytes = 512 << 10
)

// jpegMagic starts every JPEG file (SOI and the next marker's 0xFF).
var jpegMagic = []byte{0xFF, 0xD8, 0xFF}

// SegmentStarted tells the manager that cam's main stream started a segment
// (the recorder's FirstPart): it takes a thumbnail.
func (m *Manager) SegmentStarted(ctx context.Context, cam string) {
	m.thumb(ctx, cam, "segment")
}

// thumb takes a thumbnail of cam in the background, unless thumbnails are
// off or cam had one less than thumbEvery ago. why goes in the debug line
// of a skipped one.
func (m *Manager) thumb(ctx context.Context, cam, why string) {
	if m.d.Snapshot == nil || m.d.ThumbsDir == "" {
		return
	}
	now := m.d.Monotonic()
	m.thMu.Lock()
	if last, ok := m.lastThumb[cam]; ok && now-last < thumbEvery {
		m.thMu.Unlock()
		return
	}
	m.lastThumb[cam] = now
	m.thMu.Unlock()
	m.thWG.Go(func() {
		if err := m.takeThumb(ctx, cam); err != nil {
			// The error may hold the camera's snapshot URL: its kind only.
			m.d.Log.Debug("thumbnail skipped", slog.String("camera_id", cam), slog.String("at", why), slog.String("reason", thumbReason(err)))
		}
	})
}

// errThumbNotJPEG and errThumbTooLarge are snapshots that are not kept.
var (
	errThumbNotJPEG  = errors.New("not a JPEG")
	errThumbTooLarge = errors.New("larger than 512 KiB")
	errThumbSnapshot = errors.New("snapshot failed")
)

// thumbReason is err's kind, with no detail of the camera.
func thumbReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, errThumbNotJPEG), errors.Is(err, errThumbTooLarge), errors.Is(err, errThumbSnapshot):
		return err.Error()
	}
	return "write failed"
}

// takeThumb takes, writes and catalogs one thumbnail of cam: the file goes
// through <id>.jpg.tmp, fsynced and renamed, then its row is written.
func (m *Manager) takeThumb(ctx context.Context, cam string) error {
	at := m.d.Now()
	sctx, cancel := context.WithTimeout(ctx, thumbTimeout)
	jpeg, err := m.d.Snapshot(sctx, cam)
	cancel()
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(sctx.Err(), context.DeadlineExceeded):
		return context.DeadlineExceeded
	case err != nil:
		return errThumbSnapshot
	case len(jpeg) > thumbMaxBytes:
		return errThumbTooLarge
	case !bytes.HasPrefix(jpeg, jpegMagic):
		return errThumbNotJPEG
	}
	id := m.d.NewID()
	rel := path.Join(cam, id+".jpg")
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return fmt.Errorf("thumbnail path %q", rel)
	}
	dir := filepath.Join(m.d.ThumbsDir, cam)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	abs := filepath.Join(m.d.ThumbsDir, filepath.FromSlash(rel))
	if err := writeSynced(abs, jpeg); err != nil {
		return err
	}
	if err := m.d.Catalog.PutThumbnail(ctx, catalog.Thumbnail{ID: id, Cam: cam, Path: rel, AtMs: at.UnixMilli(), Bytes: int64(len(jpeg))}); err != nil {
		_ = os.Remove(abs)
		return err
	}
	return nil
}

// writeSynced writes b to p through p.tmp, fsynced, renamed, and the
// directory fsynced.
func writeSynced(p string, b []byte) error {
	tmp := p + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: under thumbs/
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, p)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(p))
}

// syncDir fsyncs dir, so that a file renamed into it keeps its name after a
// power cut. Windows has no directory fsync: NTFS journals the entries.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir) //nolint:gosec // G304: under the data folder
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// deleteThumbs deletes cam's thumbnails in [fromMs, toMs), rows then
// files: a file without a row is only disk, a row without a file a broken
// thumbnail.
func (m *Manager) deleteThumbs(ctx context.Context, cam string, fromMs, toMs int64) {
	if m.d.ThumbsDir == "" {
		return
	}
	paths, err := m.d.Catalog.DeleteThumbnails(ctx, cam, fromMs, toMs)
	if err != nil {
		m.d.Log.Warn("delete thumbnails", slog.String("camera_id", cam), slog.String("error", err.Error()))
		return
	}
	for _, p := range paths {
		if !filepath.IsLocal(filepath.FromSlash(p)) {
			continue
		}
		if err := os.Remove(filepath.Join(m.d.ThumbsDir, filepath.FromSlash(p))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			m.d.Log.Warn("delete thumbnail", slog.String("camera_id", cam), slog.String("error", err.Error()))
		}
	}
}
