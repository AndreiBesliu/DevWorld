package rpc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
)

// newError returns a Connect error with an ErrorInfo detail of reason and a
// fresh correlation id (CTR-13). Its message is for logs, never for users.
func newError(code connect.Code, reason commonv1.ErrorReason, cause error) (*connect.Error, string) {
	return newErrorInfo(code, &commonv1.ErrorInfo{Reason: reason}, cause)
}

// newErrorInfo is newError with info's reason, retry_after and params; its
// correlation id is set here.
func newErrorInfo(code connect.Code, info *commonv1.ErrorInfo, cause error) (*connect.Error, string) {
	id := correlationID()
	info.CorrelationId = id
	cerr := connect.NewError(code, cause)
	if detail, err := connect.NewErrorDetail(info); err == nil {
		cerr.AddDetail(detail)
	}
	return cerr, id
}

func correlationID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString() // the clock failed; a v4 still correlates
	}
	return id.String()
}

// hasErrorInfo reports whether err already carries an ErrorInfo.
func hasErrorInfo(err *connect.Error) bool {
	for _, d := range err.Details() {
		if d.Type() == string((&commonv1.ErrorInfo{}).ProtoReflect().Descriptor().FullName()) {
			return true
		}
	}
	return false
}

// errorInterceptor validates every request with protovalidate before the
// handler runs (CTR-08), and turns every error that leaves a handler into a
// Connect error with an ErrorInfo (CTR-13): config.ErrConflict becomes
// aborted with ERROR_REASON_CONFIG_CONFLICT, config.InvalidError and a
// failed validation invalid_argument, the cameras' errors their reasons
// (cameraError), and anything else internal, logged with its correlation
// id. A streaming handler's request is validated as it is received.
type errorInterceptor struct{ log *slog.Logger }

var _ connect.Interceptor = errorInterceptor{}

// invalidRequest is the error of a request that failed validation.
func (i errorInterceptor) invalidRequest(ctx context.Context, procedure string, err error) error {
	cerr, id := newError(connect.CodeInvalidArgument, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, err)
	i.log.LogAttrs(ctx, slog.LevelInfo, "invalid request", slog.String("procedure", procedure),
		slog.String("correlation_id", id), slog.String("error", err.Error()))
	return cerr
}

func (i errorInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if msg, ok := req.Any().(proto.Message); ok {
			if err := protovalidate.Validate(msg); err != nil {
				return nil, i.invalidRequest(ctx, req.Spec().Procedure, err)
			}
		}
		resp, err := next(ctx, req)
		if err == nil {
			return resp, nil
		}
		return nil, mapError(ctx, i.log, req.Spec().Procedure, err)
	}
}

func (i errorInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i errorInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		err := next(ctx, &validatingConn{StreamingHandlerConn: conn, ctx: ctx, i: i})
		if err == nil {
			return nil
		}
		return mapError(ctx, i.log, conn.Spec().Procedure, err)
	}
}

// validatingConn validates each message a streaming handler receives.
type validatingConn struct {
	connect.StreamingHandlerConn
	ctx context.Context //nolint:containedctx // the stream's, for the log
	i   errorInterceptor
}

func (c *validatingConn) Receive(m any) error {
	if err := c.StreamingHandlerConn.Receive(m); err != nil {
		return err
	}
	if msg, ok := m.(proto.Message); ok {
		if err := protovalidate.Validate(msg); err != nil {
			return c.i.invalidRequest(c.ctx, c.Spec().Procedure, err)
		}
	}
	return nil
}

// mapError is errorInterceptor's mapping of a handler's error.
func mapError(ctx context.Context, log *slog.Logger, procedure string, err error) error {
	var cerr *connect.Error
	if errors.As(err, &cerr) && hasErrorInfo(cerr) {
		return cerr
	}
	var invalid *config.InvalidError
	var out *connect.Error
	var id string
	level := slog.LevelInfo
	switch {
	case errors.Is(err, config.ErrConflict):
		out, id = newError(connect.CodeAborted, commonv1.ErrorReason_ERROR_REASON_CONFIG_CONFLICT, err)
	case errors.As(err, &invalid):
		out, id = newError(connect.CodeInvalidArgument, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, err)
	case errors.Is(err, context.Canceled):
		out, id = newError(connect.CodeCanceled, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, err)
	case errors.Is(err, context.DeadlineExceeded):
		out, id = newError(connect.CodeDeadlineExceeded, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, err)
	case cerr != nil:
		out, id = newError(cerr.Code(), commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, err)
	case isCameraError(err):
		code, info := cameraError(err)
		out, id = newErrorInfo(*code, info, err)
	case isSessionError(err):
		code, info := sessionError(err)
		out, id = newErrorInfo(*code, info, err)
	case isPairingError(err):
		code, info := pairingError(err)
		out, id = newErrorInfo(*code, info, err)
	default:
		out, id = newError(connect.CodeInternal, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errors.New("internal error"))
		level = slog.LevelError
	}
	log.LogAttrs(ctx, level, "request failed", slog.String("procedure", procedure), slog.String("code", out.Code().String()),
		slog.String("correlation_id", id), slog.String("error", err.Error()))
	return out
}

// recoverPanic turns a handler's panic into internal, logged with its
// correlation id, so that a bad request never stops the hub.
func recoverPanic(log *slog.Logger) connect.HandlerOption {
	return connect.WithRecover(func(ctx context.Context, spec connect.Spec, _ http.Header, p any) error {
		cerr, id := newError(connect.CodeInternal, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errors.New("internal error"))
		log.LogAttrs(ctx, slog.LevelError, "handler panic", slog.String("procedure", spec.Procedure),
			slog.String("correlation_id", id), slog.Any("panic", p))
		return cerr
	})
}
