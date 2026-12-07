package rpc

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recording"
)

// recordingService serves RecordingService over recording.Manager (F1-04).
// Each change carries expected_config_revision (CTR-17) and is audited
// with the session's device.
type recordingService struct {
	m   *recording.Manager
	now func() time.Time
	ids *idempotency
}

var _ hubv1connect.RecordingServiceHandler = (*recordingService)(nil)

// recordingError gives the manager's errors their Connect codes.
func recordingError(err error) error {
	switch {
	case errors.Is(err, recording.ErrUnknownCamera):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, recording.ErrUnknownPass):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return err
}

func (s *recordingService) GetRecordingConfig(ctx context.Context, req *connect.Request[hubv1.GetRecordingConfigRequest]) (*connect.Response[hubv1.GetRecordingConfigResponse], error) {
	resp, err := s.m.GetRecordingConfig(ctx, req.Msg.GetCameraId())
	if err != nil {
		return nil, recordingError(err)
	}
	return connect.NewResponse(resp), nil
}

func (s *recordingService) SetRecordingMode(ctx context.Context, req *connect.Request[hubv1.SetRecordingModeRequest]) (*connect.Response[hubv1.SetRecordingModeResponse], error) {
	resp, err := s.ids.do(req.Spec().Procedure, req.Msg.GetIdempotencyKey(), s.now(), func() (proto.Message, error) {
		return s.m.SetRecordingMode(ctx, actor(ctx), req.Msg.GetExpectedConfigRevision(), req.Msg)
	})
	if err != nil {
		return nil, recordingError(err)
	}
	return connect.NewResponse(resp.(*hubv1.SetRecordingModeResponse)), nil //nolint:forcetypeassert // do returns what fn returned
}

func (s *recordingService) GetStorageStatus(ctx context.Context, _ *connect.Request[hubv1.GetStorageStatusRequest]) (*connect.Response[hubv1.GetStorageStatusResponse], error) {
	resp, err := s.m.GetStorageStatus(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *recordingService) SetLocalRetention(ctx context.Context, req *connect.Request[hubv1.SetLocalRetentionRequest]) (*connect.Response[hubv1.SetLocalRetentionResponse], error) {
	resp, err := s.ids.do(req.Spec().Procedure, req.Msg.GetIdempotencyKey(), s.now(), func() (proto.Message, error) {
		rev, err := s.m.SetLocalRetention(ctx, actor(ctx), req.Msg.GetExpectedConfigRevision(), req.Msg.GetRetention(), req.Msg.GetWhenFull())
		if err != nil {
			return nil, err
		}
		return &hubv1.SetLocalRetentionResponse{ConfigRevision: rev}, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp.(*hubv1.SetLocalRetentionResponse)), nil //nolint:forcetypeassert // do returns what fn returned
}

func (s *recordingService) AcknowledgeSdCardWarning(ctx context.Context, req *connect.Request[hubv1.AcknowledgeSdCardWarningRequest]) (*connect.Response[hubv1.AcknowledgeSdCardWarningResponse], error) {
	rev, err := s.m.AcknowledgeSdCardWarning(ctx, actor(ctx), req.Msg.GetExpectedConfigRevision())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.AcknowledgeSdCardWarningResponse{ConfigRevision: rev}), nil
}

func (s *recordingService) ConfirmRetention(ctx context.Context, req *connect.Request[hubv1.ConfirmRetentionRequest]) (*connect.Response[hubv1.ConfirmRetentionResponse], error) {
	if err := s.m.ConfirmRetentionAudited(ctx, actor(ctx), req.Msg.GetPassId()); err != nil {
		return nil, recordingError(err)
	}
	return connect.NewResponse(&hubv1.ConfirmRetentionResponse{}), nil
}

// idempotency remembers the first answer of each idempotency key for
// idempotencyTTL (CTR-11), in memory, per procedure. Calls with a key run
// one at a time, so that two repeats at once apply once.
type idempotency struct {
	mu   sync.Mutex
	done map[string]idempotentResult
}

type idempotentResult struct {
	resp    proto.Message
	expires time.Time
}

func newIdempotency() *idempotency { return &idempotency{done: map[string]idempotentResult{}} }

// do runs fn, or returns the answer of the key's first successful call.
func (i *idempotency) do(procedure, key string, now time.Time, fn func() (proto.Message, error)) (proto.Message, error) {
	if key == "" {
		return fn()
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for k, a := range i.done {
		if !now.Before(a.expires) {
			delete(i.done, k)
		}
	}
	k := procedure + "\x00" + key
	if a, ok := i.done[k]; ok {
		return proto.Clone(a.resp), nil
	}
	resp, err := fn()
	if err != nil {
		return nil, err
	}
	i.done[k] = idempotentResult{resp: proto.Clone(resp), expires: now.Add(idempotencyTTL)}
	return resp, nil
}
