package playback

import (
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// The playlists (§8.5 step 2): HLS (RFC 8216, version 7) with fMP4
// segments. Each recorded segment gets its own EXT-X-MAP, the byte range
// of its init, then one EXTINF and EXT-X-BYTERANGE per part, from its moof
// to the next part's. A new segment starts with EXT-X-DISCONTINUITY and an
// EXT-X-PROGRAM-DATE-TIME. A time without recording is a run of EXT-X-GAP
// entries (RFC 8216bis), never video. URIs are names for ReadRange.

// PlaylistPart is a part of a playlist's segment: its byte range and its
// duration.
type PlaylistPart struct {
	Off, Size  int64
	DurationMs uint32
	Key        bool
}

// PlaylistSegment is a recorded segment of a playlist: its URI, the wall
// clock time of its start, the end of its init and its parts.
type PlaylistSegment struct {
	URI     string
	StartMs int64
	InitEnd int64
	Parts   []PlaylistPart
}

// DurationMs is the sum of the segment's parts' durations.
func (s PlaylistSegment) DurationMs() int64 {
	var d int64
	for _, p := range s.Parts {
		d += int64(p.DurationMs)
	}
	return d
}

// The playlist's limits.
const (
	// targetDurationS is the target duration: 1-s parts, rounded up.
	targetDurationS = 2
	// gapToleranceMs is how far apart two segments may be and still play
	// on without a gap: a part's duration is rounded to ms.
	gapToleranceMs = 1_000
	// GapURI is the URI of a gap's entries, which a client never reads.
	GapURI = "gap"
)

// errNoParts is a segment with no whole part.
var errNoParts = errors.New("playback: a segment with no part")

// SegmentFromIndex is the playlist segment of a closed segment from its
// catalog index; size is its file's size, where its last part ends.
func SegmentFromIndex(uri string, startMs, size int64, idx catalog.SegmentIndex) (PlaylistSegment, error) {
	if len(idx.Parts) == 0 {
		return PlaylistSegment{}, errNoParts
	}
	s := PlaylistSegment{URI: uri, StartMs: startMs, InitEnd: idx.Parts[0].Offset}
	for i, p := range idx.Parts {
		end := size
		if i+1 < len(idx.Parts) {
			end = idx.Parts[i+1].Offset
		}
		if p.Offset <= 0 || end <= p.Offset || end > size {
			return PlaylistSegment{}, fmt.Errorf("%w: part %d of %s at %d..%d in %d bytes", ErrNotFMP4, i, uri, p.Offset, end, size)
		}
		s.Parts = append(s.Parts, PlaylistPart{Off: p.Offset, Size: end - p.Offset, DurationMs: p.DurationMs, Key: p.Key})
	}
	return s, nil
}

// SegmentFromFile is the playlist segment of the size bytes of r, the
// durable bytes of an open segment: its whole parts, up to its torn tail.
func SegmentFromFile(uri string, startMs int64, r io.ReaderAt, size int64) (PlaylistSegment, error) {
	in, err := ReadInit(r, size)
	if err != nil {
		return PlaylistSegment{}, err
	}
	s := PlaylistSegment{URI: uri, StartMs: startMs, InitEnd: in.End}
	err = in.EachPart(r, size, func(p Part) bool {
		var ticks uint64
		key := false
		for _, smp := range p.Samples {
			if smp.Track == in.Video {
				ticks += uint64(smp.Duration)
				key = key || smp.Sync
			}
		}
		s.Parts = append(s.Parts, PlaylistPart{Off: p.Off, Size: p.Size, DurationMs: uint32(min(ticks*1000/uint64(in.Timescale), math.MaxUint32)), Key: key}) //nolint:gosec // bounded
		return true
	})
	if err != nil && !errors.Is(err, ErrPastEnd) {
		return PlaylistSegment{}, err
	}
	if len(s.Parts) == 0 {
		return PlaylistSegment{}, errNoParts
	}
	if s.Parts[0].Off > s.InitEnd {
		s.InitEnd = s.Parts[0].Off // padding after the moov goes with the init
	}
	return s, nil
}

// RenderPlaylist writes the playlist of segs, in order, with gaps where
// they are apart. ended adds EXT-X-ENDLIST (a VOD playlist); otherwise the
// playlist is an EVENT one that grows.
func RenderPlaylist(segs []PlaylistSegment, ended bool) string {
	var body strings.Builder
	target := int64(targetDurationS)
	extinf := func(ms int64) {
		fmt.Fprintf(&body, "#EXTINF:%d.%03d,\n", ms/1000, ms%1000)
		target = max(target, (ms+500)/1000)
	}
	var prevEnd int64
	for i, s := range segs {
		if i > 0 {
			if gap := s.StartMs - prevEnd; gap > gapToleranceMs {
				body.WriteString("#EXT-X-DISCONTINUITY\n")
				for left := gap; left > 0; {
					d := min(left, targetDurationS*1000)
					extinf(d)
					body.WriteString("#EXT-X-GAP\n" + GapURI + "\n")
					left -= d
				}
			}
		}
		if i > 0 {
			body.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		prevEnd = s.StartMs + s.DurationMs()
		fmt.Fprintf(&body, "#EXT-X-PROGRAM-DATE-TIME:%s\n", time.UnixMilli(s.StartMs).UTC().Format("2006-01-02T15:04:05.000Z"))
		fmt.Fprintf(&body, "#EXT-X-MAP:URI=%q,BYTERANGE=\"%d@0\"\n", s.URI, s.InitEnd)
		for _, p := range s.Parts {
			extinf(int64(p.DurationMs))
			fmt.Fprintf(&body, "#EXT-X-BYTERANGE:%d@%d\n%s\n", p.Size, p.Off, s.URI)
		}
	}
	var out strings.Builder
	out.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	fmt.Fprintf(&out, "#EXT-X-TARGETDURATION:%d\n", target)
	out.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-DISCONTINUITY-SEQUENCE:0\n")
	if ended {
		out.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	} else {
		out.WriteString("#EXT-X-PLAYLIST-TYPE:EVENT\n")
	}
	out.WriteString(body.String())
	if ended {
		out.WriteString("#EXT-X-ENDLIST\n")
	}
	return out.String()
}
