package recorder

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// TestIndexSegment: a closed segment gives its codec, its SHA-256 and a
// part index that matches its parts, with the key frames where they are.
func TestIndexSegment(t *testing.T) {
	f := makeFMP4(t, fmp4Spec{samples: 4, sizes: []int{400, 500, 600}, keyless: map[int]bool{1: true}})
	path := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(path, f.data, 0o600); err != nil {
		t.Fatal(err)
	}
	idx, err := IndexSegment(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(f.data)
	if idx.Codec != "h264" || !slices.Equal(idx.SHA256, sum[:]) {
		t.Fatalf("codec %q, sha %x", idx.Codec, idx.SHA256)
	}
	dur := uint32(4 * testSampleDuration * 1000 / testTimeScale)
	want := []catalog.PartEntry{{Offset: f.partStart[0], DurationMs: dur, Key: true}, {Offset: f.partStart[1], DurationMs: dur},
		{Offset: f.partStart[2], DurationMs: dur, Key: true}}
	if !slices.Equal(idx.Parts, want) {
		t.Fatalf("parts %+v; want %+v", idx.Parts, want)
	}
	if _, err := IndexSegment(path + ".age"); err == nil {
		t.Error("an encrypted segment was indexed")
	}
}
