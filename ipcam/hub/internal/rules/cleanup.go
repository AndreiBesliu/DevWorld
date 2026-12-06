package rules

import "github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"

// WhenFull is what the local disk does when it is full (§9.8 step 6).
type WhenFull int

// The policies. The zero value is the default, DeleteOldest.
const (
	// DeleteOldest lets the emergency cleanup delete the oldest recordings.
	DeleteOldest WhenFull = iota
	// PauseKeepLocal stops recording, with a disk_full gap and an alert.
	PauseKeepLocal
)

const (
	gib = int64(1) << 30
	// MinFreeAfterCleanup is the free space below which recording stops
	// even after a cleanup (§13.8).
	MinFreeAfterCleanup = 1 * gib
	// ResumeFreeAfterCleanup is the free space, after a cleanup, at which a
	// disk_full stop of DeleteOldest ends: the newest hour that the cleanup
	// keeps moves on only while recording runs.
	ResumeFreeAfterCleanup = 2 * MinFreeAfterCleanup
)

// CleanupStart is the free space below which the emergency cleanup starts:
// max(5 %, 10 GiB) of a disk of total bytes.
func CleanupStart(total int64) int64 { return max(total/20, 10*gib) }

// CleanupStop is the free space above which it stops: max(8 %, 15 GiB).
func CleanupStop(total int64) int64 { return max(total*2/25, 15*gib) }

// Step is what the emergency cleanup does now.
type Step struct {
	// Active: the cleanup runs (it started and has not reached
	// CleanupStop).
	Active bool
	// Delete are segment ids, in order: the oldest continuous segments,
	// then the oldest event segments (§9.8 step 6 (3) and (4)).
	Delete []string
	// Stop: recording stops with a disk_full gap, for PauseKeepLocal or
	// when less than MinFreeAfterCleanup would stay free.
	Stop bool
	// FreeAfter is the free space once Delete is gone.
	FreeAfter int64
}

// Cleanup is the emergency cleanup of the local disk (§9.8 step 6) with
// free of total bytes free; active is whether it ran at the last check.
// The local disk is the only destination in Phase 1, so steps (1) and (2)
// have nothing to delete. It deletes no more than needed to reach
// CleanupStop, and never a segment within its stream's newest hour.
func Cleanup(segs []catalog.Segment, whenFull WhenFull, free, total int64, active bool) Step {
	switch {
	case active && free > CleanupStop(total):
		return Step{FreeAfter: free}
	case !active && free >= CleanupStart(total):
		return Step{FreeAfter: free}
	}
	if whenFull == PauseKeepLocal {
		return Step{Active: true, Stop: true, FreeAfter: free}
	}
	newest := newestEnds(segs)
	var cont, events []catalog.Segment
	for _, s := range segs {
		if s.State != catalog.StateComplete || inLastHour(s, newest) {
			continue
		}
		if s.HasEvent {
			events = append(events, s)
		} else {
			cont = append(cont, s)
		}
	}
	bytes := map[string]int64{}
	for _, s := range segs {
		bytes[s.ID] = s.Bytes
	}
	step := Step{Active: true}
	target := CleanupStop(total)
	for _, id := range append(oldestFirst(cont), oldestFirst(events)...) {
		if free > target {
			break
		}
		step.Delete = append(step.Delete, id)
		free += bytes[id]
	}
	step.Stop, step.FreeAfter = free < MinFreeAfterCleanup, free
	return step
}
