package session

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
)

const (
	// burstStep is the RTP timestamp step between the cached frames a bind
	// sends at once, so the decoder catches up without adding the GOP's age
	// to the latency (§8.3 step 6, HUB-06). It is also the least step from
	// the last frame sent to a frame stamped at the hub clock (useTrack).
	burstStep = time.Millisecond
	// fallbackFrameInterval is the frame period of a stream whose frame rate
	// is not known yet.
	fallbackFrameInterval = 50 * time.Millisecond
	// requestQueue is how many requests may wait for a slot.
	requestQueue = 16
	// maxClockSkip bounds how far the slot skips its timestamps forward at
	// once: a step of half the 32-bit range or more reads as backward.
	maxClockSkip = time.Hour
	// resubscribeAfter is the wait before a slot whose stream ended looks
	// the stream up again: the camera's profile was re-applied or changed
	// codec.
	resubscribeAfter = 500 * time.Millisecond
	// minRefresh spaces the GOP resends that PLI and FIR ask for.
	minRefresh = 500 * time.Millisecond
)

var errNoSendableCodec = errors.New("session: the offer has no H.264 in packetization mode 1 and no H.265")

// binding asks a slot to carry a camera's stream, or nothing when stream
// is nil.
type binding struct {
	stream  live.Stream
	camera  string
	quality hubv1.LiveQuality
	// sub lets the stream go out in the closest offered H.264 profile.
	sub   bool
	epoch uint64
	// lookup finds the stream again after it ended.
	lookup func() (live.Stream, error)
}

// boundFunc is told when a binding's first frame is written, with its RTP
// timestamp (SlotBound, FLW-30).
type boundFunc func(slot int, b binding, firstTS uint32)

// slot is one recvonly video m-line of the client's offer, and one RTP
// stream for the whole session: a rebind or a codec change keeps the SSRC
// and continues the sequence numbers and timestamps, which follow the hub
// clock (§8.3 step 6; ported from the video spike, T48).
type slot struct {
	index        int
	offered      []webrtc.RTPCodecParameters
	sender       *webrtc.RTPSender
	reqs         chan binding
	refresh      chan struct{}
	bound        boundFunc
	log          *slog.Logger
	now          func() time.Time
	replaceTrack func(*webrtc.RTPSender, webrtc.TrackLocal) error

	// Owned by the writer goroutine once it runs.
	track     *webrtc.TrackLocalStaticSample
	codec     webrtc.RTPCodecParameters
	seq       uint16
	ts        uint32
	remainder float64
	due       time.Time
	lastTS    uint32
	lastAt    time.Time
	refreshed time.Time
}

func newSlot(index int, offered []webrtc.RTPCodecParameters, bound boundFunc, log *slog.Logger, now func() time.Time,
	replaceTrack func(*webrtc.RTPSender, webrtc.TrackLocal) error,
) (*slot, error) {
	sl := &slot{index: index, offered: offered, reqs: make(chan binding, requestQueue), refresh: make(chan struct{}, 1),
		bound: bound, log: log, now: now, replaceTrack: replaceTrack}
	var b [6]byte
	_, _ = rand.Read(b[:])
	sl.seq, sl.ts = binary.BigEndian.Uint16(b[:2]), binary.BigEndian.Uint32(b[2:])
	for _, c := range offered {
		if sendable(c) {
			track, err := sl.newTrack(c, sl.ts)
			if err != nil {
				return nil, err
			}
			sl.track, sl.codec = track, c
			return sl, nil
		}
	}
	return nil, fmt.Errorf("slot %d: %w", index, errNoSendableCodec)
}

func (sl *slot) newTrack(c webrtc.RTPCodecParameters, ts uint32) (*webrtc.TrackLocalStaticSample, error) {
	track, err := webrtc.NewTrackLocalStaticSample(c.RTPCodecCapability, fmt.Sprintf("slot-%d", sl.index), "ipcam",
		webrtc.WithRTPSequenceNumber(sl.seq), webrtc.WithRTPTimestamp(ts), webrtc.WithPayloader(sl.payloader))
	if err != nil {
		return nil, fmt.Errorf("slot %d: create track: %w", sl.index, err)
	}
	return track, nil
}

