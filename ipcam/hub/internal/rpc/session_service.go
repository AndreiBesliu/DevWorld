package rpc

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

// sessionService serves SessionService on the data channel.
type sessionService struct{}

func (sessionService) Hello(ctx context.Context, req *connect.Request[hubv1.HelloRequest]) (*connect.Response[hubv1.HelloResponse], error) {
	s, ok := session.FromContext(ctx)
	if !ok {
		cerr, _ := newError(connect.CodeUnimplemented, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errors.New("Hello is served on the data channel only"))
		return nil, cerr
	}
	res, err := s.Hello(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// sessionError is the code and ErrorInfo of a session error, nil for
// another error:
//   - Hello: a too old protocol is failed_precondition, PROTOCOL_TOO_OLD;
//     a bad signature unauthenticated; an untrusted device
//     permission_denied, DEVICE_NOT_TRUSTED; a second Hello
//     failed_precondition;
//   - SetView: an unknown slot invalid_argument, an unknown camera
//     not_found, a codec that fits nothing failed_precondition;
//   - an offer that cannot be answered invalid_argument; too many
//     sessions resource_exhausted; an unknown session not_found; a closed
//     one canceled.
func sessionError(err error) (*connect.Code, *commonv1.ErrorInfo) {
	info := &commonv1.ErrorInfo{}
	var code connect.Code
	switch {
	case errors.Is(err, session.ErrProtocolTooOld):
		code, info.Reason = connect.CodeFailedPrecondition, commonv1.ErrorReason_ERROR_REASON_PROTOCOL_TOO_OLD
	case errors.Is(err, session.ErrBadHello):
		code = connect.CodeUnauthenticated
	case errors.Is(err, session.ErrNotTrusted):
		code, info.Reason = connect.CodePermissionDenied, commonv1.ErrorReason_ERROR_REASON_DEVICE_NOT_TRUSTED
	case errors.Is(err, session.ErrHelloRepeated), errors.Is(err, session.ErrCodecUnsupported):
		code = connect.CodeFailedPrecondition
	case errors.Is(err, session.ErrBadSlot), errors.Is(err, session.ErrBadOffer):
		code = connect.CodeInvalidArgument
	case errors.Is(err, session.ErrUnknownCamera), errors.Is(err, session.ErrUnknownSession):
		code = connect.CodeNotFound
	case errors.Is(err, session.ErrTooManySessions):
		code = connect.CodeResourceExhausted
	case errors.Is(err, session.ErrClosed):
		code = connect.CodeCanceled
	default:
		return nil, nil
	}
	return &code, info
}

// isSessionError reports whether sessionError maps err.
func isSessionError(err error) bool {
	code, _ := sessionError(err)
	return code != nil
}
