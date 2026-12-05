package live

import (
	"context"
	"log/slog"
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

// The reconnection policy (§13.2): 1 s doubling to 60 s, ±20 % jitter,
// back to 1 s after a connection that stayed up 30 s.
const (
	backoffFirst    = time.Second
	backoffMax    = 60 * time.Second
	backoffJitter = 0.2
	stableAfter   = 30 * time.Second
	// rateWindow is the window of the FPS and bitrate estimates.
	rateWindow = 2 * time.Second
)

// Options configure a gateway.
type Options struct {
	Now func() time.Time
	Log *slog.Logger
	// Health, when set, is called on each state change of a stream.
	Health func(cam string, p Profile, st StreamStatus)
	// Backoff is the wait before attempt n (1, 2, ...) after a failure;
	// nil is the §13.2 policy. Tests shorten it.
	Backoff func(attempt int) time.Duration
	// Sleep waits d or until ctx is done; nil uses a timer. Tests may
	// record the waits.
	Sleep func(ctx context.Context, d time.Duration)
}

// Backoff is the §13.2 wait before attempt n after a failure.
func Backoff(attempt int) time.Duration {
	d := backoffFirst << min(attempt-1, 6) //nolint:gosec // G115: attempt is small and positive
	d = min(d, backoffMax)
	j := 1 + backoffJitter*(2*rand.Float64()-1) //nolint:gosec // G404: jitter needs no secure randomness
	return time.Duration(math.Round(float64(d) * j))
}

type key struct {
	cam string
	p   Profile
}

type gateway struct {
	o Options

	mu      sync.Mutex
	streams map[key]*stream
}

// New returns a gateway with no stream.
func New(o Options) Gateway {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Backoff == nil {
		o.Backoff = Backoff
	}
	if o.Sleep == nil {
		o.Sleep = func(ctx context.Context, d time.Duration) {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
		}
	}
	return &gateway{o: o, streams: map[key]*stream{}}
}

func (g *gateway) Apply(_ context.Context, want []StreamSpec) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	keep := map[key]bool{}
	for _, spec := range want {
		k := key{spec.CameraID, spec.Profile}
		keep[k] = true
		if s, ok := g.streams[k]; ok {
			if s.spec == spec {
				continue
			}
			s.stop()
		}
		g.streams[k] = g.start(spec)
	}
	for k, s := range g.streams {
		if !keep[k] {
			s.stop()
			delete(g.streams, k)
		}
	}
	return nil
}

func (g *gateway) Stream(cam string, p Profile) (Stream, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s, ok := g.streams[key{cam, p}]
	if !ok {
		return nil, ErrUnknownStream
	}
	return s, nil
}

func (g *gateway) Status(cam string, p Profile) StreamStatus {
	g.mu.Lock()
	s, ok := g.streams[key{cam, p}]
	g.mu.Unlock()
	if !ok {
		return StreamStatus{}
	}
	return s.status()
}

func (g *gateway) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, s := range g.streams {
		s.stop()
		delete(g.streams, k)
	}
}

// stream is one camera profile: its fan-out, which outlives connections,
// and the loop that keeps it connected.
type stream struct {
	spec   StreamSpec
	o      Options
	log    *slog.Logger
	scrub  *scrubber
	gop    *gop
	cancel context.CancelFunc
	done   chan struct{}

	mu        sync.Mutex
	codec     Codec
	st        StreamStatus
	seq       uint64
	firstPTS  time.Duration
	frames    int
	lastPTS   time.Duration
	winStart  time.Time
	winFrames int
	winBytes  int
}

func (g *gateway) start(spec StreamSpec) *stream {
	ctx, cancel := context.WithCancel(context.Background())
	s := &stream{
		spec: spec, o: g.o, gop: newGOP(), cancel: cancel, done: make(chan struct{}),
		log:   g.o.Log.With("camera_id", spec.CameraID, "profile", string(spec.Profile)),
		scrub: newScrubber(spec.URL, spec.User, spec.Pass),
		st:    StreamStatus{State: StateConnecting},
	}
	go s.run(ctx)
	return s
}

