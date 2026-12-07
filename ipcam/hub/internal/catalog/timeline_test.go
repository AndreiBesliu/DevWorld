package catalog

import (
	"slices"
	"testing"
)

func mustSeg(t *testing.T, db *DB, s Segment) string {
	t.Helper()
	if s.Profile == "" {
		s.Profile = "main"
	}
	if err := db.PutSegment(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := db.sql.QueryRowContext(t.Context(), "SELECT id FROM segments WHERE local_path = ?", s.Path).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestTimeline_SpansGapsEvents: the timeline holds the complete main
// segments, a closed gap, an open gap reaching the range's end, an evicted
// segment as a 'deleted' gap, the events (an open one too) and the
// thumbnails; another camera's and the sub stream's rows are not in it.
// The open segment is not a catalog row: playback adds it from its .part
// file.
func TestTimeline_SpansGapsEvents(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	mustSeg(t, db, Segment{Cam: "c1", Path: "c1/main/a.mp4", StartMs: 0, EndMs: 1000, Bytes: 1})
	ev := mustSeg(t, db, Segment{Cam: "c1", Path: "c1/main/b.mp4", StartMs: 1000, EndMs: 2000, Bytes: 1})
	mustSeg(t, db, Segment{Cam: "c1", Path: "c1/main/c.mp4", StartMs: 2000, EndMs: 3000, Bytes: 1})
	mustSeg(t, db, Segment{Cam: "c1", Path: "c1/main/d.mp4", StartMs: 4000, EndMs: 5000, Bytes: 1})
	mustSeg(t, db, Segment{Cam: "c1", Profile: "sub", Path: "c1/sub/a.mp4", StartMs: 0, EndMs: 1000, Bytes: 1})
	mustSeg(t, db, Segment{Cam: "c2", Path: "c2/main/a.mp4", StartMs: 0, EndMs: 1000, Bytes: 1})
	if err := db.SetSegmentIndex(ctx, "c1/main/a.mp4", SegmentIndex{Codec: "h265"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EvictSegments(ctx, []string{ev}); err != nil {
		t.Fatal(err)
	}
	for _, g := range []Gap{
		{Cam: "c1", Profile: "main", StartMs: 3000, EndMs: 4000, Reason: GapCameraOffline},
		{Cam: "c1", Profile: "main", StartMs: 5000, Reason: GapHubStopped},
		{Cam: "c1", Profile: "sub", StartMs: 3000, EndMs: 4000, Reason: GapCameraOffline},
	} {
		if err := db.PutGap(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.StartMotion(ctx, "c1", 500, 500, 0, "e1"); err != nil {
		t.Fatal(err)
	}
	if err := db.EndMotion(ctx, "c1", 700); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartMotion(ctx, "c1", 4500, 4500, 0, "e2"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartMotion(ctx, "c2", 100, 100, 0, "e3"); err != nil {
		t.Fatal(err)
	}
	for _, th := range []Thumbnail{{ID: "t1", Cam: "c1", Path: "t1.jpg", AtMs: 0}, {ID: "t2", Cam: "c2", Path: "t2.jpg", AtMs: 0}} {
		if err := db.PutThumbnail(ctx, th); err != nil {
			t.Fatal(err)
		}
	}

	tl, err := db.Timeline(ctx, "c1", 0, 6000)
	if err != nil {
		t.Fatal(err)
	}
	var spans []string
	for _, s := range tl.Spans {
		spans = append(spans, s.Path)
	}
	if want := []string{"c1/main/a.mp4", "c1/main/c.mp4", "c1/main/d.mp4"}; !slices.Equal(spans, want) {
		t.Errorf("spans %v; want %v", spans, want)
	}
	if len(tl.Spans) > 0 && tl.Spans[0].Codec != "h265" {
		t.Errorf("span codec %q; want h265", tl.Spans[0].Codec)
	}
	wantGaps := []Gap{
		{Cam: "c1", Profile: "main", StartMs: 1000, EndMs: 2000, Reason: GapDeleted},
		{Cam: "c1", Profile: "main", StartMs: 3000, EndMs: 4000, Reason: GapCameraOffline},
		{Cam: "c1", Profile: "main", StartMs: 5000, EndMs: 6000, Reason: GapHubStopped},
	}
	if len(tl.Gaps) != len(wantGaps) {
		t.Fatalf("gaps %+v; want %+v", tl.Gaps, wantGaps)
	}
	for i := range wantGaps {
		if tl.Gaps[i] != wantGaps[i] {
			t.Errorf("gap %d %+v; want %+v", i, tl.Gaps[i], wantGaps[i])
		}
	}
	if len(tl.Events) != 2 || tl.Events[0].ID != "e1" || tl.Events[1].ID != "e2" || tl.Events[1].EndMs != 0 {
		t.Errorf("events %+v; want e1 and the open e2", tl.Events)
	}
	if len(tl.Thumbs) != 1 || tl.Thumbs[0].ID != "t1" {
		t.Errorf("thumbs %+v; want t1", tl.Thumbs)
	}
}

// TestTimeline_Bounds: segments and gaps that start before the range or end
// after it are clipped, not dropped; those that only touch it are left out.
func TestTimeline_Bounds(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	mustSeg(t, db, Segment{Cam: "c1", Path: "a", StartMs: 0, EndMs: 1000, Bytes: 1})
	mustSeg(t, db, Segment{Cam: "c1", Path: "b", StartMs: 1000, EndMs: 2000, Bytes: 1})
	mustSeg(t, db, Segment{Cam: "c1", Path: "c", StartMs: 2000, EndMs: 3000, Bytes: 1})
	if err := db.PutGap(ctx, Gap{Cam: "c1", Profile: "main", StartMs: 900, EndMs: 1100, Reason: GapRestart}); err != nil {
		t.Fatal(err)
	}
	tl, err := db.Timeline(ctx, "c1", 500, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.Spans) != 2 {
		t.Fatalf("spans %+v; want a and b", tl.Spans)
	}
	if s := tl.Spans[0]; s.StartMs != 500 || s.EndMs != 1000 || s.SegStartMs != 0 {
		t.Errorf("first span %+v; want [500, 1000) of a segment from 0", s)
	}
	if s := tl.Spans[1]; s.StartMs != 1000 || s.EndMs != 2000 {
		t.Errorf("second span %+v; want [1000, 2000)", s)
	}
	tl, err = db.Timeline(ctx, "c1", 1000, 1050)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.Gaps) != 1 || tl.Gaps[0].StartMs != 1000 || tl.Gaps[0].EndMs != 1050 {
		t.Errorf("gaps %+v; want [1000, 1050)", tl.Gaps)
	}
	if tl, err := db.Timeline(ctx, "c1", 10, 10); err != nil || len(tl.Spans) != 0 {
		t.Errorf("an empty range: %+v, %v", tl, err)
	}
}

// TestEvict_MergesDeletedGaps: segments evicted one by one make one
// 'deleted' gap; one further away makes another.
func TestEvict_MergesDeletedGaps(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	var ids []string
	for i, p := range []string{"a", "b", "c"} {
		ids = append(ids, mustSeg(t, db, Segment{Cam: "c1", Path: p, StartMs: int64(i) * 1000, EndMs: int64(i+1)*1000 - 500, Bytes: 1}))
	}
	far := mustSeg(t, db, Segment{Cam: "c1", Path: "far", StartMs: 100_000, EndMs: 101_000, Bytes: 1})
	for _, id := range append(ids, far) {
		if _, err := db.EvictSegments(ctx, []string{id}); err != nil {
			t.Fatal(err)
		}
	}
	gaps, err := db.Gaps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 2 || gaps[0].StartMs != 0 || gaps[0].EndMs != 2500 || gaps[1].StartMs != 100_000 || gaps[1].Reason != GapDeleted {
		t.Errorf("gaps %+v; want [0, 2500) and [100000, 101000) deleted", gaps)
	}
}

// TestEventsBetween_Pages: events come newest first, by camera or all.
func TestEventsBetween_Pages(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	for i, c := range []string{"c1", "c2", "c1"} {
		at := int64(i+1) * 1000
		if _, err := db.StartMotion(ctx, c, at, at, 0, "e"+string(rune('1'+i))); err != nil {
			t.Fatal(err)
		}
		if err := db.EndMotion(ctx, c, at+100); err != nil {
			t.Fatal(err)
		}
	}
	all, err := db.EventsBetween(ctx, "", 0, 10_000, 0, 10)
	if err != nil || len(all) != 3 || all[0].ID != "e3" || all[2].ID != "e1" {
		t.Fatalf("all events %+v, %v; want e3, e2, e1", all, err)
	}
	page, err := db.EventsBetween(ctx, "c1", 0, 10_000, 1, 1)
	if err != nil || len(page) != 1 || page[0].ID != "e1" {
		t.Errorf("c1's second page %+v, %v; want e1", page, err)
	}
	if e, err := db.EventByID(ctx, "e2"); err != nil || e.Cam != "c2" {
		t.Errorf("EventByID(e2) = %+v, %v", e, err)
	}
	if _, err := db.EventByID(ctx, "nope"); err == nil {
		t.Error("EventByID(nope) found one")
	}
}

// TestThumbnails_NearestAndDelete: the nearest thumbnail within the limit,
// on either side; none further; deletion returns the paths.
func TestThumbnails_NearestAndDelete(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	for _, th := range []Thumbnail{
		{ID: "a", Cam: "c1", Path: "a.jpg", AtMs: 1000, Bytes: 10},
		{ID: "b", Cam: "c1", Path: "b.jpg", AtMs: 5000, Bytes: 10},
		{ID: "x", Cam: "c2", Path: "x.jpg", AtMs: 3000, Bytes: 10},
	} {
		if err := db.PutThumbnail(ctx, th); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		at, within int64
		want       string
	}{{2000, 10_000, "a"}, {4000, 10_000, "b"}, {3000, 500, ""}, {5000, 0, "b"}, {9000, 1000, ""}} {
		th, ok, err := db.NearestThumbnail(ctx, "c1", tc.at, tc.within)
		if err != nil {
			t.Fatal(err)
		}
		if got := map[bool]string{true: th.ID}[ok]; got != tc.want {
			t.Errorf("nearest to %d within %d = %q; want %q", tc.at, tc.within, got, tc.want)
		}
	}
	if at, err := db.LastThumbnailAt(ctx, "c1"); err != nil || at != 5000 {
		t.Errorf("LastThumbnailAt = %d, %v; want 5000", at, err)
	}
	if at, err := db.LastThumbnailAt(ctx, "c3"); err != nil || at != 0 {
		t.Errorf("LastThumbnailAt(c3) = %d, %v; want 0", at, err)
	}
	paths, err := db.DeleteThumbnails(ctx, "c1", 0, 5000)
	if err != nil || !slices.Equal(paths, []string{"a.jpg"}) {
		t.Errorf("DeleteThumbnails = %v, %v; want [a.jpg]", paths, err)
	}
	if _, ok, _ := db.NearestThumbnail(ctx, "c1", 1000, 0); ok {
		t.Error("a deleted thumbnail is still found")
	}
}

// TestExports_PutUpdateList: an export is inserted, then updated by its
// id; its device and creation time stay.
func TestExports_PutUpdateList(t *testing.T) {
	ctx := t.Context()
	db := openTest(t)
	e := Export{ID: "x1", Cam: "c1", Path: "x1.mp4", State: ExportQueued, DeviceID: "d1", FromMs: 1, ToMs: 2, CreatedMs: 10}
	if err := db.PutExport(ctx, e); err != nil {
		t.Fatal(err)
	}
	e.State, e.Bytes, e.SHA256, e.FinishedMs, e.DeviceID, e.CreatedMs = ExportDone, 99, []byte{1, 2}, 20, "other", 11
	if err := db.PutExport(ctx, e); err != nil {
		t.Fatal(err)
	}
	got, err := db.ExportByID(ctx, "x1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != ExportDone || got.Bytes != 99 || got.FinishedMs != 20 || got.DeviceID != "d1" || got.CreatedMs != 10 || len(got.SHA256) != 2 {
		t.Errorf("export %+v", got)
	}
	if err := db.PutExport(ctx, Export{ID: "x2", Cam: "c1", Path: "x2.mp4", State: "weird"}); err == nil {
		t.Error("an export with an unknown state was stored")
	}
	if list, err := db.Exports(ctx); err != nil || len(list) != 1 {
		t.Errorf("Exports = %+v, %v", list, err)
	}
	if err := db.PutExport(ctx, Export{ID: "x3", Cam: "c1", Path: "x3.mp4", State: ExportRunning, CreatedMs: 12}); err != nil {
		t.Fatal(err)
	}
	for before, want := range map[int64]int{20: 0, 21: 1} {
		if list, err := db.ExpiredExports(ctx, before); err != nil || len(list) != want {
			t.Errorf("ExpiredExports(%d) = %+v, %v; want %d", before, list, err, want)
		}
	}
	if err := db.DeleteExport(ctx, "x1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExportByID(ctx, "x1"); err != ErrNoExport { //nolint:errorlint // returned as is
		t.Errorf("ExportByID after delete: %v; want ErrNoExport", err)
	}
}
