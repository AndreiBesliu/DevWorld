package cameras

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
)

// Axes are a PTZ head's axes.
type Axes struct{ Pan, Tilt, Zoom bool }

// any reports whether a holds an axis.
func (a Axes) any() bool { return a.Pan || a.Tilt || a.Zoom }

// PTZCaps is what ProbePTZ learned of a camera's head: the axes its node
// announces, the axes a move confirmed, and its presets' limit.
// NeedsPermission is a probe that did not move the camera, so confirmed
// nothing.
type PTZCaps struct {
	Announced, Confirmed Axes
	MaxPresets           int
	NeedsPermission      bool
}

// The PTZ errors.
var (
	// ErrPTZNotSupported is a move on an axis that no probe confirmed:
	// it is never sent to the camera (FLW-09).
	ErrPTZNotSupported = errors.New("cameras: the camera's PTZ does not support this move")
)

// The PTZ probe's move: a velocity for a short time on each axis, then a
// move back.
const (
	probeSpeed = 0.5
	probeMove  = 300 * time.Millisecond
	// moveEpsilon is the least change of position that confirms an axis.
	moveEpsilon = 1e-3
)

// ProbePTZ reads the axes that the camera's PTZ node announces, and with
// allowMotion moves each one for 300 ms and back, confirming it only when
// GetStatus shows its position changed. A camera without PTZ gives empty
// caps and no error.
func ProbePTZ(ctx context.Context, c *onvif.Client, profile string, allowMotion bool) (PTZCaps, error) {
	nodes, err := c.PTZNodes(ctx)
	if errors.Is(err, onvif.ErrNotSupported) {
		return PTZCaps{}, nil
	}
	if err != nil {
		return PTZCaps{}, err
	}
	var caps PTZCaps
	for _, n := range nodes {
		caps.Announced.Pan = caps.Announced.Pan || n.PanTilt
		caps.Announced.Tilt = caps.Announced.Tilt || n.PanTilt
		caps.Announced.Zoom = caps.Announced.Zoom || n.Zoom
		caps.MaxPresets = max(caps.MaxPresets, n.MaxPresets)
	}
	if !caps.Announced.any() {
		return caps, nil
	}
	if !allowMotion {
		caps.NeedsPermission = true
		return caps, nil
	}
	type axis struct {
		on  bool
		v   onvif.Velocity
		pos func(onvif.PTZStatus) float64
		set func(*Axes)
	}
	for _, a := range []axis{
		{caps.Announced.Pan, onvif.Velocity{Pan: probeSpeed}, func(s onvif.PTZStatus) float64 { return s.Pan }, func(x *Axes) { x.Pan = true }},
		{caps.Announced.Tilt, onvif.Velocity{Tilt: probeSpeed}, func(s onvif.PTZStatus) float64 { return s.Tilt }, func(x *Axes) { x.Tilt = true }},
		{caps.Announced.Zoom, onvif.Velocity{Zoom: probeSpeed}, func(s onvif.PTZStatus) float64 { return s.Zoom }, func(x *Axes) { x.Zoom = true }},
	} {
		if !a.on {
			continue
		}
		moved, err := probeAxis(ctx, c, profile, a.v, a.pos)
		if err != nil {
			return caps, err
		}
		if moved {
			a.set(&caps.Confirmed)
		}
	}
	return caps, nil
}

// probeAxis moves the head at v for probeMove, stops it, and reports
// whether pos changed; then it moves back as far.
func probeAxis(ctx context.Context, c *onvif.Client, profile string, v onvif.Velocity, pos func(onvif.PTZStatus) float64) (bool, error) {
	before, err := c.PTZStatus(ctx, profile)
	if err != nil {
		return false, err
	}
	if err := timedMove(ctx, c, profile, v); err != nil {
		return false, err
	}
	after, err := c.PTZStatus(ctx, profile)
	if err != nil {
		return false, err
	}
	moved := math.Abs(pos(after)-pos(before)) > moveEpsilon
	if moved {
		back := onvif.Velocity{Pan: -v.Pan, Tilt: -v.Tilt, Zoom: -v.Zoom}
		if err := timedMove(ctx, c, profile, back); err != nil {
			return moved, err
		}
	}
	return moved, nil
}

