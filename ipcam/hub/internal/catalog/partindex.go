package catalog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
)

// PartEntry is one fMP4 part of a segment (§4.6 part_index): where its moof
// starts in the file, its duration and whether it holds a key frame.
type PartEntry struct {
	Offset     int64
	DurationMs uint32
	Key        bool
}

// EncodePartIndex packs entries as unsigned varints: per part, the delta of
// its offset from the previous part's, its duration in ms, and 1 or 0 for
// Key. A 5-min segment of 1-s parts takes about 1–2 KB.
func EncodePartIndex(entries []PartEntry) []byte {
	out := make([]byte, 0, len(entries)*6)
	var prev int64
	for _, e := range entries {
		out = binary.AppendUvarint(out, uint64(e.Offset-prev)) //nolint:gosec // offsets grow
		out = binary.AppendUvarint(out, uint64(e.DurationMs))
		key := uint64(0)
		if e.Key {
			key = 1
		}
		out = binary.AppendUvarint(out, key)
		prev = e.Offset
	}
	return out
}

// errPartIndex is a part_index that EncodePartIndex did not write.
var errPartIndex = errors.New("catalog: a malformed part_index")

// DecodePartIndex is EncodePartIndex's inverse.
func DecodePartIndex(b []byte) ([]PartEntry, error) {
	var out []PartEntry
	var off int64
	next := func() (uint64, error) {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return 0, errPartIndex
		}
		b = b[n:]
		return v, nil
	}
	for len(b) > 0 {
		delta, err := next()
		if err != nil {
			return nil, err
		}
		dur, err := next()
		if err != nil {
			return nil, err
		}
		key, err := next()
		if err != nil || dur > 1<<32-1 || key > 1 || delta > 1<<62 {
			return nil, errPartIndex
		}
		off += int64(delta) //nolint:gosec // bounded above
		out = append(out, PartEntry{Offset: off, DurationMs: uint32(dur), Key: key == 1})
	}
	return out, nil
}

// SegmentIndex is what the hub learns of a closed segment by reading it
// (§8.4 step 2).
type SegmentIndex struct {
	Codec  string // "h264" or "h265"
	SHA256 []byte
	Parts  []PartEntry
}

// SetSegmentIndex stores the index of the segment at path (relative to
// rec/, with "/").
func (db *DB) SetSegmentIndex(ctx context.Context, path string, idx SegmentIndex) error {
	res, err := db.sql.ExecContext(ctx, "UPDATE segments SET codec = ?, sha256 = ?, part_index = ? WHERE local_path = ?",
		idx.Codec, idx.SHA256, EncodePartIndex(idx.Parts), path)
	if err != nil {
		return fmt.Errorf("catalog: index %s: %w", path, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("catalog: index %s: no such segment", path)
	}
	return nil
}

// GetSegmentIndex reads the index of the segment at path; a segment not
// indexed yet has a zero SegmentIndex.
func (db *DB) GetSegmentIndex(ctx context.Context, path string) (SegmentIndex, error) {
	var idx SegmentIndex
	var parts []byte
	if err := db.sql.QueryRowContext(ctx, "SELECT codec, sha256, part_index FROM segments WHERE local_path = ?", path).
		Scan(&idx.Codec, &idx.SHA256, &parts); err != nil {
		return SegmentIndex{}, fmt.Errorf("catalog: index of %s: %w", path, err)
	}
	var err error
	idx.Parts, err = DecodePartIndex(parts)
	return idx, err
}
