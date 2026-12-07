package rpc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rtcbridge"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

// The procedures that need no permission, and the service that is never
// served on the data channel (T12).
const (
	helloProcedure = "/ipcam.hub.v1.SessionService/Hello"
	lanPrefix      = "/ipcam.hub.v1.LanService/"
)

// permissions maps every ipcam.hub.v1 procedure served on the data channel
// to the permission it needs (§7.8). A procedure missing from it is
// refused; TestPermissions_EveryProcedureMapped keeps it complete.
var permissions = map[string]commonv1.Permission{
	"/ipcam.hub.v1.HubService/GetHubInfo":     commonv1.Permission_PERMISSION_LIVE_VIEW,
	"/ipcam.hub.v1.HubService/GetSettings":    commonv1.Permission_PERMISSION_LIVE_VIEW,
	"/ipcam.hub.v1.HubService/UpdateSettings": commonv1.Permission_PERMISSION_DEVICE_ADMIN,

	"/ipcam.hub.v1.AuditService/ListAuditEvents": commonv1.Permission_PERMISSION_AUDIT_READ,

	"/ipcam.hub.v1.DiscoveryService/StartScan":      commonv1.Permission_PERMISSION_CAMERA_ADMIN,
	"/ipcam.hub.v1.DiscoveryService/GetVendorGuide": commonv1.Permission_PERMISSION_CAMERA_ADMIN,

	"/ipcam.hub.v1.CameraService/AddCamera":           commonv1.Permission_PERMISSION_CAMERA_ADMIN,
	"/ipcam.hub.v1.CameraService/ProbeCamera":         commonv1.Permission_PERMISSION_CAMERA_ADMIN,
	"/ipcam.hub.v1.CameraService/ApplyStreamProfile":  commonv1.Permission_PERMISSION_CAMERA_ADMIN,
	"/ipcam.hub.v1.CameraService/ListCameras":         commonv1.Permission_PERMISSION_LIVE_VIEW,
	"/ipcam.hub.v1.CameraService/GetCamera":           commonv1.Permission_PERMISSION_LIVE_VIEW,
	"/ipcam.hub.v1.CameraService/UpdateCamera":        commonv1.Permission_PERMISSION_CAMERA_ADMIN,
	"/ipcam.hub.v1.CameraService/RemoveCamera":        commonv1.Permission_PERMISSION_CAMERA_ADMIN,
	"/ipcam.hub.v1.CameraService/GetSnapshot":         commonv1.Permission_PERMISSION_LIVE_VIEW,
	"/ipcam.hub.v1.CameraService/GetSecurityWarnings": commonv1.Permission_PERMISSION_CAMERA_ADMIN,

	"/ipcam.hub.v1.RecordingService/GetRecordingConfig":       commonv1.Permission_PERMISSION_LIVE_VIEW,
	"/ipcam.hub.v1.RecordingService/SetRecordingMode":         commonv1.Permission_PERMISSION_RECORDING_CONTROL,
	"/ipcam.hub.v1.RecordingService/GetStorageStatus":         commonv1.Permission_PERMISSION_LIVE_VIEW,
	"/ipcam.hub.v1.RecordingService/SetLocalRetention":        commonv1.Permission_PERMISSION_STORAGE_ADMIN,
	"/ipcam.hub.v1.RecordingService/AcknowledgeSdCardWarning": commonv1.Permission_PERMISSION_RECORDING_CONTROL,
	"/ipcam.hub.v1.RecordingService/ConfirmRetention":         commonv1.Permission_PERMISSION_RECORDING_CONTROL,

	"/ipcam.hub.v1.CatalogService/GetTimeline":  commonv1.Permission_PERMISSION_PLAYBACK,
	"/ipcam.hub.v1.CatalogService/ListEvents":   commonv1.Permission_PERMISSION_PLAYBACK,
	"/ipcam.hub.v1.CatalogService/GetThumbnail": commonv1.Permission_PERMISSION_PLAYBACK,

	"/ipcam.hub.v1.PlaybackService/OpenPlayback":  commonv1.Permission_PERMISSION_PLAYBACK,
	"/ipcam.hub.v1.PlaybackService/GetPlaylist":   commonv1.Permission_PERMISSION_PLAYBACK,
	"/ipcam.hub.v1.PlaybackService/ReadRange":     commonv1.Permission_PERMISSION_PLAYBACK,
	"/ipcam.hub.v1.PlaybackService/ClosePlayback": commonv1.Permission_PERMISSION_PLAYBACK,

	"/ipcam.hub.v1.ExportService/CreateExport":   commonv1.Permission_PERMISSION_EXPORT,
	"/ipcam.hub.v1.ExportService/WatchExport":    commonv1.Permission_PERMISSION_EXPORT,
	"/ipcam.hub.v1.ExportService/DownloadExport": commonv1.Permission_PERMISSION_EXPORT,

	"/ipcam.hub.v1.LiveService/SetView":         commonv1.Permission_PERMISSION_LIVE_VIEW,
	"/ipcam.hub.v1.LiveService/Negotiate":       commonv1.Permission_PERMISSION_LIVE_VIEW,
	"/ipcam.hub.v1.LiveService/WatchLiveEvents": commonv1.Permission_PERMISSION_LIVE_VIEW,

	"/ipcam.hub.v1.PtzService/GetPtzCapabilities": commonv1.Permission_PERMISSION_PTZ,
	"/ipcam.hub.v1.PtzService/ContinuousMove":     commonv1.Permission_PERMISSION_PTZ,
	"/ipcam.hub.v1.PtzService/Stop":               commonv1.Permission_PERMISSION_PTZ,
	"/ipcam.hub.v1.PtzService/ListPresets":        commonv1.Permission_PERMISSION_PTZ,
	"/ipcam.hub.v1.PtzService/GotoPreset":         commonv1.Permission_PERMISSION_PTZ,
	"/ipcam.hub.v1.PtzService/SetPreset":          commonv1.Permission_PERMISSION_PTZ,
	"/ipcam.hub.v1.PtzService/RemovePreset":       commonv1.Permission_PERMISSION_PTZ,
}

// RequiredPermission is the permission a procedure needs on the data
// channel; false for one that is not served there.
func RequiredPermission(procedure string) (commonv1.Permission, bool) {
	p, ok := permissions[procedure]
	return p, ok
}

// Authorize is the session's check before each call on its data channel
// (CTR-10, §7.8): Hello first, then the permission each procedure needs.
// A call before Hello is unauthenticated and ends the session; LanService
// is unimplemented there (T12); an unmapped procedure or a permission the
// grant lacks is permission_denied.
func Authorize(_ context.Context, s *session.Session, procedure string) error {
	if procedure == helloProcedure {
		return nil
	}
	g, ok := s.Grant()
	if !ok {
		cerr, _ := newError(connect.CodeUnauthenticated, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errors.New("call Hello first"))
		return fmt.Errorf("%w: %w", rtcbridge.ErrEndSession, cerr)
	}
	if strings.HasPrefix(procedure, lanPrefix) {
		cerr, _ := newError(connect.CodeUnimplemented, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errors.New("LanService is served on the LAN endpoint only"))
		return cerr
	}
	p, ok := RequiredPermission(procedure)
	if !ok {
		cerr, _ := newError(connect.CodePermissionDenied, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED, errors.New("procedure not served on the data channel"))
		return cerr
	}
	if !g.Has(p) {
		cerr, _ := newError(connect.CodePermissionDenied, commonv1.ErrorReason_ERROR_REASON_PERMISSION_NOT_GRANTED, errors.New("permission not granted"))
		return cerr
	}
	return nil
}
