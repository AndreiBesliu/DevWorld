package cameras

import (
	"context"
	"errors"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
)

// ptzHead is a camera's Mover and the client it moves with, kept while the
// camera is unchanged.
type ptzHead struct {
	mover   *Mover
	client  *onvif.Client
	profile string
	presets bool // a probe confirmed an axis and the node has presets
}

// head is camera id's PTZ head: ErrPTZNotSupported when no probe confirmed
// an axis, or with presets when the head has none.
func (s *Service) head(ctx context.Context, id string, presets bool) (*ptzHead, error) {
	s.mu.Lock()
	h, gen := s.heads[id], s.headGen[id]
	s.mu.Unlock()
	if h == nil {
		c, cr, err := s.load(ctx, id)
		if err != nil {
			return nil, err
		}
		conf := Axes{Pan: c.Caps.GetPtz().GetPan(), Tilt: c.Caps.GetPtz().GetTilt(), Zoom: c.Caps.GetPtz().GetZoom()}
		token := c.Streams[profileMain].Token
		if c.Source != sourceONVIF || !conf.any() || token == "" {
			return nil, ErrPTZNotSupported
		}
		cl := s.client(c, cr)
		h = &ptzHead{mover: NewMover(cl, token, conf, s.d.Log), client: cl, profile: token, presets: c.Caps.GetPtz().GetPresets()}
		s.mu.Lock()
		switch cur := s.heads[id]; {
		case cur != nil:
			h = cur
		case s.headGen[id] == gen:
			// No probe or change since the load: the head is current.
			s.heads[id] = h
		}
		s.mu.Unlock()
	}
	if presets && !h.presets {
		return nil, ErrPTZNotSupported
	}
	return h, nil
}

// forgetHead drops camera id's head, after a change of the camera.
func (s *Service) forgetHead(id string) {
	s.mu.Lock()
	delete(s.heads, id)
	s.headGen[id]++
	s.mu.Unlock()
}

// PTZCaps are camera id's confirmed PTZ capabilities (FLW-09).
func (s *Service) PTZCaps(ctx context.Context, id string) (*hubv1.PtzCapabilities, error) {
	cam, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if cam.GetCaps().GetPtz() == nil {
		return &hubv1.PtzCapabilities{}, nil
	}
	return cam.GetCaps().GetPtz(), nil
}

// Move starts a move of camera id at v, which the hub stops at timeout
// (HUB-10); an axis no probe confirmed is refused unsent.
func (s *Service) Move(ctx context.Context, id string, v onvif.Velocity, timeout time.Duration) error {
	h, err := s.head(ctx, id, false)
	if err != nil {
		return err
	}
	return ptzErr(h.mover.Move(ctx, v, timeout))
}

// StopPTZ stops camera id's head.
func (s *Service) StopPTZ(ctx context.Context, id string) error {
	h, err := s.head(ctx, id, false)
	if err != nil {
		return err
	}
	return ptzErr(h.mover.Stop(ctx))
}

// Presets are camera id's presets.
func (s *Service) Presets(ctx context.Context, id string) ([]onvif.Preset, error) {
	h, err := s.head(ctx, id, true)
	if err != nil {
		return nil, err
	}
	p, err := h.client.Presets(ctx, h.profile)
	return p, ptzErr(err)
}

// GotoPreset moves camera id to preset token.
func (s *Service) GotoPreset(ctx context.Context, id, token string) error {
	h, err := s.head(ctx, id, true)
	if err != nil {
		return err
	}
	return ptzErr(h.client.GotoPreset(ctx, h.profile, token))
}

// SetPreset saves camera id's position as preset name, and returns its
// token.
func (s *Service) SetPreset(ctx context.Context, id, name string) (string, error) {
	h, err := s.head(ctx, id, true)
	if err != nil {
		return "", err
	}
	tok, err := h.client.SetPreset(ctx, h.profile, name)
	return tok, ptzErr(err)
}

// RemovePreset deletes camera id's preset token.
func (s *Service) RemovePreset(ctx context.Context, id, token string) error {
	h, err := s.head(ctx, id, true)
	if err != nil {
		return err
	}
	return ptzErr(h.client.RemovePreset(ctx, h.profile, token))
}

// ptzErr is a PTZ call's error as this package's.
func ptzErr(err error) error {
	switch {
	case err == nil, errors.Is(err, ErrPTZNotSupported):
		return err
	case errors.Is(err, onvif.ErrNotSupported), errors.Is(err, onvif.ErrBadVelocity):
		return errors.Join(ErrPTZNotSupported, err)
	}
	return classify(err)
}
