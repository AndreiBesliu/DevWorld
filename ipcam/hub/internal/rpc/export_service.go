package rpc

import (
	"context"
	"errors"
	"io"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/playback"
)

// exportService serves ExportService from the exporter. DownloadExport
// sends on the call's bulk channel, so only in a session.
type exportService struct {
	x   *playback.Exporter
	db  *catalog.DB
	now func() time.Time
	ids *idempotency
}

var _ hubv1connect.ExportServiceHandler = (*exportService)(nil)

// exportError is the Connect error of an exporter's error; others pass on.
func exportError(err error) error {
	var code connect.Code
	reason := commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED
	switch {
	case errors.Is(err, playback.ErrExportTooLarge):
		code, reason = connect.CodeFailedPrecondition, commonv1.ErrorReason_ERROR_REASON_EXPORT_TOO_LARGE
	case errors.Is(err, playback.ErrDiskFull):
		code, reason = connect.CodeResourceExhausted, commonv1.ErrorReason_ERROR_REASON_DISK_FULL
	case errors.Is(err, playback.ErrNothingRecorded):
		code, reason = connect.CodeNotFound, commonv1.ErrorReason_ERROR_REASON_NOTHING_RECORDED
	case errors.Is(err, playback.ErrExportNotFound):
		code = connect.CodeNotFound
	case errors.Is(err, playback.ErrExportNotReady):
		code = connect.CodeFailedPrecondition
	case errors.Is(err, playback.ErrTooManyExports):
		code = connect.CodeResourceExhausted
	default:
		return err
	}
	cerr, _ := newError(code, reason, err)
	return cerr
}

func (s *exportService) CreateExport(ctx context.Context, req *connect.Request[hubv1.CreateExportRequest]) (*connect.Response[hubv1.CreateExportResponse], error) {
	resp, err := s.ids.do(req.Spec().Procedure, req.Msg.GetIdempotencyKey(), s.now(), func() (proto.Message, error) {
		cam := req.Msg.GetCameraId()
		var from, to int64
		if ev := req.Msg.GetEventId(); ev != "" {
			evCam, f, t, err := s.x.EventRange(ctx, ev)
			if err != nil {
				return nil, err
			}
			if evCam != cam {
				return nil, playback.ErrExportNotFound
			}
			from, to = f, t
		} else {
			var err error
			if from, to, err = rangeMs(req.Msg.GetInterval(), 0); err != nil {
				return nil, err
			}
		}
		device := actor(ctx)
		// P5: the audit row is written before the export is queued; an
		// export that cannot be audited does not run.
		id, est, err := s.x.Create(ctx, device, cam, from, to, func(est int64) error {
			e := audit.Event{AtMs: s.now().UnixMilli(), DeviceID: device, Action: "export.create", Target: cam,
				Details: &hubv1.ExportCreated{Range: msRange(from, to), EstimatedBytes: est}}
			return audit.Append(context.WithoutCancel(ctx), s.db, e)
		})
		if err != nil {
			return nil, err
		}
		return &hubv1.CreateExportResponse{ExportId: id, EstimatedBytes: uint64(est)}, nil //nolint:gosec // G115: an estimate ≥ 0
	})
	if err != nil {
		return nil, exportError(err)
	}
	return connect.NewResponse(resp.(*hubv1.CreateExportResponse)), nil //nolint:forcetypeassert // do returns what fn returned
}

var exportStates = map[string]hubv1.ExportState{
	catalog.ExportQueued:  hubv1.ExportState_EXPORT_STATE_QUEUED,
	catalog.ExportRunning: hubv1.ExportState_EXPORT_STATE_RUNNING,
	catalog.ExportDone:    hubv1.ExportState_EXPORT_STATE_DONE,
	catalog.ExportFailed:  hubv1.ExportState_EXPORT_STATE_FAILED,
}

func (s *exportService) WatchExport(ctx context.Context, req *connect.Request[hubv1.WatchExportRequest], out *connect.ServerStream[hubv1.WatchExportResponse]) error {
	err := s.x.Watch(ctx, req.Msg.GetExportId(), func(p playback.ExportProgress) error {
		m := &hubv1.WatchExportResponse{State: exportStates[p.State],
			BytesWritten: uint64(max(0, p.Written)), EstimatedBytes: uint64(max(0, p.Estimate)), //nolint:gosec // G115: ≥ 0
			FileName: p.FileName, Actual: msRange(p.FromMs, p.ToMs)}
		if p.ExpiresMs > 0 {
			m.Expires = timestamppb.New(timeFromMs(p.ExpiresMs))
		}
		return out.Send(m)
	})
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil // the client left
	}
	if err != nil {
		return exportError(err)
	}
	return nil
}

// errOffsetPastEnd is a download from beyond the file's end.
var errOffsetPastEnd = errors.New("rpc: the offset is past the export's end")

func (s *exportService) DownloadExport(ctx context.Context, req *connect.Request[hubv1.DownloadExportRequest]) (*connect.Response[hubv1.DownloadExportResponse], error) {
	f, size, sum, err := s.x.Open(ctx, req.Msg.GetExportId())
	if err != nil {
		return nil, exportError(err)
	}
	defer func() { _ = f.Close() }()
	off := req.Msg.GetOffset()
	if off > size {
		cerr, _ := newError(connect.CodeInvalidArgument, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errOffsetPastEnd)
		return nil, cerr
	}
	w := &lazyBulk{ctx: ctx}
	n, err := io.Copy(w, io.NewSectionReader(f, off, size-off))
	if err == nil {
		err = w.Close() // a failed copy's channel ends at once with the call
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.DownloadExportResponse{Length: n, Sha256: sum}), nil
}