// timedMove moves the head at v for probeMove, and always sends the Stop.
func timedMove(ctx context.Context, c *onvif.Client, profile string, v onvif.Velocity) error {
	moveErr := c.ContinuousMove(ctx, profile, v, time.Second)
	if moveErr == nil {
		select {
		case <-ctx.Done():
		case <-time.After(probeMove):
		}
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
	defer cancel()
	stopErr := c.Stop(stopCtx, profile)
	return errors.Join(moveErr, stopErr)
}

// stopTimeout bounds a Stop, which is sent even when the request that
// asked for the move has ended.
const stopTimeout = 5 * time.Second

// Mover sends one camera's PTZ commands, one at a time: a move is stopped
// by the hub at its timeout, whether or not the client sends Stop
// (HUB-10), and a move on an axis that the probe did not confirm is
// refused without a request to the camera (FLW-09).
type Mover struct {
	c         *onvif.Client
	profile   string
	confirmed Axes
	log       *slog.Logger

	mu    sync.Mutex
	gen   uint64 // the current move's number; a timer of an older one does nothing
	timer *time.Timer
	owner string // who started the armed move; "" for none or unknown
}

// NewMover is a Mover of the camera's head for profile, with the axes a
// probe confirmed; log gets a failed automatic Stop.
func NewMover(c *onvif.Client, profile string, confirmed Axes, log *slog.Logger) *Mover {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Mover{c: c, profile: profile, confirmed: confirmed, log: log}
}

// Move starts a move at v and arms the automatic Stop at timeout; a Move
// before it fires re-arms it.
func (m *Mover) Move(ctx context.Context, v onvif.Velocity, timeout time.Duration) error {
	return m.MoveOwned(ctx, "", v, timeout)
}

// MoveOwned is Move on behalf of owner (a live session), whose StopOwned
// stops the head while this move is the armed one (X4).
func (m *Mover) MoveOwned(ctx context.Context, owner string, v onvif.Velocity, timeout time.Duration) error {
	if (v.Pan != 0 && !m.confirmed.Pan) || (v.Tilt != 0 && !m.confirmed.Tilt) || (v.Zoom != 0 && !m.confirmed.Zoom) {
		return ErrPTZNotSupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disarm()
	if err := m.c.ContinuousMove(ctx, m.profile, v, timeout); err != nil {
		// The camera may have taken the move and lost the reply, and the
		// previous move's Stop is disarmed: stop the head now (HUB-10).
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
		if serr := m.c.Stop(sctx, m.profile); serr != nil {
			m.log.LogAttrs(sctx, slog.LevelWarn, "ptz stop after a failed move failed", slog.String("error", serr.Error()))
		}
		cancel()
		return err
	}
	gen := m.gen
	m.owner = owner
	m.timer = time.AfterFunc(timeout, func() { m.autoStop(gen) })
	return nil
}

// StopOwned stops the head at once when the armed move is owner's; it does
// nothing when another move or none is armed.
func (m *Mover) StopOwned(ctx context.Context, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner == "" || m.timer == nil || m.owner != owner {
		return nil
	}
	m.disarm()
	return m.c.Stop(ctx, m.profile)
}

// Stop stops the head and disarms the automatic Stop.
func (m *Mover) Stop(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disarm()
	return m.c.Stop(ctx, m.profile)
}

// disarm cancels the armed Stop and starts a new generation. m.mu is held.
func (m *Mover) disarm() {
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.owner = ""
	m.gen++
}

// autoStop is the armed Stop of move gen: it stops the head unless a newer
// Move or a Stop came since.
func (m *Mover) autoStop(gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if gen != m.gen {
		return
	}
	m.timer = nil
	m.owner = ""
	m.gen++
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if err := m.c.Stop(ctx, m.profile); err != nil {
		m.log.Warn("ptz auto-stop failed", "camera", m.c.Cam().ID, "reason", onvif.Reason(err))
	}
}
