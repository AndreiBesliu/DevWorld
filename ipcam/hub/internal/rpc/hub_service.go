package rpc

import (
	"context"
	"runtime"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
)

// idempotencyTTL is how long a repeat of an idempotency key returns the
// first answer (CTR-11).
const idempotencyTTL = 24 * time.Hour

type hubService struct {
	deps Deps

	// mu serialises the updates that carry an idempotency key, so that two
	// repeats at once apply once. done maps a key to its first answer; it
	// lives in memory, so a restart forgets it (F1-03 moves it to the
	// session).
	mu   sync.Mutex
	done map[string]idempotentAnswer
}

type idempotentAnswer struct {
	resp    *hubv1.UpdateSettingsResponse
	expires time.Time
}

var _ hubv1connect.HubServiceHandler = (*hubService)(nil)

func newHubService(deps Deps) *hubService {
	return &hubService{deps: deps, done: map[string]idempotentAnswer{}}
}

func (s *hubService) GetHubInfo(context.Context, *connect.Request[hubv1.GetHubInfoRequest]) (*connect.Response[hubv1.GetHubInfoResponse], error) {
	return connect.NewResponse(&hubv1.GetHubInfoResponse{
		HubId:      s.deps.HubID,
		Protocol:   s.deps.Protocol,
		StartedAt:  timestamppb.New(s.deps.StartedAt),
		Platform:   runtime.GOOS + "-" + runtime.GOARCH,
		Components: s.deps.Health.Snapshot(),
	}), nil
}

func (s *hubService) GetSettings(ctx context.Context, _ *connect.Request[hubv1.GetSettingsRequest]) (*connect.Response[hubv1.GetSettingsResponse], error) {
	settings, rev, err := s.deps.Config.Settings(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.GetSettingsResponse{Settings: settings, ConfigRevision: rev}), nil
}

func (s *hubService) UpdateSettings(ctx context.Context, req *connect.Request[hubv1.UpdateSettingsRequest]) (*connect.Response[hubv1.UpdateSettingsResponse], error) {
	key := req.Msg.GetIdempotencyKey()
	if key == "" {
		resp, err := s.update(ctx, req.Msg)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(resp), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.deps.Now()
	for k, a := range s.done {
		if !now.Before(a.expires) {
			delete(s.done, k)
		}
	}
	if a, ok := s.done[key]; ok {
		return connect.NewResponse(proto.CloneOf(a.resp)), nil
	}
	resp, err := s.update(ctx, req.Msg)
	if err != nil {
		return nil, err // a failed update is not remembered: a retry may succeed
	}
	s.done[key] = idempotentAnswer{resp: proto.CloneOf(resp), expires: now.Add(idempotencyTTL)}
	return connect.NewResponse(resp), nil
}

func (s *hubService) update(ctx context.Context, m *hubv1.UpdateSettingsRequest) (*hubv1.UpdateSettingsResponse, error) {
	// In F1-01 only the hub's loopback listener reaches here; F1-03's
	// sessions give each request its device.
	rev, err := s.deps.Config.UpdateSettings(ctx, audit.LocalDevice, m.GetExpectedConfigRevision(), m.GetSettings())
	if err != nil {
		return nil, err
	}
	return &hubv1.UpdateSettingsResponse{Settings: m.GetSettings(), ConfigRevision: rev}, nil
}
