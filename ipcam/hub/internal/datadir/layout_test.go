package datadir

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEnsure_CreatesLayoutAndEmptiesTmp(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	l, err := Ensure(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"app/a", "app/b", "state/backup", "state/keys", "state/certs", "state/run",
		"rec", "clips", "thumbs", "exports", "tmp", "cache", "pairing", "logs"} {
		fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil || !fi.IsDir() {
			t.Fatalf("%s: %v", rel, err)
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
			t.Errorf("%s mode %v; want 0700", rel, fi.Mode().Perm())
		}
	}
	if l.Logs != filepath.Join(root, "logs") || l.Backup != filepath.Join(root, "state", "backup") {
		t.Fatalf("layout = %+v", l)
	}
	// A leftover in tmp/ goes at the next start; the rest stays.
	if err := os.MkdirAll(filepath.Join(l.Tmp, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(l.Tmp, "a.part"), filepath.Join(l.Tmp, "sub", "b"), filepath.Join(l.Rec, "keep.mp4")} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Ensure(root); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(l.Tmp); len(entries) != 0 {
		t.Fatalf("tmp/ holds %d entries; want none", len(entries))
	}
	if _, err := os.Stat(filepath.Join(l.Rec, "keep.mp4")); err != nil {
		t.Fatalf("rec/keep.mp4: %v", err)
	}
}

func TestEnsure_RootIsAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(filepath.Join(file, "data")); err == nil {
		t.Fatal("Ensure under a file succeeded")
	}
}
