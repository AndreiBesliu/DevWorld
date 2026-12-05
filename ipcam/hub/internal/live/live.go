// Package live is the hub's live ingest and fan-out (§4.3, §4.4, T48): one
// RTSP connection per camera and profile, whatever the number of viewers
// (HUB-01), always on while the camera is applied, with a 1→60 s backoff
// plus jitter (§13.2), and a cache of each stream's last GOP so that a new
// viewer starts at a keyframe at once (HUB-06, HUB-27). The engine is the
// Phase 0 (b) spike's gortsplib code; the rest of the hub sees only
// Gateway (ARH-05).
//
// A camera's address and credentials live only in memory: no log line,
// error or status holds them.
package live

import (
	"context"
	"errors"
	"time"
)

// The codecs a stream can carry.
const (
	CodecH264 = "h264"
	CodecH265 = "h265"
)

// Profile names a camera's stream: "main" or "sub".
type Profile string

// The profiles.
const (
	ProfileMain Profile = "main"
	ProfileSub  Profile = "sub"
)

// AccessUnit is one coded video frame. NALUs holds the NAL units without
// start codes, shared by the cache and every subscriber: read-only.
type AccessUnit struct {
	NALUs [][]byte
	// Key is an IDR (H.264) or a random access picture (H.265) that begins
	// with the parameter sets.
	Key bool
	// PTS is the presentation time on the connection's clock.
	PTS time.Duration
	// Seq counts the stream's access units across connections.
	Seq uint64
}

// Codec is what a stream carries, known once a connection played.
type Codec struct {
	// Name is CodecH264 or CodecH265; empty before the first connection.
	Name string
	// Profile is, for H.264, the profile-level-id as hex ("4d0028"); for
	// H.265, general_profile_idc and general_level_idc as hex ("017b").
	Profile string
}

// StreamSpec is a stream to keep connected. URL has no user info; User and
// Pass are added in memory when connecting.
type StreamSpec struct {
	CameraID   string
	Profile    Profile
	URL        string
	User, Pass string
}

// State is a stream's connection state.
type State string

// The states.
const (
	StateConnecting State = "connecting"
	StateLive       State = "live"
	StateDown       State = "down"
)

// StreamStatus is a stream's health (§13.1). It holds no address and no
// credential.
type StreamStatus struct {
	State        State
	FPS          float64
	BitrateKbps  float64
	LastKeyframe time.Time
	// LastError is the last connection's error, scrubbed of the URL and of
	// every IP address.
	LastError string
}

// Stream is a stream's fan-out.
type Stream interface {
	// Codec is what the stream carries now.
	Codec() Codec
	// FPS is the frame rate estimated from the stream, 0 until known.
	FPS() int
	// Subscribe returns the GOP since the last keyframe and a channel with
	// every following access unit. cancel closes the channel; it is safe
	// to call more than once. The channel survives the stream's
	// reconnections (the subscriber then waits for the next keyframe), and
	// closes when the stream is removed or its codec changes.
	Subscribe() (cached []AccessUnit, live <-chan AccessUnit, cancel func())
}

// Gateway is §4.4's live.Gateway. RestreamURL comes with the recorder
// (F1-04).
type Gateway interface {
	// Apply makes want the set of connected streams: new ones connect,
	// gone ones close, unchanged ones keep their connection.
	Apply(ctx context.Context, want []StreamSpec) error
	// Stream returns a camera profile's fan-out: ErrUnknownStream when it
	// is not applied.
	Stream(cam string, p Profile) (Stream, error)
	// Status is a stream's health, the zero StreamStatus when unknown.
	Status(cam string, p Profile) StreamStatus
	// Close closes every stream.
	Close()
}

// ErrUnknownStream means the camera profile is not applied.
var ErrUnknownStream = errors.New("live: no such stream")
