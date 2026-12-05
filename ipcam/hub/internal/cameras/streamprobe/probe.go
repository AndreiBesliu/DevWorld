// Package streamprobe reads what a camera's RTSP stream really is (A6,
// FLW-08): it plays the stream for a while and reports its codec,
// resolution, frame rate, GOP, B frames and bitrate, from the parameter
// sets, the NAL unit types and the RTP times, without decoding a picture.
// verdict.go says whether a substream is fit for live view and the
// timeline.
//
// The stream's URL carries no credentials, and no error of this package
// names a URL, an address or a credential.
package streamprobe

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/pion/rtp"
)

// Report is what Analyze saw of a stream.
type Report struct {
	// Codec is CodecH264 or CodecH265.
	Codec string
	// Width and Height are the SPS's resolution.
	Width, Height int
	// FPS is the SPS's frame rate, or the RTP times' when the SPS gives
	// none.
	FPS float64
	// GOPFrames is the longest distance, in frames, between two key
	// frames; with one key frame or none, the longest run seen without one
	// (a lower bound).
	GOPFrames int
	// VariableGOP is a GOP whose length varies by more than 2 frames, as a
	// "smart" codec's does.
	VariableGOP bool
	// BFrames reports B slices, or pictures sent out of display order.
	BFrames bool
	// BitrateKbps is the stream's mean bitrate.
	BitrateKbps int
	// Keyframes and Frames are the key pictures and pictures seen.
	Keyframes, Frames int
}

// The errors of Analyze. None names a URL, an address or a credential.
var (
	// ErrAuth is a camera that refused the credentials (RTSP 401).
	ErrAuth = errors.New("streamprobe: the camera refused the login")
	// ErrSessionLimit is a camera at its session limit: 453 Not Enough
	// Bandwidth, or a connection dropped after OPTIONS succeeded.
	ErrSessionLimit = errors.New("streamprobe: the camera serves no more sessions")
	// ErrNoMedia is a stream that sent no RTP within 5 s.
	ErrNoMedia = errors.New("streamprobe: the stream sent no media")
	// ErrNoVideo is a stream without an H.264 or H.265 track.
	ErrNoVideo = errors.New("streamprobe: the stream has no H.264 or H.265 video")
	// ErrUnreachable is a camera that did not answer, or answered with an
	// error.
	ErrUnreachable = errors.New("streamprobe: the camera's RTSP server did not answer")
	// ErrBadURL is a URL that is not rtsp://host/…, or that holds
	// credentials.
	ErrBadURL = errors.New("streamprobe: the stream URL is not a plain rtsp URL")
	// ErrTooLarge is an access unit over maxAccessUnit.
	ErrTooLarge = errors.New("streamprobe: an access unit is too large")
)

// The limits of an analysis (Review Focus 6).
const (
	// maxAccessUnit bounds one access unit.
	maxAccessUnit = 2 << 20
	// maxTotal bounds the media an analysis reads: it ends early there.
	maxTotal = 40 << 20
	// noMediaAfter is how long a stream may send nothing.
	noMediaAfter = 5 * time.Second
	// rtspTimeout is a request's time to answer.
	rtspTimeout = 5 * time.Second
	// rtpClock is the video RTP clock rate.
	rtpClock = 90000
)

// Analyze plays the stream at rawURL, with user and pass when user is set,
// for d (10 s in production), and reports what it saw.
func Analyze(ctx context.Context, rawURL, user, pass string, d time.Duration) (Report, error) {
	u, err := streamURL(rawURL, user, pass)
	if err != nil {
		return Report{}, err
	}
	tcp := gortsplib.ProtocolTCP
	c := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &tcp, ReadTimeout: rtspTimeout, WriteTimeout: rtspTimeout}
	if err := c.Start(); err != nil {
		return Report{}, ErrUnreachable
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, c.Close)
	defer stop()

	if _, err := c.Options(u); err != nil {
		return Report{}, classify(err, false)
	}
	desc, _, err := c.Describe(u)
	if err != nil {
		return Report{}, classify(err, true)
	}
	medi, forma, codec := videoTrack(desc)
	if medi == nil {
		return Report{}, ErrNoVideo
	}
	a := newAnalyzer(codec)
	decode, err := decoder(forma)
	if err != nil {
		return Report{}, ErrNoVideo
	}
	if _, err := c.Setup(desc.BaseURL, medi, 0, 0); err != nil {
		return Report{}, classify(err, true)
	}
	c.OnPacketRTP(medi, forma, func(p *rtp.Packet) {
		au, err := decode(p)
		if err == nil {
			a.add(au, p.Timestamp)
		} else if errors.Is(err, errAUTooLarge) {
			a.fail(ErrTooLarge)
		}
	})
	if _, err := c.Play(nil); err != nil {
		return Report{}, classify(err, true)
	}

	noMedia := time.NewTimer(min(noMediaAfter, d))
	defer noMedia.Stop()
	end := time.NewTimer(d)
	defer end.Stop()
	for {
		select {
		case <-ctx.Done():
			return Report{}, ctx.Err()
		case <-noMedia.C:
			if !a.started() {
				return Report{}, ErrNoMedia
			}
		case <-a.full:
			return a.report()
		case <-end.C:
			return a.report()
		}
	}
}

