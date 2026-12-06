package rules

import (
	"slices"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// LocalRetention is how long the local disk keeps recordings, in days
// (§9.8, §12.3). A zero field takes its default.
type LocalRetention struct {
	ContinuousDays, EventsDays int
}

// The default retention (HOME_PRIVATE).
const (
	DefaultContinuousDays = 7
	DefaultEventsDays     = 14
)

// WithDefaults is r with its zero fields set to their defaults.
func (r LocalRetention) WithDefaults() LocalRetention {
	if r.ContinuousDays <= 0 {
		r.ContinuousDays = DefaultContinuousDays
	}
	if r.EventsDays <= 0 {
		r.EventsDays = DefaultEventsDays
	}
	return r
}

// StopReason is why a pass deletes nothing until the owner confirms it.
type StopReason string

// The stop reasons.
const (
	StopNone StopReason = ""
	// StopBrake: the pass would delete more than half of the segments or
	// more than BrakeCount (§9.8 step 2).
	StopBrake StopReason = "brake"
	// StopClockJump: the wall clock jumped ahead of the monotonic one by
	// more than a day (§9.8 step 3).
	StopClockJump StopReason = "clock_jump"
)

const (
	// BrakeCount is the most segments a pass deletes unconfirmed.
	BrakeCount = 1000
	// NewestSpan is each camera's newest hour, which nothing deletes (§9.8
	// step 6), and the length of a motion camera's ring (T22).
	NewestSpan = time.Hour
)

// Pass is what a retention pass deletes: segment ids, oldest first. When
// Stopped is set, nothing may go until the owner confirms Delete.
type Pass struct {
	Delete  []string
	Stopped StopReason
}

// Retention is the retention pass over segs at now (§9.8 step 1, T22):
//   - a segment that overlaps an event (has_event) goes after EventsDays;
//   - the other segments recorded in motion mode (in_ring) are the ring,
//     gone once closed for NewestSpan, unless recorded in a fallback
//     (motion_fallback), which keep the continuous retention;
//   - every other segment goes after ContinuousDays;
//   - never a segment that ends within its camera's last hour.
//
// Only complete segments are considered. The camera's mode now does not
// matter: a segment recorded in continuous mode keeps the continuous
// retention after its camera switched to motion.
func Retention(segs []catalog.Segment, ret LocalRetention, now time.Time) Pass {
	ret = ret.WithDefaults()
	nowMs := now.UnixMilli()
	newest := newestEnds(segs)
	var del []catalog.Segment
	complete := 0
	for _, s := range segs {
		if s.State != catalog.StateComplete {
			continue
		}
		complete++
		if inLastHour(s, newest) {
			continue
		}
		age := time.Duration(nowMs-s.EndMs) * time.Millisecond
		var keep time.Duration
		switch {
		case s.HasEvent:
			keep = days(ret.EventsDays)
		case s.InRing && !s.MotionFallback:
			keep = NewestSpan
		default:
			keep = days(ret.ContinuousDays)
		}
		if age > keep {
			del = append(del, s)
		}
	}
	p := Pass{Delete: oldestFirst(del)}
	if len(p.Delete) > BrakeCount || (len(p.Delete) > 0 && 2*len(p.Delete) > complete) {
		p.Stopped = StopBrake
	}
	return p
}

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

// streamOf names a segment's stream.
func streamOf(s catalog.Segment) string { return s.Cam + "/" + s.Profile }

// newestEnds is each stream's newest segment end, in Unix ms.
func newestEnds(segs []catalog.Segment) map[string]int64 {
	out := map[string]int64{}
	for _, s := range segs {
		if s.State == catalog.StateEvicted || s.State == catalog.StateLost {
			continue
		}
		if k := streamOf(s); s.EndMs > out[k] {
			out[k] = s.EndMs
		}
	}
	return out
}

// inLastHour reports whether s ends within its stream's newest hour.
func inLastHour(s catalog.Segment, newest map[string]int64) bool {
	return s.EndMs > newest[streamOf(s)]-NewestSpan.Milliseconds()
}

// oldestFirst are the ids of segs, oldest end first.
func oldestFirst(segs []catalog.Segment) []string {
	slices.SortStableFunc(segs, func(a, b catalog.Segment) int {
		if a.EndMs != b.EndMs {
			if a.EndMs < b.EndMs {
				return -1
			}
			return 1
		}
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return 0
	})
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		out = append(out, s.ID)
	}
	return out
}
