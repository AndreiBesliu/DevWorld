package rpc

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

// liveService serves LiveService on a session's data channel: its calls
// change that session's slots (§7.8).
type liveService struct {
	db  *catalog.DB
	now func() time.Time
	log *slog.Logger
}

var _ hubv1connect.LiveServiceHandler = liveService{}

// liveSession is the call's session, or unimplemented off the data channel.
func liveSession(ctx context.Context) (*session.Session, error) {
	s, ok := session.FromContext(ctx)
	if !ok {
		cerr, _ := newError(connect.CodeUnimplemented, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED,
			errors.New("LiveService is served on the data channel only"))
		return nil, cerr
	}
	return s, nil
}

func (l liveService) SetView(ctx context.Context, req *connect.Request[hubv1.SetViewRequest]) (*connect.Response[hubv1.SetViewResponse], error) {
	s, err := liveSession(ctx)
	if err != nil {
		return nil, err
	}
	epochs, started, err := s.SetView(ctx, req.Msg.GetSlots())
	if err != nil {
		return nil, err
	}
	l.auditViews(ctx, s, started)
	return connect.NewResponse(&hubv1.SetViewResponse{Slots: epochs}), nil
}

// auditViews records live.view for each camera a slot started showing. The
// view is already on: a failed write is logged, not returned.
func (l liveService) auditViews(ctx context.Context, s *session.Session, cams []string) {
	if l.db == nil || len(cams) == 0 {
		return
	}
	device := audit.LocalDevice
	if g, ok := s.Grant(); ok {
		device = g.DeviceID
	}
	for _, cam := range cams {
		e := audit.Event{AtMs: l.now().UnixMilli(), DeviceID: device, Action: "live.view", Target: cam}
		if err := audit.Append(context.WithoutCancel(ctx), l.db, e); err != nil {
			l.log.LogAttrs(ctx, slog.LevelWarn, "audit of a live view failed", slog.String("camera_id", cam),
				slog.String("error", err.Error()))
		}
	}
}

func (liveService) Negotiate(ctx context.Context, req *connect.Request[hubv1.NegotiateRequest]) (*connect.Response[hubv1.NegotiateResponse], error) {
	s, err := liveSession(ctx)
	if err != nil {
		return nil, err
	}
	answer, sig, err := s.Negotiate(ctx, req.Msg.GetOfferSdp())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.NegotiateResponse{AnswerSdp: answer, Signature: sig}), nil
}

func (liveService) WatchLiveEvents(ctx context.Context, _ *connect.Request[hubv1.WatchLiveEventsRequest], out *connect.ServerStream[hubv1.WatchLiveEventsResponse]) error {
	s, err := liveSession(ctx)
	if err != nil {
		return err
	}
	events, cancel := s.Watch()
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			if err := out.Send(ev); err != nil {
				return err
			}
		}
	}
}
