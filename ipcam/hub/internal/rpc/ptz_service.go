package rpc

import (
	"context"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

// defaultMoveTimeout is a ContinuousMove's timeout when the request gives
// none: the hub stops the head then (HUB-10).
const defaultMoveTimeout = time.Second

// ptzService serves PtzService over cameras.Service: only the axes a
// probe confirmed move (FLW-09).
type ptzService struct{ c *cameras.Service }

var _ hubv1connect.PtzServiceHandler = ptzService{}

func (s ptzService) GetPtzCapabilities(ctx context.Context, req *connect.Request[hubv1.GetPtzCapabilitiesRequest]) (*connect.Response[hubv1.GetPtzCapabilitiesResponse], error) {
	caps, err := s.c.PTZCaps(ctx, req.Msg.GetCameraId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.GetPtzCapabilitiesResponse{Caps: caps}), nil
}

func (s ptzService) ContinuousMove(ctx context.Context, req *connect.Request[hubv1.ContinuousMoveRequest]) (*connect.Response[hubv1.ContinuousMoveResponse], error) {
	v := req.Msg.GetVelocity()
	timeout := defaultMoveTimeout
	if req.Msg.GetTimeout() != nil {
		timeout = req.Msg.GetTimeout().AsDuration()
	}
	owner := ""
	if ss, ok := session.FromContext(ctx); ok {
		owner = ss.ID()
	}
	if err := s.c.Move(ctx, req.Msg.GetCameraId(), owner,
		onvif.Velocity{Pan: float64(v.GetPan()), Tilt: float64(v.GetTilt()), Zoom: float64(v.GetZoom())}, timeout); err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.ContinuousMoveResponse{}), nil
}

func (s ptzService) Stop(ctx context.Context, req *connect.Request[hubv1.StopRequest]) (*connect.Response[hubv1.StopResponse], error) {
	if err := s.c.StopPTZ(ctx, req.Msg.GetCameraId()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.StopResponse{}), nil
}

func (s ptzService) ListPresets(ctx context.Context, req *connect.Request[hubv1.ListPresetsRequest]) (*connect.Response[hubv1.ListPresetsResponse], error) {
	ps, err := s.c.Presets(ctx, req.Msg.GetCameraId())
	if err != nil {
		return nil, err
	}
	out := make([]*hubv1.Preset, 0, len(ps))
	for _, p := range ps {
		out = append(out, &hubv1.Preset{Id: p.Token, Name: p.Name})
	}
	return connect.NewResponse(&hubv1.ListPresetsResponse{Presets: out}), nil
}

func (s ptzService) GotoPreset(ctx context.Context, req *connect.Request[hubv1.GotoPresetRequest]) (*connect.Response[hubv1.GotoPresetResponse], error) {
	if err := s.c.GotoPreset(ctx, req.Msg.GetCameraId(), req.Msg.GetPresetId()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.GotoPresetResponse{}), nil
}

func (s ptzService) SetPreset(ctx context.Context, req *connect.Request[hubv1.SetPresetRequest]) (*connect.Response[hubv1.SetPresetResponse], error) {
	tok, err := s.c.SetPreset(ctx, req.Msg.GetCameraId(), req.Msg.GetName())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.SetPresetResponse{Preset: &hubv1.Preset{Id: tok, Name: req.Msg.GetName()}}), nil
}

func (s ptzService) RemovePreset(ctx context.Context, req *connect.Request[hubv1.RemovePresetRequest]) (*connect.Response[hubv1.RemovePresetResponse], error) {
	if err := s.c.RemovePreset(ctx, req.Msg.GetCameraId(), req.Msg.GetPresetId()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.RemovePresetResponse{}), nil
}