// stop ends the loop and closes the subscriptions.
func (s *stream) stop() {
	s.cancel()
	<-s.done
	s.gop.close()
}

func (s *stream) run(ctx context.Context) {
	defer close(s.done)
	attempt := 0
	for ctx.Err() == nil {
		s.setState(StateConnecting, "")
		started := s.o.Now()
		c, err := dial(ctx, s.spec, s.scrub, s.log, sink{codec: s.onCodec, au: s.onAU})
		if err == nil {
			s.connected()
			stop := context.AfterFunc(ctx, c.Close)
			err = c.Wait()
			stop()
			s.gop.reset()
			if ctx.Err() != nil {
				return
			}
			if s.o.Now().Sub(started) >= stableAfter {
				attempt = 0
			}
		}
		if ctx.Err() != nil {
			return
		}
		attempt++
		text := s.scrub.text(err)
		s.setState(StateDown, text)
		wait := s.o.Backoff(attempt)
		s.log.Warn("camera stream down", "err", text, "attempt", attempt, "retry_in", wait)
		s.o.Sleep(ctx, wait)
	}
}

// onCodec records a connection's codec before its first access unit, and
// its profile when an in-band SPS changes it. A codec change closes the
// subscriptions, whose decoders cannot follow it.
func (s *stream) onCodec(c Codec) {
	s.mu.Lock()
	changed := s.codec.Name != "" && s.codec.Name != c.Name
	s.codec = c
	s.frames, s.winFrames, s.winBytes, s.winStart = 0, 0, 0, s.o.Now()
	var old *gop
	if changed {
		old, s.gop = s.gop, newGOP()
	}
	s.mu.Unlock()
	if old != nil {
		old.close()
	}
}

// connected marks a played connection live.
func (s *stream) connected() {
	s.mu.Lock()
	c := s.codec
	s.mu.Unlock()
	s.setState(StateLive, "")
	s.log.Info("camera stream live", "codec", c.Name, "codec_profile", c.Profile)
}

// onAU is called by the connection for each whole access unit.
func (s *stream) onAU(au AccessUnit, size int) {
	now := s.o.Now()
	s.mu.Lock()
	s.seq++
	au.Seq = s.seq
	if s.frames == 0 {
		s.firstPTS = au.PTS
	}
	s.frames++
	s.lastPTS = au.PTS
	if au.Key {
		s.st.LastKeyframe = now
	}
	s.winFrames++
	s.winBytes += size
	if el := now.Sub(s.winStart); el >= rateWindow {
		s.st.FPS = float64(s.winFrames) / el.Seconds()
		s.st.BitrateKbps = float64(s.winBytes) * 8 / 1000 / el.Seconds()
		s.winStart, s.winFrames, s.winBytes = now, 0, 0
	}
	g := s.gop
	s.mu.Unlock()
	g.push(au)
}

func (s *stream) setState(st State, errText string) {
	s.mu.Lock()
	changed := s.st.State != st
	s.st.State = st
	if errText != "" {
		s.st.LastError = errText
	}
	if st != StateLive {
		s.st.FPS, s.st.BitrateKbps = 0, 0
	}
	snap := s.st
	s.mu.Unlock()
	if changed && s.o.Health != nil {
		s.o.Health(s.spec.CameraID, s.spec.Profile, snap)
	}
}

func (s *stream) status() StreamStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *stream) Codec() Codec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.codec
}

// FPS is the mean frame rate of the current connection, rounded.
func (s *stream) FPS() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frames < 2 || s.lastPTS <= s.firstPTS {
		return 0
	}
	return int(math.Round(float64(s.frames-1) / (s.lastPTS - s.firstPTS).Seconds()))
}

func (s *stream) Subscribe() ([]AccessUnit, <-chan AccessUnit, func()) {
	s.mu.Lock()
	g := s.gop
	s.mu.Unlock()
	return g.subscribe()
}
