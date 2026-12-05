package rpc

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

type auditService struct{ db *catalog.DB }

var _ hubv1connect.AuditServiceHandler = (*auditService)(nil)

// errBadPageToken is a page token that this hub did not write.
var errBadPageToken = errors.New("rpc: bad page token")

func (s *auditService) ListAuditEvents(ctx context.Context, req *connect.Request[hubv1.ListAuditEventsRequest]) (*connect.Response[hubv1.ListAuditEventsResponse], error) {
	after := req.Msg.GetAfterSeq()
	if tok := req.Msg.GetPage().GetPageToken(); tok != "" {
		var err error
		if after, err = decodePageToken(tok); err != nil {
			cerr, _ := newError(connect.CodeInvalidArgument, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, err)
			return nil, cerr
		}
	}
	if after > math.MaxInt64 {
		after = math.MaxInt64
	}
	size := int(req.Msg.GetPage().GetPageSize()) // 1..500, validated
	rows, err := audit.List(ctx, s.db, int64(after), size+1)
	if err != nil {
		return nil, err
	}
	resp := &hubv1.ListAuditEventsResponse{Page: &commonv1.PageResponse{}}
	if len(rows) > size {
		rows = rows[:size]
		resp.Page.NextPageToken = encodePageToken(uint64(rows[size-1].Seq)) //nolint:gosec // G115: seq ≥ 1
	}
	for _, r := range rows {
		resp.Events = append(resp.Events, &hubv1.AuditEvent{
			Seq:      uint64(r.Seq), //nolint:gosec // G115: seq ≥ 1
			At:       timestamppb.New(timeFromMs(r.AtMs)),
			DeviceId: r.DeviceID, Action: r.Action, Target: r.Target, Details: r.Details,
		})
	}
	return connect.NewResponse(resp), nil
}

// pageTokenVersion starts every audit page token, so that a later format
// can tell its tokens apart.
const pageTokenVersion = 1

func encodePageToken(seq uint64) string {
	b := binary.BigEndian.AppendUint64([]byte{pageTokenVersion}, seq)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodePageToken(tok string) (uint64, error) {
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil || len(b) != 9 || b[0] != pageTokenVersion {
		return 0, errBadPageToken
	}
	return binary.BigEndian.Uint64(b[1:]), nil
}
