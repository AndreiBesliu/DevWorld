package rules

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

var t0 = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// seg is a complete 5-min segment of cam ending ago before t0.
func seg(id, cam string, ago time.Duration) catalog.Segment {
	end := t0.Add(-ago).UnixMilli()
	return catalog.Segment{ID: id, Cam: cam, Profile: "main", Path: id, StartMs: end - 300_000, EndMs: end, Bytes: 1, State: catalog.StateComplete}
}

func TestRetention_Rules(t *testing.T) {
	day := 24 * time.Hour
	cams := map[string]catalog.CameraRecording{
		"cont": {CameraID: "cont", Mode: catalog.ModeContinuous},
		"mot":  {CameraID: "mot", Mode: catalog.ModeMotion},
	}
	ev := func(s catalog.Segment) catalog.Segment { s.HasEvent = true; return s }
	fb := func(s catalog.Segment) catalog.Segment { s.MotionFallback = true; return s }
	lost := func(s catalog.Segment) catalog.Segment { s.State = catalog.StateLost; return s }
	segs := []catalog.Segment{
		seg("cont-new", "cont", 0),
		seg("cont-6d", "cont", 6*day),
		seg("cont-8d", "cont", 8*day),
		ev(seg("cont-ev-8d", "cont", 8*day)),
		ev(seg("cont-ev-15d", "cont", 15*day)),
		lost(seg("cont-lost-30d", "cont", 30*day)),
		seg("mot-new", "mot", 0),
		seg("mot-30m", "mot", 30*time.Minute),
		seg("mot-2h", "mot", 2*time.Hour),
		ev(seg("mot-ev-2h", "mot", 2*time.Hour)),
		fb(seg("mot-fb-2h", "mot", 2*time.Hour)),
		fb(seg("mot-fb-8d", "mot", 8*day)),
		seg("gone-8d", "removed", 8*day),
		seg("gone-9d", "removed", 9*day),
	}
	// Enough unrelated new segments to keep the brake off.
	for i := range 20 {
		segs = append(segs, seg(fmt.Sprintf("pad-%02d", i), "pad", time.Duration(i)*time.Minute))
	}
	p := Retention(segs, cams, LocalRetention{}, t0)
	want := []string{"gone-9d", "cont-8d", "mot-fb-8d", "cont-ev-15d", "mot-2h"}
	slices.Sort(want)
	got := slices.Clone(p.Delete)
	slices.Sort(got)
	if !slices.Equal(got, want) || p.Stopped != StopNone {
		t.Fatalf("delete %v (%q); want %v", p.Delete, p.Stopped, want)
	}
	if p.Delete[0] != "cont-ev-15d" {
		t.Errorf("first %s; want the oldest, cont-ev-15d", p.Delete[0])
	}
	// The removed camera's newest segment is its last hour: gone-8d stays.
	p = Retention(segs, cams, LocalRetention{ContinuousDays: 30, EventsDays: 30}, t0)
	if !slices.Equal(p.Delete, []string{"mot-2h"}) {
		t.Fatalf("with 30 days: %v", p.Delete)
	}
}

func TestRetention_Brake(t *testing.T) {
	var segs []catalog.Segment
	for i := range 10 {
		segs = append(segs, seg(fmt.Sprint(i), "c", time.Duration(i)*24*time.Hour))
	}
	if p := Retention(segs, nil, LocalRetention{ContinuousDays: 3}, t0); p.Stopped != StopBrake || len(p.Delete) != 6 {
		t.Fatalf("over half: %d, %q", len(p.Delete), p.Stopped)
	}
	segs = segs[:0]
	for i := range 3000 {
		segs = append(segs, seg(fmt.Sprint(i), "c", time.Duration(i)*5*time.Minute))
	}
	// 1,001 segments older than 6,995 min of 3,000.
	cut := time.Duration(3000-1001-1) * 5 * time.Minute
	p := Retention(segs, nil, LocalRetention{ContinuousDays: 1}, t0.Add(-24*time.Hour+cut))
	if p.Stopped != StopBrake {
		t.Fatalf("%d deletions not braked", len(p.Delete))
	}
}

// randomCatalog is n random segments of 3 cameras over 40 days, with
// random event and fallback marks.
func randomCatalog(r *rand.Rand, n int) ([]catalog.Segment, map[string]catalog.CameraRecording) {
	modes := []string{catalog.ModeContinuous, catalog.ModeMotion, catalog.ModeOff}
	cams := map[string]catalog.CameraRecording{}
	for i := range 3 {
		id := fmt.Sprint("c", i)
		cams[id] = catalog.CameraRecording{CameraID: id, Mode: modes[r.IntN(3)]}
	}
	segs := make([]catalog.Segment, 0, n)
	for i := range n {
		s := seg(fmt.Sprint(i), fmt.Sprint("c", r.IntN(4)), time.Duration(r.Int64N(int64(40*24*time.Hour))))
		s.HasEvent = r.IntN(4) == 0
		s.MotionFallback = r.IntN(5) == 0
		segs = append(segs, s)
	}
	return segs, cams
}

// TestRetention_NeverLastHour: over 10,000 random catalogs, no pass deletes
// a segment that ends within its camera's newest hour.
func TestRetention_NeverLastHour(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a seeded property test
	for range 10000 {
		segs, cams := randomCatalog(r, 1+r.IntN(30))
		p := Retention(segs, cams, LocalRetention{ContinuousDays: 1 + r.IntN(30), EventsDays: 1 + r.IntN(30)}, t0)
		newest := newestEnds(segs)
		del := map[string]bool{}
		for _, id := range p.Delete {
			del[id] = true
		}
		for _, s := range segs {
			if del[s.ID] && s.EndMs > newest[streamOf(s)]-time.Hour.Milliseconds() {
				t.Fatalf("deleted %+v within its camera's last hour", s)
			}
		}
	}
}

// TestRetention_NeverEventWindow: over 10,000 random catalogs, no pass
// deletes a segment that overlaps an event before EventsDays.
func TestRetention_NeverEventWindow(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // a seeded property test
	for range 10000 {
		segs, cams := randomCatalog(r, 1+r.IntN(30))
		ret := LocalRetention{ContinuousDays: 1 + r.IntN(30), EventsDays: 1 + r.IntN(30)}
		p := Retention(segs, cams, ret, t0)
		byID := map[string]catalog.Segment{}
		for _, s := range segs {
			byID[s.ID] = s
		}
		for _, id := range p.Delete {
			s := byID[id]
			if s.HasEvent && t0.UnixMilli()-s.EndMs <= days(ret.EventsDays).Milliseconds() {
				t.Fatalf("deleted the event segment %+v before %d days", s, ret.EventsDays)
			}
		}
	}
}
