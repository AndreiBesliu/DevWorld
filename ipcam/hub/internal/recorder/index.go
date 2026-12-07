package recorder

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// IndexSegment reads a closed segment in clear (§8.4 step 2): its video
// codec, its SHA-256 and, per part, the moof's offset, the part's
// duration and whether it holds a key frame. An encrypted segment is not
// indexed in Phase 1, which records in clear.
func IndexSegment(path string) (catalog.SegmentIndex, error) {
	if strings.HasSuffix(path, suffixAge) {
		return catalog.SegmentIndex{}, errors.New("recorder: an encrypted segment is not indexed")
	}
	f, err := os.Open(path) //nolint:gosec // a segment under rec/
	if err != nil {
		return catalog.SegmentIndex{}, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return catalog.SegmentIndex{}, err
	}
	var parts []catalog.PartEntry
	var video uint32
	var scale uint32
	rec, err := walkParts(f, st.Size(), nil)
	if err != nil {
		return catalog.SegmentIndex{}, fmt.Errorf("recorder: index: %w", err)
	}
	idx := catalog.SegmentIndex{}
	for id, entry := range rec.codecs {
		switch entry {
		case "avc1", "avc3":
			video, idx.Codec = id, "h264"
		case "hvc1", "hev1":
			video, idx.Codec = id, "h265"
		}
	}
	if video == 0 {
		return catalog.SegmentIndex{}, errors.New("recorder: index: no H.264 or H.265 track")
	}
	scale = rec.timescales[video]
	for _, p := range rec.parts {
		e := catalog.PartEntry{Offset: p.moof.off}
		for _, fr := range p.frags {
			if fr.trackID != video {
				continue
			}
			var ticks uint64
			for _, d := range fr.durations {
				ticks += uint64(d)
			}
			e.DurationMs = uint32(ticks * 1000 / uint64(scale)) //nolint:gosec // a part lasts seconds
			for _, s := range fr.sync {
				e.Key = e.Key || s
			}
		}
		parts = append(parts, e)
	}
	idx.Parts = parts
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return catalog.SegmentIndex{}, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return catalog.SegmentIndex{}, err
	}
	idx.SHA256 = h.Sum(nil)
	return idx, nil
}
