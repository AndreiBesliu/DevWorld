package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/playback"
)

// The catalog's limits (§8.5 step 1).
const (
	// maxTimeline is the longest range GetTimeline answers (HUB-20).
	maxTimeline = 7 * 24 * time.Hour
	// thumbNear is how far from the asked time a thumbnail may be.
	thumbNear = 5 * time.Minute
	// maxThumbBytes bounds a thumbnail read from the disk.
	maxThumbBytes = 512 << 10
	// maxEventOffset bounds ListEvents' paging.
	maxEventOffset = 1 << 20
)

// catalogService serves CatalogService from the catalog, the open
// segments (through the player) and the thumbnails' directory.
type catalogService struct {
	db        *catalog.DB
	player    *playback.Player // nil: no open spans
	thumbsDir string
}

var _ hubv1connect.CatalogServiceHandler = catalogService{}

// errBadRange is a range that ends before it starts, or is too long.
var errBadRange = errors.New("rpc: the range must end after it starts, at most 7 days later")

// rangeMs is a request's range in ms, refused when it is empty or longer
// than limit (0: no limit).
func rangeMs(r *commonv1.TimeRange, limit time.Duration) (from, to int64, err error) {
	from, to = r.GetStart().AsTime().UnixMilli(), r.GetEnd().AsTime().UnixMilli()
	if to <= from || (limit > 0 && to-from > limit.Milliseconds()) {
		cerr, _ := newError(connect.CodeInvalidArgument, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errBadRange)
		return 0, 0, cerr
	}
	return from, to, nil
}

func msRange(from, to int64) *commonv1.TimeRange {
	return &commonv1.TimeRange{Start: timestamppb.New(timeFromMs(from)), End: timestamppb.New(timeFromMs(to))}
}

var gapReasons = map[catalog.GapReason]hubv1.GapReason{
	catalog.GapCameraOffline: hubv1.GapReason_GAP_REASON_CAMERA_OFFLINE,
	catalog.GapHubStopped:    hubv1.GapReason_GAP_REASON_HUB_STOPPED,
	catalog.GapRestart:       hubv1.GapReason_GAP_REASON_RESTART,
	catalog.GapDiskFull:      hubv1.GapReason_GAP_REASON_DISK_FULL,
	catalog.GapCard:          hubv1.GapReason_GAP_REASON_CARD,
	catalog.GapDeleted:       hubv1.GapReason_GAP_REASON_DELETED,
}

func cameraEvent(e catalog.Event) *hubv1.CameraEvent {
	out := &hubv1.CameraEvent{Id: e.ID, CameraId: e.Cam, Kind: e.Kind, Start: timestamppb.New(timeFromMs(e.StartMs))}
	if e.EndMs > 0 {
		out.End = timestamppb.New(timeFromMs(e.EndMs))
	}
	return out
}

func (s catalogService) GetTimeline(ctx context.Context, req *connect.Request[hubv1.GetTimelineRequest]) (*connect.Response[hubv1.GetTimelineResponse], error) {
	from, to, err := rangeMs(req.Msg.GetRange(), maxTimeline)
	if err != nil {
		return nil, err
	}
	cam := req.Msg.GetCameraId()
	tl, err := s.db.Timeline(ctx, cam, from, to)
	if err != nil {
		return nil, err
	}
	resp := &hubv1.GetTimelineResponse{}
	var lastEnd int64
	for _, sp := range tl.Spans {
		resp.Spans = append(resp.Spans, &hubv1.RecordedSpan{SegmentId: sp.ID, Range: msRange(sp.StartMs, sp.EndMs), Codec: sp.Codec, HasEvent: sp.HasEvent})
		lastEnd = max(lastEnd, sp.EndMs)
	}
	if s.player != nil {
		if start, end, ok := s.player.OpenSpan(cam); ok {
			start, end = max(start, from, lastEnd), min(end, to)
			if end > start {
				resp.Spans = append(resp.Spans, &hubv1.RecordedSpan{Range: msRange(start, end), Open: true})
			}
		}
	}
	for _, g := range tl.Gaps {
		resp.Gaps = append(resp.Gaps, &hubv1.TimelineGap{Range: msRange(g.StartMs, g.EndMs), Reason: gapReasons[g.Reason]})
	}
	for _, e := range tl.Events {
		resp.Events = append(resp.Events, cameraEvent(e))
	}
	for _, th := range tl.Thumbs {
		resp.Thumbnails = append(resp.Thumbnails, &hubv1.ThumbnailRef{Id: th.ID, At: timestamppb.New(timeFromMs(th.AtMs))})
	}
	return connect.NewResponse(resp), nil
}