func (sl *slot) payloader(c webrtc.RTPCodecCapability) (rtp.Payloader, error) {
	p, err := payloaderFor(c)
	if err != nil {
		return nil, err
	}
	return countingPayloader{Payloader: p, next: &sl.seq}, nil
}

// countingPayloader advances the slot's sequence number by one per payload.
type countingPayloader struct {
	rtp.Payloader
	next *uint16
}

func (p countingPayloader) Payload(mtu uint16, payload []byte) [][]byte {
	out := p.Payloader.Payload(mtu, payload)
	*p.next += uint16(len(out)) //nolint:gosec // G115: a frame never takes 65536 packets
	return out
}

// feed is the subscription a slot writes from.
type feed struct {
	b      binding
	live   <-chan live.AccessUnit
	cancel func()
	// first is set until the binding's first frame is written.
	first bool
	// needTrack is set before the binding's first frame and the first live
	// frame after a burst: they go out at the hub clock, in the codec the
	// stream has then.
	needTrack bool
	warned    bool
}

func (f *feed) stop() {
	if f.cancel != nil {
		f.cancel()
		f.cancel = nil
	}
	f.live = nil
}

// requestRefresh asks for the cached GOP again (PLI, FIR); it never blocks.
func (sl *slot) requestRefresh() {
	select {
	case sl.refresh <- struct{}{}:
	default:
	}
}

// run is the slot's writer until done is closed.
func (sl *slot) run(done <-chan struct{}) {
	cur := &feed{}
	defer cur.stop()
	var retry <-chan time.Time
	for {
		// A request goes before a frame, so that nothing of the old camera
		// is written once a rebind has been taken (FLW-30).
		select {
		case <-done:
			return
		case b := <-sl.reqs:
			cur, retry = sl.apply(b, cur), nil
			continue
		default:
		}
		select {
		case <-done:
			return
		case b := <-sl.reqs:
			cur, retry = sl.apply(b, cur), nil
		case <-sl.refresh:
			if cur.b.stream != nil && cur.live != nil && sl.now().Sub(sl.refreshed) >= minRefresh {
				sl.refreshed = sl.now()
				cur = sl.subscribe(cur.b, cur.b.stream, cur)
			}
		case <-retry:
			retry = nil
			s, err := cur.b.lookup()
			if err != nil {
				retry = time.After(4 * resubscribeAfter)
				continue
			}
			cur = sl.subscribe(cur.b, s, cur)
		case au, ok := <-cur.live:
			if !ok {
				cur.stop()
				if cur.b.lookup != nil {
					retry = time.After(resubscribeAfter)
				}
				continue
			}
			sl.writeFeed(cur, au, frameInterval(cur.b.stream))
		}
	}
}

// apply switches the slot to b.
func (sl *slot) apply(b binding, cur *feed) *feed {
	cur.stop()
	if b.stream == nil {
		return &feed{}
	}
	return sl.subscribe(b, b.stream, &feed{b: b, first: true})
}

// subscribe replaces cur's subscription with one to s and writes s's cached
// GOP at once.
func (sl *slot) subscribe(b binding, s live.Stream, cur *feed) *feed {
	cur.stop()
	b.stream = s
	cached, ch, cancel := s.Subscribe()
	f := &feed{b: b, live: ch, cancel: cancel, first: cur.first, needTrack: true, warned: cur.warned}
	for _, au := range cached {
		sl.writeFeed(f, au, burstStep)
	}
	if len(cached) > 0 && !f.first {
		f.needTrack = true // the first live frame goes out at the hub clock
	}
	return f
}

