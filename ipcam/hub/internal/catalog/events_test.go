package catalog

import (
	"testing"
)

// TestEvents_StartMotionMerges: motion within the post-roll of the last
// event opens it again; later motion is a new event.
func TestEvents_StartMotionMerges(t *testing.T) {
	db := openTest(t)
	ctx := t.Context()
	id, err := db.StartMotion(ctx, "c1", 1000, 1000, 20000, "e1")
	if err != nil || id != "e1" {
		t.Fatalf("first: %s %v", id, err)
	}
	if id, _ = db.StartMotion(ctx, "c1", 2000, 2000, 20000, "x"); id != "e1" {
		t.Fatalf("motion while open: %s", id)
	}
	if err := db.EndMotion(ctx, "c1", 5000); err != nil {
		t.Fatal(err)
	}
	if id, _ = db.StartMotion(ctx, "c1", 20000, 20000, 20000, "e2"); id != "e1" {
		t.Fatalf("motion within the post-roll: %s", id)
	}
	if err := db.EndMotion(ctx, "c1", 30000); err != nil {
		t.Fatal(err)
	}
	if id, _ = db.StartMotion(ctx, "c1", 60000, 60000, 20000, "e3"); id != "e3" {
		t.Fatalf("motion after the post-roll: %s", id)
	}
	evs, err := db.Events(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].StartMs != 1000 || evs[0].EndMs != 30000 || evs[1].ID != "e3" || evs[1].EndMs != 0 {
		t.Fatalf("events %+v", evs)
	}
	// A start of the hub ends what a stop left open, and nothing else.
	if err := db.EndOpenMotion(ctx, 90000); err != nil {
		t.Fatal(err)
	}
	if evs, _ = db.Events(ctx, "c1"); evs[0].EndMs != 30000 || evs[1].EndMs != 90000 {
		t.Fatalf("after EndOpenMotion: %+v", evs)
	}
}

// TestEvents_MarkSegments: has_event goes to the segments within an event's
// pre-roll and post-roll; motion_fallback to those in a fallback span.
func TestEvents_MarkSegments(t *testing.T) {
	db := openTest(t)
	ctx := t.Context()
	for i, path := range []string{"a", "b", "c", "d"} {
		start := int64(i) * 100_000
		if err := db.PutSegment(ctx, Segment{Cam: "c1", Profile: "main", Path: path, StartMs: start, EndMs: start + 100_000, Bytes: 1, State: StateComplete}); err != nil {
			t.Fatal(err)
		}
	}
	// An event 215 s – 220 s with 10 s pre-roll and 20 s post-roll: only c.
	if _, err := db.StartMotion(ctx, "c1", 215_000, 215_000, 20_000, "e1"); err != nil {
		t.Fatal(err)
	}
	if err := db.EndMotion(ctx, "c1", 220_000); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkEventSegments(ctx, "c1", 10_000, 20_000, 0); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkFallback(ctx, "c1", 350_000, 0); err != nil {
		t.Fatal(err)
	}
	got := map[string][2]int{}
	rows, err := db.sql.QueryContext(ctx, "SELECT local_path, has_event, motion_fallback FROM segments")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p string
		var h, f int
		if err := rows.Scan(&p, &h, &f); err != nil {
			t.Fatal(err)
		}
		got[p] = [2]int{h, f}
	}
	want := map[string][2]int{"a": {0, 0}, "b": {0, 0}, "c": {1, 0}, "d": {0, 1}}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s: has_event, motion_fallback = %v; want %v", p, got[p], w)
		}
	}
}

// TestAlerts_RaiseOnce: an alert opens once until cleared.
func TestAlerts_RaiseOnce(t *testing.T) {
	db := openTest(t)
	ctx := t.Context()
	if ok, err := db.RaiseAlert(ctx, "a1", "events_lost", "c1", 1); !ok || err != nil {
		t.Fatalf("first raise: %v %v", ok, err)
	}
	if ok, _ := db.RaiseAlert(ctx, "a2", "events_lost", "c1", 2); ok {
		t.Fatal("raised twice")
	}
	if open, _ := db.OpenAlert(ctx, "events_lost", "c1"); !open {
		t.Fatal("not open")
	}
	if err := db.ClearAlert(ctx, "events_lost", "c1", 3); err != nil {
		t.Fatal(err)
	}
	if open, _ := db.OpenAlert(ctx, "events_lost", "c1"); open {
		t.Fatal("open after clear")
	}
}
