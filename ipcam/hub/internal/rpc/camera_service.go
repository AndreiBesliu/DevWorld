package rpc

import (
	"context"

	"connectrpc.com/connect"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

// cameraService serves CameraService over cameras.Service. No response
// holds a camera's password (HUB-03, FLW-07).
type cameraService struct{ c *cameras.Service }

var _ hubv1connect.CameraServiceHandler = cameraService{}

// actor is the device of a request: the session's granted device, or the
// hub itself for a call on the loopback listener.
func actor(ctx context.Context) string {
	if s, ok := session.FromContext(ctx); ok {
		if g, ok := s.Grant(); ok {
			return g.DeviceID
		}
	}
	return audit.LocalDevice
}

func (s cameraService) AddCamera(ctx context.Context, req *connect.Request[hubv1.AddCameraRequest]) (*connect.Response[hubv1.AddCameraResponse], error) {
	cam, rev, err := s.c.Add(ctx, actor(ctx), req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.AddCameraResponse{Camera: cam, ConfigRevision: rev}), nil
}

func (s cameraService) ProbeCamera(ctx context.Context, req *connect.Request[hubv1.ProbeCameraRequest],
	stream *connect.ServerStream[hubv1.ProbeCameraResponse],
) error {
	return s.c.Probe(ctx, req.Msg.GetCameraId(), req.Msg.GetAllowMotion(), stream.Send)
}

func (s cameraService) ApplyStreamProfile(ctx context.Context, req *connect.Request[hubv1.ApplyStreamProfileRequest]) (*connect.Response[hubv1.ApplyStreamProfileResponse], error) {
	info, rev, err := s.c.ApplyStreamProfile(ctx, actor(ctx), req.Msg.GetCameraId(), req.Msg.GetConsent(), req.Msg.GetExpectedConfigRevision())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.ApplyStreamProfileResponse{Stream: info, ConfigRevision: rev}), nil
}

func (s cameraService) ListCameras(ctx context.Context, _ *connect.Request[hubv1.ListCamerasRequest]) (*connect.Response[hubv1.ListCamerasResponse], error) {
	cams, err := s.c.List(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.ListCamerasResponse{Cameras: cams}), nil
}

func (s cameraService) GetCamera(ctx context.Context, req *connect.Request[hubv1.GetCameraRequest]) (*connect.Response[hubv1.GetCameraResponse], error) {
	cam, err := s.c.Get(ctx, req.Msg.GetCameraId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.GetCameraResponse{Camera: cam}), nil
}

func (s cameraService) UpdateCamera(ctx context.Context, req *connect.Request[hubv1.UpdateCameraRequest]) (*connect.Response[hubv1.UpdateCameraResponse], error) {
	cam, rev, err := s.c.Update(ctx, actor(ctx), req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.UpdateCameraResponse{Camera: cam, ConfigRevision: rev}), nil
}

func (s cameraService) RemoveCamera(ctx context.Context, req *connect.Request[hubv1.RemoveCameraRequest]) (*connect.Response[hubv1.RemoveCameraResponse], error) {
	rev, err := s.c.Remove(ctx, actor(ctx), req.Msg.GetCameraId(), req.Msg.GetExpectedConfigRevision())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.RemoveCameraResponse{ConfigRevision: rev}), nil
}

func (s cameraService) GetSnapshot(ctx context.Context, req *connect.Request[hubv1.GetSnapshotRequest]) (*connect.Response[hubv1.GetSnapshotResponse], error) {
	jpeg, err := s.c.Snapshot(ctx, req.Msg.GetCameraId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.GetSnapshotResponse{Jpeg: jpeg}), nil
}

func (s cameraService) GetSecurityWarnings(ctx context.Context, req *connect.Request[hubv1.GetSecurityWarningsRequest]) (*connect.Response[hubv1.GetSecurityWarningsResponse], error) {
	ws, err := s.c.SecurityWarnings(ctx, req.Msg.GetCameraId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.GetSecurityWarningsResponse{Warnings: ws}), nil
}
