// Package rpc serves the hub's Connect services, ipcam.hub.v1's HubService,
// AuditService, F1-02's CameraService, DiscoveryService and PtzService, and
// F1-03's SessionService and LiveService, and F1-04's RecordingService, and F1-05's CatalogService, PlaybackService and ExportService, served on a session's data
// channel (§7.2). Every request is validated with protovalidate
// before its handler runs (CTR-08), and every error carries a Connect code
// and an ErrorInfo with a reason and a correlation id (CTR-13). A body that
// does not decode is refused by Connect itself with invalid_argument before
// any interceptor runs, so that error has no ErrorInfo: the apps show the
// code's generic text for it.
package rpc

import (
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/playback"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recording"
)

// Deps are what the services read and change.
type Deps struct {
	HubID     string
	Protocol  *commonv1.ProtocolInfo
	StartedAt time.Time
	Config    *config.Store
	Catalog   *catalog.DB
	Health    *health.Components
	// Cameras serves CameraService and PtzService, Scan DiscoveryService;
	// a nil one leaves its services out.
	Cameras *cameras.Service
	Scan    ScanFunc
	// Recording serves RecordingService; nil leaves it out.
	Recording *recording.Manager
	// Playback serves PlaybackService, and the open spans of
	// CatalogService's timeline; nil leaves PlaybackService out.
	Playback *playback.Player
	// Export serves ExportService; nil leaves it out.
	Export *playback.Exporter
	// ThumbsDir is where the thumbnails' JPEGs are (<data>/thumbs).
	ThumbsDir string
	Now       func() time.Time
	Log       *slog.Logger // nil discards
}

// New returns the handler that serves both services under their Connect
// paths.
func New(deps Deps) http.Handler {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	opts := []connect.HandlerOption{
		connect.WithInterceptors(errorInterceptor{log: deps.Log}),
		recoverPanic(deps.Log),
		connect.WithReadMaxBytes(maxRequestBytes),
	}
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewHubServiceHandler(newHubService(deps), opts...))
	mux.Handle(hubv1connect.NewAuditServiceHandler(&auditService{db: deps.Catalog}, opts...))
	mux.Handle(hubv1connect.NewSessionServiceHandler(sessionService{}, opts...))
	mux.Handle(hubv1connect.NewLiveServiceHandler(liveService{db: deps.Catalog, now: deps.Now, log: deps.Log}, opts...))
	if deps.Cameras != nil {
		mux.Handle(hubv1connect.NewCameraServiceHandler(cameraService{c: deps.Cameras}, opts...))
		mux.Handle(hubv1connect.NewPtzServiceHandler(ptzService{c: deps.Cameras}, opts...))
	}
	if deps.Recording != nil {
		mux.Handle(hubv1connect.NewRecordingServiceHandler(&recordingService{m: deps.Recording, now: deps.Now, ids: newIdempotency()}, opts...))
	}
	mux.Handle(hubv1connect.NewCatalogServiceHandler(catalogService{db: deps.Catalog, player: deps.Playback, thumbsDir: deps.ThumbsDir}, opts...))
	if deps.Playback != nil {
		mux.Handle(hubv1connect.NewPlaybackServiceHandler(playbackService{p: deps.Playback, db: deps.Catalog, now: deps.Now}, opts...))
	}
	if deps.Export != nil {
		mux.Handle(hubv1connect.NewExportServiceHandler(&exportService{x: deps.Export, db: deps.Catalog, now: deps.Now, ids: newIdempotency()}, opts...))
	}
	if deps.Scan != nil {
		mux.Handle(hubv1connect.NewDiscoveryServiceHandler(discoveryService{scan: deps.Scan}, opts...))
	}
	return limitBody(mux, connect.NewErrorWriter(opts...), deps.Log)
}

// limitBody refuses a request whose declared body is larger than
// maxRequestBytes with invalid_argument and an ErrorInfo, before Connect
// reads it. A body sent without a length (chunked) that grows past the
// limit is still cut by WithReadMaxBytes, as resource_exhausted without an
// ErrorInfo.
func limitBody(next http.Handler, ew *connect.ErrorWriter, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxRequestBytes {
			cerr, id := newError(connect.CodeInvalidArgument, commonv1.ErrorReason_ERROR_REASON_UNSPECIFIED,
				fmt.Errorf("request body of %d bytes is larger than %d", r.ContentLength, maxRequestBytes))
			log.LogAttrs(r.Context(), slog.LevelInfo, "request too large", slog.String("path", r.URL.Path),
				slog.String("correlation_id", id), slog.Int64("bytes", r.ContentLength))
			_ = ew.Write(w, r, cerr)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// maxRequestBytes bounds a request's body: the largest F1-01 request is a
// few hundred bytes.
const maxRequestBytes = 64 << 10

// timeFromMs is UTC milliseconds as a time.
func timeFromMs(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