// streamURL is rawURL with the credentials, as gortsplib takes them.
func streamURL(rawURL, user, pass string) (*base.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "rtsp" && u.Scheme != "rtsps") || u.Host == "" || u.User != nil {
		return nil, ErrBadURL
	}
	if user != "" {
		u.User = url.UserPassword(user, pass)
	}
	bu, err := base.ParseURL(u.String())
	if err != nil {
		return nil, ErrBadURL
	}
	return bu, nil
}

// videoTrack is the stream's first H.264 track, else its first H.265.
func videoTrack(desc *description.Session) (*description.Media, format.Format, string) {
	var h264 *format.H264
	if m := desc.FindFormat(&h264); m != nil {
		return m, h264, CodecH264
	}
	var h265 *format.H265
	if m := desc.FindFormat(&h265); m != nil {
		return m, h265, CodecH265
	}
	return nil, nil, ""
}

// errAUTooLarge is a decoder's access unit over maxAccessUnit.
var errAUTooLarge = errors.New("access unit too large")

// decoder is the RTP depacketizer of forma, with maxAccessUnit.
func decoder(forma format.Format) (func(*rtp.Packet) ([][]byte, error), error) {
	limit := func(au [][]byte, err error) ([][]byte, error) {
		if err != nil {
			return nil, err
		}
		size := 0
		for _, n := range au {
			size += len(n)
		}
		if size > maxAccessUnit {
			return nil, errAUTooLarge
		}
		return au, nil
	}
	switch f := forma.(type) {
	case *format.H264:
		d, err := f.CreateDecoder()
		if err != nil {
			return nil, err
		}
		return func(p *rtp.Packet) ([][]byte, error) { return limit(d.Decode(p)) }, nil
	case *format.H265:
		d, err := f.CreateDecoder()
		if err != nil {
			return nil, err
		}
		return func(p *rtp.Packet) ([][]byte, error) { return limit(d.Decode(p)) }, nil
	}
	return nil, ErrNoVideo
}

// classify maps an RTSP client error to this package's: 401 is ErrAuth,
// 453 ErrSessionLimit, and so is a connection dropped once OPTIONS had
// succeeded (afterOptions); anything else is ErrUnreachable.
func classify(err error, afterOptions bool) error {
	var bad liberrors.ErrClientBadStatusCode
	if errors.As(err, &bad) {
		switch bad.Code {
		case base.StatusUnauthorized:
			return ErrAuth
		case base.StatusNotEnoughBandwidth:
			return ErrSessionLimit
		}
		return ErrUnreachable
	}
	var opErr *net.OpError
	dropped := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) || (errors.As(err, &opErr) && opErr.Op != "dial")
	if afterOptions && dropped {
		return ErrSessionLimit
	}
	return ErrUnreachable
}

// analyzer accumulates a stream's access units.
type analyzer struct {
	codec string

	mu        sync.Mutex
	err       error
	total     int
	frames    int
	keys      []int // the frame index of each key picture
	sps       []byte
	bSlices   bool
	reordered bool
	havePTS   bool
	lastTS    uint32
	pts       int64 // the last picture's time, unwrapped
	maxPTS    int64
	ptsList   []int64
	fullOnce  sync.Once
	full      chan struct{}
	first     time.Time
}