func (s catalogService) ListEvents(ctx context.Context, req *connect.Request[hubv1.ListEventsRequest]) (*connect.Response[hubv1.ListEventsResponse], error) {
	from, to, err := rangeMs(req.Msg.GetRange(), 0)
	if err != nil {
		return nil, err
	}
	var offset uint64
	if tok := req.Msg.GetPage().GetPageToken(); tok != "" {
		if offset, err = decodePageToken(tok); err != nil || offset > maxEventOffset {
			cerr, _ := newError(connect.CodeInvalidArgument, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errBadPageToken)
			return nil, cerr
		}
	}
	// The page size is 1..500, validated.
	size := int(req.Msg.GetPage().GetPageSize())
	events, err := s.db.EventsBetween(ctx, req.Msg.GetCameraId(), from, to, int(offset), size+1) //nolint:gosec // G115: at most maxEventOffset
	if err != nil {
		return nil, err
	}
	resp := &hubv1.ListEventsResponse{Page: &commonv1.PageResponse{}}
	if len(events) > size {
		events = events[:size]
		resp.Page.NextPageToken = encodePageToken(offset + uint64(size)) //nolint:gosec // G115: size ≥ 1
	}
	for _, e := range events {
		resp.Events = append(resp.Events, cameraEvent(e))
	}
	return connect.NewResponse(resp), nil
}

// errNoThumbnail is a time with no thumbnail near it.
var errNoThumbnail = errors.New("rpc: no thumbnail within 5 minutes")

func (s catalogService) GetThumbnail(ctx context.Context, req *connect.Request[hubv1.GetThumbnailRequest]) (*connect.Response[hubv1.GetThumbnailResponse], error) {
	at := req.Msg.GetAt().AsTime().UnixMilli()
	th, ok, err := s.db.NearestThumbnail(ctx, req.Msg.GetCameraId(), at, thumbNear.Milliseconds())
	if err != nil {
		return nil, err
	}
	if !ok {
		cerr, _ := newError(connect.CodeNotFound, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errNoThumbnail)
		return nil, cerr
	}
	jpeg, err := s.readThumb(th.Path)
	if errors.Is(err, fs.ErrNotExist) {
		cerr, _ := newError(connect.CodeNotFound, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errNoThumbnail)
		return nil, cerr
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.GetThumbnailResponse{Id: th.ID, At: timestamppb.New(timeFromMs(th.AtMs)), Jpeg: jpeg}), nil
}

// readThumb reads a thumbnail's JPEG, at most maxThumbBytes; its error
// names no path.
func (s catalogService) readThumb(rel string) ([]byte, error) {
	local := filepath.FromSlash(rel)
	if s.thumbsDir == "" || !filepath.IsLocal(local) {
		return nil, fs.ErrNotExist
	}
	f, err := os.Open(filepath.Join(s.thumbsDir, local)) //nolint:gosec // G304: a local path under thumbs/, from the catalog
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, errors.New("rpc: a thumbnail is unreadable")
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxThumbBytes+1))
	if err != nil {
		return nil, errors.New("rpc: a thumbnail is unreadable")
	}
	if len(b) > maxThumbBytes {
		return nil, fmt.Errorf("rpc: a thumbnail of more than %d bytes", maxThumbBytes)
	}
	return b, nil
}
