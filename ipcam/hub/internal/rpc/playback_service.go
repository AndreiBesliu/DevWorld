package rpc

import (
	"context"
	"errors"
	"io"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/playback"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rtcbridge"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

// playbackService serves PlaybackService from the player. A playback
// belongs to the session that opened it; outside a session (the loopback
// listener) to the local device, which cannot read ranges: ReadRange needs
// a bulk channel.
type playbackService struct {
	p   *playback.Player
	db  *catalog.DB
	now func() time.Time
}

var _ hubv1connect.PlaybackServiceHandler = playbackService{}

// localOwner owns the playbacks opened outside a session.
const localOwner = "local"

func playbackOwner(ctx context.Context) string {
	if s, ok := session.FromContext(ctx); ok {
		return s.ID()
	}
	return localOwner
}

// playbackError is the Connect error of a player's error; others pass on.
func playbackError(err error) error {
	var code connect.Code
	reason := commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED
	switch {
	case errors.Is(err, playback.ErrPlaybackNotFound):
		code, reason = connect.CodeNotFound, commonv1.ErrorReason_ERROR_REASON_PLAYBACK_NOT_FOUND
	case errors.Is(err, playback.ErrNothingRecorded):
		code, reason = connect.CodeNotFound, commonv1.ErrorReason_ERROR_REASON_NOTHING_RECORDED
	case errors.Is(err, playback.ErrSegmentGone):
		code, reason = connect.CodeNotFound, commonv1.ErrorReason_ERROR_REASON_PLAYBACK_NOT_FOUND
	case errors.Is(err, playback.ErrTooMany):
		code = connect.CodeResourceExhausted
	default:
		return err
	}
	cerr, _ := newError(code, reason, err)
	return cerr
}

func (s playbackService) OpenPlayback(ctx context.Context, req *connect.Request[hubv1.OpenPlaybackRequest]) (*connect.Response[hubv1.OpenPlaybackResponse], error) {
	cam := req.Msg.GetCameraId()
	o, err := s.p.Open(ctx, playbackOwner(ctx), cam, req.Msg.GetAt().AsTime())
	if err != nil {
		return nil, playbackError(err)
	}
	e := audit.Event{AtMs: s.now().UnixMilli(), DeviceID: actor(ctx), Action: "playback.open", Target: cam,
		Details: &hubv1.PlaybackOpened{Range: msRange(o.FromMs, o.ToMs)}}
	if err := audit.Append(context.WithoutCancel(ctx), s.db, e); err != nil {
		// P5: a playback that cannot be audited is not served.
		_ = s.p.Close(o.ID, playbackOwner(ctx))
		return nil, err
	}
	return connect.NewResponse(&hubv1.OpenPlaybackResponse{PlaybackId: o.ID, Playlist: o.Playlist, StartOffset: durationpb.New(o.StartOffset)}), nil
}

func (s playbackService) GetPlaylist(ctx context.Context, req *connect.Request[hubv1.GetPlaylistRequest]) (*connect.Response[hubv1.GetPlaylistResponse], error) {
	pl, ended, err := s.p.Playlist(ctx, req.Msg.GetPlaybackId(), playbackOwner(ctx))
	if err != nil {
		return nil, playbackError(err)
	}
	return connect.NewResponse(&hubv1.GetPlaylistResponse{Playlist: pl, Ended: ended}), nil
}

func (s playbackService) ReadRange(ctx context.Context, req *connect.Request[hubv1.ReadRangeRequest]) (*connect.Response[hubv1.ReadRangeResponse], error) {
	w := &lazyBulk{ctx: ctx}
	n, err := s.p.ReadRange(ctx, req.Msg.GetPlaybackId(), playbackOwner(ctx), req.Msg.GetUri(), req.Msg.GetOffset(), req.Msg.GetLength(), w)
	if err == nil {
		err = w.Close() // a failed read's channel ends at once with the call
	}
	if err != nil {
		return nil, playbackError(err)
	}
	return connect.NewResponse(&hubv1.ReadRangeResponse{Length: n}), nil
}

func (s playbackService) ClosePlayback(ctx context.Context, req *connect.Request[hubv1.ClosePlaybackRequest]) (*connect.Response[hubv1.ClosePlaybackResponse], error) {
	if err := s.p.Close(req.Msg.GetPlaybackId(), playbackOwner(ctx)); err != nil {
		return nil, playbackError(err)
	}
	return connect.NewResponse(&hubv1.ClosePlaybackResponse{}), nil
}

// lazyBulk opens the call's bulk channel on its first write, so that a
// refused read or one past the file's end opens none.
type lazyBulk struct {
	ctx context.Context //nolint:containedctx // the call's, to open its channel
	w   io.WriteCloser
}

func (l *lazyBulk) Write(p []byte) (int, error) {
	if l.w == nil {
		w, err := rtcbridge.BulkFromContext(l.ctx)
		if err != nil {
			return 0, err
		}
		l.w = w
	}
	return l.w.Write(p)
}

func (l *lazyBulk) Close() error {
	if l.w == nil {
		return nil
	}
	return l.w.Close()
}
