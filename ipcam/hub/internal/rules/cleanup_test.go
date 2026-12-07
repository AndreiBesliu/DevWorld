package rules

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

func TestCleanup_Thresholds(t *testing.T) {
	const total = 1000 * gib // 5 % = 50 GiB, 8 % = 80 GiB
	if CleanupStart(total) != 50*gib || CleanupStop(total) != 80*gib {
		t.Fatalf("thresholds %d %d", CleanupStart(total)/gib, CleanupStop(total)/gib)
	}
	if CleanupStart(128*gib) != 10*gib || CleanupStop(128*gib) != 15*gib {
		t.Fatal("a small disk's thresholds are not 10 and 15 GiB")
	}
	segs := []catalog.Segment{seg("a", "c", 48*time.Hour), seg("b", "c", 0)}
	for _, c := range []struct {
		free   int64
		active bool
		want   bool
	}{
		{60 * gib, false, false},
		{49 * gib, false, true},
		{60 * gib, true, true}, // still below the stop threshold
		{81 * gib, true, false},
	} {
		if got := Cleanup(segs, DeleteOldest, c.free, total, c.active); got.Active != c.want {
			t.Errorf("free %d GiB, active %v: active %v; want %v", c.free/gib, c.active, got.Active, c.want)
		}
	}
}

func TestCleanup_Order(t *testing.T) {
	const total = 100 * gib
	var segs []catalog.Segment
	for i, ago := range []int{50, 40, 30, 20} {
		s := seg(fmt.Sprint("c", i), "cam", time.Duration(ago)*time.Hour)
		s.Bytes = gib
		segs = append(segs, s)
	}
	for i, ago := range []int{60, 45} {
		s := seg(fmt.Sprint("e", i), "cam", time.Duration(ago)*time.Hour)
		s.Bytes, s.HasEvent = gib, true
		segs = append(segs, s)
	}
	segs = append(segs, seg("newest", "cam", 0))
	// 9.5 GiB free, over 15 GiB to reach: all four continuous, then both events.
	step := Cleanup(segs, DeleteOldest, 9*gib+gib/2, total, false)
	if want := []string{"c0", "c1", "c2", "c3", "e0", "e1"}; !slices.Equal(step.Delete, want) || step.Stop {
		t.Fatalf("delete %v stop %v; want %v", step.Delete, step.Stop, want)
	}
	// 13.5 GiB free: two continuous segments reach it.
	step = Cleanup(segs, DeleteOldest, 13*gib+gib/2, total, true)
	if want := []string{"c0", "c1"}; !slices.Equal(step.Delete, want) {
		t.Fatalf("delete %v; want %v", step.Delete, want)
	}
}

func TestCleanup_PauseKeepLocalStops(t *testing.T) {
	segs := []catalog.Segment{seg("a", "c", 48*time.Hour), seg("b", "c", 0)}
	step := Cleanup(segs, PauseKeepLocal, 1*gib, 100*gib, false)
	if !step.Active || !step.Stop || len(step.Delete) != 0 {
		t.Fatalf("step %+v; want a stop and no deletion", step)
	}
	// Nothing to delete and under 1 GiB free: recording stops too.
	step = Cleanup([]catalog.Segment{seg("b", "c", 0)}, DeleteOldest, gib/2, 100*gib, false)
	if !step.Stop {
		t.Fatalf("step %+v; want a stop", step)
	}
}

func TestCleanup_NeverLastHour(t *testing.T) {
	var segs []catalog.Segment
	for i := range 20 {
		s := seg(fmt.Sprint(i), "c", time.Duration(i)*5*time.Minute)
		s.Bytes = gib
		segs = append(segs, s)
	}
	step := Cleanup(segs, DeleteOldest, 0, 100*gib, true)
	for _, id := range step.Delete {
		var n int
		_, _ = fmt.Sscan(id, &n)
		if time.Duration(n)*5*time.Minute < time.Hour {
			t.Fatalf("deleted %s, within the newest hour", id)
		}
	}
	if len(step.Delete) != 8 {
		t.Fatalf("deleted %v; want the 8 segments older than the newest hour", step.Delete)
	}
}
