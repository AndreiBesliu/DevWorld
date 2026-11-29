// Package rpc serves the hub's Connect services, ipcam.hub.v1's HubService
// and AuditService (§7.2). Every request is validated with protovalidate
// before its handler runs (CTR-08), and every error carries a Connect code
// and an ErrorInfo with a reason and a correlation id (CTR-13). A body that
// does not decode is refused by Connect itself with invalid_argument before
// any interceptor runs, so that error has no ErrorInfo: the apps show the
// code's generic text for it.
package rpc

import (
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
)

// Deps are what the services read and change.
type Deps struct {
	HubID     string
	Protocol  *commonv1.ProtocolInfo
	StartedAt time.Time
	Config    *config.Store
	Catalog   *catalog.DB
	Health    *health.Components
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
		connect.WithInterceptors(errorInterceptor(deps.Log)),
		recoverPanic(deps.Log),
		connect.WithReadMaxBytes(maxRequestBytes),
	}
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewHubServiceHandler(newHubService(deps), opts...))
	mux.Handle(hubv1connect.NewAuditServiceHandler(&auditService{db: deps.Catalog}, opts...))
	return mux
}

// maxRequestBytes bounds a request's body: the largest F1-01 request is a
// few hundred bytes.
const maxRequestBytes = 64 << 10

// timeFromMs is UTC milliseconds as a time.
func timeFromMs(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
