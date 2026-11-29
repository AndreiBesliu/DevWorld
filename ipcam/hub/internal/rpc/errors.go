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
	id := correlationID()
	cerr := connect.NewError(code, cause)
	if detail, err := connect.NewErrorDetail(&commonv1.ErrorInfo{Reason: reason, CorrelationId: id}); err == nil {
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
// failed validation invalid_argument, and anything else internal, logged
// with its correlation id.
func errorInterceptor(log *slog.Logger) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if msg, ok := req.Any().(proto.Message); ok {
				if err := protovalidate.Validate(msg); err != nil {
					cerr, id := newError(connect.CodeInvalidArgument, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, err)
					log.LogAttrs(ctx, slog.LevelInfo, "invalid request", slog.String("procedure", req.Spec().Procedure),
						slog.String("correlation_id", id), slog.String("error", err.Error()))
					return nil, cerr
				}
			}
			resp, err := next(ctx, req)
			if err == nil {
				return resp, nil
			}
			return nil, mapError(ctx, log, req.Spec().Procedure, err)
		}
	}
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