// newAnalyzer is an analyzer of codec's access units.
func newAnalyzer(codec string) *analyzer {
	return &analyzer{codec: codec, full: make(chan struct{})}
}

// maxTimes bounds the picture times that the frame rate is read from.
const maxTimes = 4096

// add reads an access unit with its RTP time.
func (a *analyzer) add(au [][]byte, ts uint32) {
	kind := kindH264(au)
	if a.codec == CodecH265 {
		kind = kindH265(au)
	}
	size := 0
	for _, n := range au {
		size += len(n)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.first.IsZero() {
		a.first = time.Now()
	}
	a.total += size
	if a.total >= maxTotal {
		a.stopLocked()
	}
	if kind.sps != nil && a.sps == nil {
		a.sps = append([]byte(nil), kind.sps...)
	}
	if !kind.picture {
		return
	}
	if kind.key {
		a.keys = append(a.keys, a.frames)
	}
	a.frames++
	a.bSlices = a.bSlices || kind.bSlice
	if a.havePTS {
		a.pts += int64(int32(ts - a.lastTS)) //nolint:gosec // G115: the RTP time's wrap
	}
	a.havePTS, a.lastTS = true, ts
	if a.frames > 1 && a.pts < a.maxPTS {
		a.reordered = true
	}
	a.maxPTS = max(a.maxPTS, a.pts)
	if len(a.ptsList) < maxTimes {
		a.ptsList = append(a.ptsList, a.pts)
	}
}

// fail ends the analysis with err.
func (a *analyzer) fail(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err == nil {
		a.err = err
	}
	a.stopLocked()
}

// stopLocked ends the analysis early. a.mu is held.
func (a *analyzer) stopLocked() { a.fullOnce.Do(func() { close(a.full) }) }

// started reports whether any media arrived.
func (a *analyzer) started() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.first.IsZero()
}

// report is the analysis so far.
func (a *analyzer) report() (Report, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return Report{}, a.err
	}
	if a.first.IsZero() {
		return Report{}, ErrNoMedia
	}
	r := Report{Codec: a.codec, Keyframes: len(a.keys), Frames: a.frames, BFrames: a.bSlices || a.reordered}
	if a.sps != nil {
		if info, err := parseSPS(a.codec, a.sps); err == nil {
			r.Width, r.Height, r.FPS = info.Width, info.Height, info.FPS
		}
	}
	step := medianStep(a.ptsList)
	if r.FPS == 0 && step > 0 {
		r.FPS = float64(rtpClock) / float64(step)
	}
	r.GOPFrames, r.VariableGOP = gopOf(a.keys, a.frames)
	if seconds := float64(a.maxPTS-minOf(a.ptsList)+step) / rtpClock; seconds > 0 && step > 0 {
		r.BitrateKbps = int(float64(a.total) * 8 / seconds / 1000)
	} else if seconds := time.Since(a.first).Seconds(); seconds > 0 {
		r.BitrateKbps = int(float64(a.total) * 8 / seconds / 1000)
	}
	return r, nil
}

// gopOf is the longest distance between two key pictures among frames
// pictures, and whether the distances vary by more than 2. With fewer than
// two key pictures it is the longest run seen without one.
func gopOf(keys []int, frames int) (int, bool) {
	if len(keys) < 2 {
		if len(keys) == 0 {
			return frames, false
		}
		return max(keys[0], frames-keys[0]), false
	}
	lo, hi := frames, 0
	for i := 1; i < len(keys); i++ {
		d := keys[i] - keys[i-1]
		lo, hi = min(lo, d), max(hi, d)
	}
	return hi, len(keys) > 2 && hi-lo > 2
}

// medianStep is the median distance between the sorted picture times; 0
// with fewer than two.
func medianStep(pts []int64) int64 {
	if len(pts) < 2 {
		return 0
	}
	s := slices.Clone(pts)
	slices.Sort(s)
	var steps []int64
	for i := 1; i < len(s); i++ {
		if d := s[i] - s[i-1]; d > 0 {
			steps = append(steps, d)
		}
	}
	if len(steps) == 0 {
		return 0
	}
	slices.Sort(steps)
	return steps[len(steps)/2]
}

// minOf is the smallest of v; 0 for none.
func minOf(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	return slices.Min(v)
}
