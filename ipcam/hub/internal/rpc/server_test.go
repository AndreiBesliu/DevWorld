package rpc

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
)

const testHubID = "0190f5a4-7b2c-7def-8abc-0123456789ab"

var started = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

type fixture struct {
	srv   *httptest.Server
	hub   hubv1connect.HubServiceClient
	audit hubv1connect.AuditServiceClient
	db    *catalog.DB
}

func newFixture(t testing.TB) *fixture {
	t.Helper()
	db, err := catalog.Open(t.Context(), filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := config.Open(t.Context(), db, audit.Writer{})
	if err != nil {
		t.Fatal(err)
	}
	comps := health.NewComponents(func() time.Time { return started })
	comps.Set("catalog", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	comps.Set("audit", hubv1.ComponentState_COMPONENT_STATE_DEGRADED, "first_bad=7")
	srv := httptest.NewServer(New(Deps{
		HubID:     testHubID,
		Protocol:  &commonv1.ProtocolInfo{Component: "hub", BuildVersion: "test", ApiLevel: 1, MinPeerApiLevel: 1},
		StartedAt: started,
		Config:    store,
		Catalog:   db,
		Health:    comps,
	}))
	t.Cleanup(srv.Close)
	return &fixture{
		srv:   srv,
		hub:   hubv1connect.NewHubServiceClient(srv.Client(), srv.URL),
		audit: hubv1connect.NewAuditServiceClient(srv.Client(), srv.URL),
		db:    db,
	}
}

// errorInfo returns err's Connect code and its ErrorInfo.
func errorInfo(t *testing.T, err error) (connect.Code, *commonv1.ErrorInfo) {
	t.Helper()
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		t.Fatalf("error %v is not a Connect error", err)
	}
	for _, d := range cerr.Details() {
		v, derr := d.Value()
		if info, ok := v.(*commonv1.ErrorInfo); ok && derr == nil {
			return cerr.Code(), info
		}
	}
	t.Fatalf("error %v has no ErrorInfo", err)
	return 0, nil
}

func assertUUIDv7(t *testing.T, id string) {
	t.Helper()
	u, err := uuid.Parse(id)
	if err != nil || u.Version() != 7 {
		t.Fatalf("correlation id %q is not a UUIDv7", id)
	}
}

func update(name string, expected uint64, key string) *connect.Request[hubv1.UpdateSettingsRequest] {
	return connect.NewRequest(&hubv1.UpdateSettingsRequest{
		Settings:               &hubv1.HubSettings{DisplayName: name, Language: "ro"},
		ExpectedConfigRevision: expected,
		IdempotencyKey:         key,
	})
}

func TestHubService_GetHubInfo(t *testing.T) {
	f := newFixture(t)
	resp, err := f.hub.GetHubInfo(t.Context(), connect.NewRequest(&hubv1.GetHubInfoRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	m := resp.Msg
	if m.GetHubId() != testHubID || m.GetProtocol().GetApiLevel() != 1 || !m.GetStartedAt().AsTime().Equal(started) || m.GetPlatform() == "" {
		t.Fatalf("GetHubInfo = %v", m)
	}
	comps := m.GetComponents()
	if len(comps) != 2 || comps[0].GetComponent() != "audit" || comps[0].GetState() != hubv1.ComponentState_COMPONENT_STATE_DEGRADED ||
		comps[1].GetComponent() != "catalog" {
		t.Fatalf("components = %v; want audit DEGRADED, catalog OK", comps)
	}
}

func TestHubService_UpdateSettingsConflict(t *testing.T) {
	f := newFixture(t)
	if _, err := f.hub.UpdateSettings(t.Context(), update("Primul", 0, "")); err != nil {
		t.Fatal(err)
	}
	_, err := f.hub.UpdateSettings(t.Context(), update("Al doilea", 0, ""))
	code, info := errorInfo(t, err)
	if code != connect.CodeAborted || info.GetReason() != commonv1.ErrorReason_ERROR_REASON_CONFIG_CONFLICT {
		t.Fatalf("code %v reason %v; want aborted and CONFIG_CONFLICT", code, info.GetReason())
	}
	assertUUIDv7(t, info.GetCorrelationId())
	got, err := f.hub.GetSettings(t.Context(), connect.NewRequest(&hubv1.GetSettingsRequest{}))
	if err != nil || got.Msg.GetSettings().GetDisplayName() != "Primul" || got.Msg.GetConfigRevision() != 1 {
		t.Fatalf("GetSettings = %v, %v; want Primul at 1", got, err)
	}
}

func TestHubService_InvalidRequest(t *testing.T) {
	f := newFixture(t)
	for name, req := range map[string]*connect.Request[hubv1.UpdateSettingsRequest]{
		"empty name":  update("", 0, ""),
		"no settings": connect.NewRequest(&hubv1.UpdateSettingsRequest{}),
		"long key":    update("Hub", 0, string(bytes.Repeat([]byte("k"), 65))),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.hub.UpdateSettings(t.Context(), req)
			code, info := errorInfo(t, err)
			if code != connect.CodeInvalidArgument {
				t.Fatalf("code %v; want invalid_argument", code)
			}
			assertUUIDv7(t, info.GetCorrelationId())
		})
	}
}

// TestHubService_IdempotentRepeat: a repeat with the same key returns the
// first answer and applies once. The keys live in memory: a new hub
// process forgets them (until F1-03).
func TestHubService_IdempotentRepeat(t *testing.T) {
	f := newFixture(t)
	first, err := f.hub.UpdateSettings(t.Context(), update("Acasă", 0, "key-1"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.hub.UpdateSettings(t.Context(), update("Acasă", 0, "key-1"))
	if err != nil || again.Msg.GetConfigRevision() != first.Msg.GetConfigRevision() {
		t.Fatalf("the repeat = %v, %v; want revision %d", again, err, first.Msg.GetConfigRevision())
	}
	rows, err := audit.List(t.Context(), f.db, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%d audit rows, %v; want 1", len(rows), err)
	}
	// Another key with the old revision is a conflict.
	_, err = f.hub.UpdateSettings(t.Context(), update("Acasă", 0, "key-2"))
	if code, _ := errorInfo(t, err); code != connect.CodeAborted {
		t.Fatalf("a new key with the old revision: %v; want aborted", code)
	}
}

func TestAuditService_Pages(t *testing.T) {
	f := newFixture(t)
	for i := range 25 {
		if err := audit.Append(t.Context(), f.db, audit.Event{AtMs: started.UnixMilli() + int64(i), DeviceID: "local", Action: "test", Target: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	var sizes []int
	token := ""
	var seqs []uint64
	for range 5 {
		resp, err := f.audit.ListAuditEvents(t.Context(), connect.NewRequest(&hubv1.ListAuditEventsRequest{
			Page: &commonv1.PageRequest{PageSize: 10, PageToken: token},
		}))
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(resp.Msg.GetEvents()))
		for _, e := range resp.Msg.GetEvents() {
			seqs = append(seqs, e.GetSeq())
		}
		token = resp.Msg.GetPage().GetNextPageToken()
		if token == "" {
			break
		}
	}
	if fmt.Sprint(sizes) != "[10 10 5]" || len(seqs) != 25 || seqs[0] != 1 || seqs[24] != 25 {
		t.Fatalf("page sizes %v, seqs %v; want [10 10 5] and 1..25", sizes, seqs)
	}
	_, err := f.audit.ListAuditEvents(t.Context(), connect.NewRequest(&hubv1.ListAuditEventsRequest{
		Page: &commonv1.PageRequest{PageSize: 10, PageToken: "not-a-token"},
	}))
	if code, _ := errorInfo(t, err); code != connect.CodeInvalidArgument {
		t.Fatalf("a bad token: %v; want invalid_argument", code)
	}
	_, err = f.audit.ListAuditEvents(t.Context(), connect.NewRequest(&hubv1.ListAuditEventsRequest{}))
	if code, _ := errorInfo(t, err); code != connect.CodeInvalidArgument {
		t.Fatalf("no page: %v; want invalid_argument", code)
	}
}

// FuzzHubService_UpdateSettings: any body is answered with OK or
// invalid_argument, never a 5xx.
func FuzzHubService_UpdateSettings(f *testing.F) {
	fx := newFixture(f)
	f.Add([]byte{})
	f.Add([]byte{0x0a, 0x05, 0x0a, 0x03, 'H', 'u', 'b'})
	f.Add([]byte{0x0a, 0x09, 0x0a, 0x03, 'H', 'u', 'b', 0x12, 0x02, 'r', 'o', 0x10, 0x00})
	f.Add(bytes.Repeat([]byte{0xff}, 100))
	url := fx.srv.URL + hubv1connect.HubServiceUpdateSettingsProcedure
	f.Fuzz(func(t *testing.T, body []byte) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/proto")
		resp, err := fx.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		// 400 is invalid_argument; 409 is aborted, a valid request against
		// a revision that another input already moved.
		switch resp.StatusCode {
		case http.StatusOK, http.StatusBadRequest, http.StatusConflict:
		default:
			t.Fatalf("status %d for body %x", resp.StatusCode, body)
		}
	})
}

// TestHubService_OversizedRequest: a body past the limit is invalid_argument
// with an ErrorInfo, and is not applied.
func TestHubService_OversizedRequest(t *testing.T) {
	f := newFixture(t)
	_, err := f.hub.UpdateSettings(t.Context(), update("Hub", 0, string(bytes.Repeat([]byte("k"), 70_000))))
	code, info := errorInfo(t, err)
	if code != connect.CodeInvalidArgument {
		t.Fatalf("code %v; want invalid_argument", code)
	}
	assertUUIDv7(t, info.GetCorrelationId())
	got, err := f.hub.GetSettings(t.Context(), connect.NewRequest(&hubv1.GetSettingsRequest{}))
	if err != nil || got.Msg.GetConfigRevision() != 0 {
		t.Fatalf("GetSettings = %v, %v; want revision 0", got, err)
	}
}