// writeFeed writes one access unit of f, choosing the track first when f
// needs one.
func (sl *slot) writeFeed(f *feed, au live.AccessUnit, step time.Duration) {
	if f.first && !au.Key {
		return // a binding starts at a key frame
	}
	if f.needTrack {
		codec, reason := chooseCodec(f.b.stream.Codec(), f.b.sub, sl.offered)
		if reason != "" {
			if !f.warned {
				f.warned = true
				sl.log.Warn("the stream does not fit the slot's codecs; frames are dropped", "slot", sl.index, "reason", reason)
			}
			return
		}
		if err := sl.useTrack(codec); err != nil {
			sl.log.Warn("cannot switch the track of a slot", "slot", sl.index, "err", err)
			return
		}
		f.needTrack = false
	}
	firstTS := sl.ts
	sl.write(au, step)
	if f.first {
		f.first = false
		sl.bound(sl.index, f.b, firstTS)
	}
}

// useTrack makes the slot send its next frame in codec c, stamped at the
// hub clock, or burstStep after the last frame sent when that is later, so
// that timestamps only increase; it skips at most maxClockSkip past the
// old track's next timestamp. A new track continues the sequence numbers.
// When the codec stays and the switch fails, the old track goes on.
func (sl *slot) useTrack(c webrtc.RTPCodecParameters) error {
	ts, due := sl.ts, sl.due
	if !sl.lastAt.IsZero() {
		at := sl.now()
		if floor := sl.lastAt.Add(burstStep); at.Before(floor) {
			at = floor
		}
		if limit := sl.due.Add(maxClockSkip); at.After(limit) {
			at = limit
		}
		ticks := uint32(math.Round(at.Sub(sl.lastAt).Seconds() * float64(c.ClockRate)))
		ts, due = sl.lastTS+ticks, sl.lastAt.Add(tickDuration(ticks, c.ClockRate))
	}
	sameCodec := c.PayloadType == sl.codec.PayloadType
	if sameCodec && ts == sl.ts {
		return nil
	}
	track, err := sl.newTrack(c, ts)
	if err == nil {
		err = sl.replaceTrack(sl.sender, track)
	}
	if err != nil && sameCodec {
		sl.log.Warn("cannot move a slot's timestamps to the hub clock; it keeps its track", "slot", sl.index, "err", err)
		return nil
	}
	if err != nil {
		return err
	}
	sl.track, sl.codec, sl.ts, sl.due, sl.remainder = track, c, ts, due, 0
	return nil
}

// write sends one access unit; step is the time until the next one.
func (sl *slot) write(au live.AccessUnit, step time.Duration) {
	if sl.due.IsZero() {
		sl.due = sl.now()
	}
	sl.lastTS, sl.lastAt = sl.ts, sl.due
	if err := sl.track.WriteSample(media.Sample{Data: annexB(au.NALUs), Duration: step}); err != nil {
		sl.log.Debug("write a frame", "slot", sl.index, "err", err)
	}
	// TrackLocalStaticSample turns the step into ticks this way; repeating it
	// gives the next sample's timestamp.
	ticks := step.Seconds()*float64(sl.codec.ClockRate) + sl.remainder
	whole := uint32(ticks)
	sl.remainder = ticks - float64(whole)
	sl.ts += whole
	sl.due = sl.lastAt.Add(tickDuration(whole, sl.codec.ClockRate))
}

func tickDuration(ticks, clockRate uint32) time.Duration {
	return time.Duration(ticks) * time.Second / time.Duration(clockRate)
}

// annexB joins NAL units with 4-byte start codes.
func annexB(nalus [][]byte) []byte {
	size := 0
	for _, n := range nalus {
		size += 4 + len(n)
	}
	out := make([]byte, 0, size)
	for _, n := range nalus {
		out = append(out, 0, 0, 0, 1)
		out = append(out, n...)
	}
	return out
}

func frameInterval(s live.Stream) time.Duration {
	if s == nil {
		return fallbackFrameInterval
	}
	if fps := s.FPS(); fps > 0 {
		return time.Second / time.Duration(fps)
	}
	return fallbackFrameInterval
}
