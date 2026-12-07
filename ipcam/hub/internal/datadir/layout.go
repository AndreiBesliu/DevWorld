// Package datadir is the hub's data folder, <data> (§4.9): the folders the
// hub keeps its state, recordings and logs in.
package datadir

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// Layout is the folders under Root.
type Layout struct {
	Root string
	// AppA and AppB are the A/B slots of the hub's own binaries (F1-08).
	AppA, AppB string
	// State holds the catalog, the hub id and the lock; Backup, Keys, Certs
	// and Run are under it.
	State, Backup, Keys, Certs, Run string
	Rec, Clips, Thumbs, Exports     string
	// Tmp is emptied at every start.
	Tmp, Cache, Pairing, Logs string
}

// New returns the layout under root without touching the disk.
func New(root string) Layout {
	j := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	return Layout{
		Root: root,
		AppA: j("app", "a"), AppB: j("app", "b"),
		State: j("state"), Backup: j("state", "backup"), Keys: j("state", "keys"), Certs: j("state", "certs"), Run: j("state", "run"),
		Rec: j("rec"), Clips: j("clips"), Thumbs: j("thumbs"), Exports: j("exports"),
		Tmp: j("tmp"), Cache: j("cache"), Pairing: j("pairing"), Logs: j("logs"),
	}
}

func (l Layout) all() []string {
	return []string{l.AppA, l.AppB, l.State, l.Backup, l.Keys, l.Certs, l.Run, l.Rec, l.Clips, l.Thumbs, l.Exports, l.Tmp, l.Cache, l.Pairing, l.Logs}
}

// Ensure creates every folder of the layout under root, mode 0700 on Unix
// (an existing one is set to 0700 too), and empties tmp/. The caller holds
// the hub lock, so no other hub uses tmp/ meanwhile. ACLs on Windows come
// with the service's install (F1-07).
func Ensure(root string) (Layout, error) {
	l := New(root)
	for _, dir := range l.all() {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Layout{}, fmt.Errorf("datadir: %w", err)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a folder needs x; 0700 is owner-only
				return Layout{}, fmt.Errorf("datadir: %w", err)
			}
		}
	}
	entries, err := os.ReadDir(l.Tmp)
	if err != nil {
		return Layout{}, fmt.Errorf("datadir: %w", err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(l.Tmp, e.Name())); err != nil {
			return Layout{}, fmt.Errorf("datadir: empty tmp: %w", err)
		}
	}
	return l, nil
}
