package catalog

import (
	"slices"
	"testing"
)

func TestPartIndex_RoundTrip(t *testing.T) {
	in := []PartEntry{{Offset: 1200, DurationMs: 1000, Key: true}, {Offset: 140000, DurationMs: 1001}, {Offset: 290000, DurationMs: 999, Key: true}}
	b := EncodePartIndex(in)
	out, err := DecodePartIndex(b)
	if err != nil || !slices.Equal(in, out) {
		t.Fatalf("round trip %v → %v, %v", in, out, err)
	}
	if len(EncodePartIndex(make([]PartEntry, 300))) > 2048 {
		t.Error("300 parts take more than 2 KB")
	}
	if _, err := DecodePartIndex(b[:len(b)-1]); err == nil {
		t.Error("a truncated index decoded")
	}
	if _, err := DecodePartIndex([]byte{1, 1, 2}); err == nil {
		t.Error("a key flag of 2 decoded")
	}
}

func TestSegmentIndex_Stored(t *testing.T) {
	db := openTest(t)
	if err := db.PutSegment(t.Context(), Segment{Cam: "c1", Profile: "main", Path: "c1/main/a.mp4", StartMs: 1, EndMs: 2, Bytes: 3}); err != nil {
		t.Fatal(err)
	}
	idx := SegmentIndex{Codec: "h264", SHA256: make([]byte, 32), Parts: []PartEntry{{Offset: 10, DurationMs: 1000, Key: true}}}
	if err := db.SetSegmentIndex(t.Context(), "c1/main/a.mp4", idx); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetSegmentIndex(t.Context(), "c1/main/a.mp4")
	if err != nil || got.Codec != "h264" || len(got.SHA256) != 32 || !slices.Equal(got.Parts, idx.Parts) {
		t.Fatalf("index %+v, %v", got, err)
	}
	if err := db.SetSegmentIndex(t.Context(), "nope.mp4", idx); err == nil {
		t.Error("an unknown segment was indexed")
	}
}
