package rpc

import (
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras"
)

// cameraError is the code and ErrorInfo of a camera service's error, nil
// for another error (F1-02 Task 9):
//   - the lockout: unavailable, CAMERA_AUTH_FAILED, with retry_after;
//   - a refused login: unauthenticated, CAMERA_AUTH_FAILED;
//   - ONVIF disabled: failed_precondition, CAMERA_ONVIF_DISABLED;
//   - the session limit: resource_exhausted, CAMERA_SESSION_LIMIT;
//   - an unconfirmed PTZ axis: failed_precondition, PTZ_NOT_SUPPORTED;
//   - a locked substream profile: failed_precondition, with the guide_id;
//   - a camera without ONVIF or a substream: failed_precondition;
//   - an unknown camera: not_found;
//   - a camera that did not answer: unavailable, CAMERA_UNREACHABLE.
func cameraError(err error) (*connect.Code, *commonv1.ErrorInfo) {
	var locked *cameras.LockedError
	var profile *cameras.ProfileLockedError
	info := &commonv1.ErrorInfo{}
	var code connect.Code
	switch {
	case errors.As(err, &locked):
		code, info.Reason = connect.CodeUnavailable, commonv1.ErrorReason_ERROR_REASON_CAMERA_AUTH_FAILED
		info.RetryAfter = durationpb.New(locked.RetryAfter)
	case errors.Is(err, cameras.ErrAuth):
		code, info.Reason = connect.CodeUnauthenticated, commonv1.ErrorReason_ERROR_REASON_CAMERA_AUTH_FAILED
	case errors.Is(err, cameras.ErrOnvifDisabled):
		code, info.Reason = connect.CodeFailedPrecondition, commonv1.ErrorReason_ERROR_REASON_CAMERA_ONVIF_DISABLED
	case errors.Is(err, cameras.ErrSessionLimit):
		code, info.Reason = connect.CodeResourceExhausted, commonv1.ErrorReason_ERROR_REASON_CAMERA_SESSION_LIMIT
	case errors.Is(err, cameras.ErrPTZNotSupported):
		code, info.Reason = connect.CodeFailedPrecondition, commonv1.ErrorReason_ERROR_REASON_PTZ_NOT_SUPPORTED
	case errors.As(err, &profile):
		code = connect.CodeFailedPrecondition
		info.Params = map[string]string{"guide_id": profile.GuideID}
	case errors.Is(err, cameras.ErrNoOnvif), errors.Is(err, cameras.ErrNoSubstream):
		code = connect.CodeFailedPrecondition
	case errors.Is(err, cameras.ErrNotFound):
		code = connect.CodeNotFound
	case errors.Is(err, cameras.ErrUnreachable):
		code, info.Reason = connect.CodeUnavailable, commonv1.ErrorReason_ERROR_REASON_CAMERA_UNREACHABLE
	default:
		return nil, nil
	}
	return &code, info
}

// isCameraError reports whether cameraError maps err.
func isCameraError(err error) bool {
	code, _ := cameraError(err)
	return code != nil
}
