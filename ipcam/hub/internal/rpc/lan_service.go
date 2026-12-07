package rpc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"connectrpc.com/connect"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
)

// LanPairing is what LanService needs of pairing.Pairing.
type LanPairing interface {
	Owned(ctx context.Context) (bool, error)
	Claim(ctx context.Context, req *hubv1.PairDeviceRequest) (*hubv1.PairDeviceResponse, error)
}

// LanSessions is what LanService needs of session.Manager.
type LanSessions interface {
	Accept(ctx context.Context, offerSDP string) (sessionID, answerSDP string, sig []byte, err error)
	AddCandidate(id, candidate string) error
}

// LanDeps are LanService's dependencies.
type LanDeps struct {
	HubID    string
	Identity *crypto.Identity
	Pairing  LanPairing
	Sessions LanSessions
	// SPKI is the SPKI of the TLS certificate that serves LanService now,
	// which GetIdentity's signature covers (§11.5 mode 2).
	SPKI func() []byte
	Log  *slog.Logger // nil discards
}

// NewLan returns the handler of LanService alone, for the LAN HTTPS port
// (§7.2, T12): no other service is reachable there.
func NewLan(d LanDeps) http.Handler {
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	opts := []connect.HandlerOption{
		connect.WithInterceptors(errorInterceptor{log: d.Log}),
		recoverPanic(d.Log),
		connect.WithReadMaxBytes(maxRequestBytes),
	}
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewLanServiceHandler(lanService{d: d}, opts...))
	return limitBody(mux, connect.NewErrorWriter(opts...), d.Log)
}

type lanService struct{ d LanDeps }

var _ hubv1connect.LanServiceHandler = lanService{}

func (l lanService) GetIdentity(ctx context.Context, req *connect.Request[hubv1.GetIdentityRequest]) (*connect.Response[hubv1.GetIdentityResponse], error) {
	owned, err := l.d.Pairing.Owned(ctx)
	if err != nil {
		return nil, err
	}
	nonce := req.Msg.GetNonce()
	return connect.NewResponse(&hubv1.GetIdentityResponse{
		HubId:           l.d.HubID,
		HubPublicKey:    l.d.Identity.Public(),
		Fingerprint:     l.d.Identity.Fingerprint(),
		Owned:           owned,
		Signature:       l.d.Identity.Sign(crypto.LanIDTranscript(nonce, l.d.HubID, l.d.SPKI())),
		SignatureNoSpki: l.d.Identity.Sign(crypto.LanIDTranscript(nonce, l.d.HubID, nil)),
	}), nil
}

func (l lanService) PairDevice(ctx context.Context, req *connect.Request[hubv1.PairDeviceRequest]) (*connect.Response[hubv1.PairDeviceResponse], error) {
	// An owned hub has no ticket: say so rather than that the ticket
	// expired (X3).
	owned, err := l.d.Pairing.Owned(ctx)
	if err != nil {
		return nil, err
	}
	if owned {
		return nil, pairing.ErrOwned
	}
	res, err := l.d.Pairing.Claim(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func (l lanService) Offer(ctx context.Context, req *connect.Request[hubv1.OfferRequest]) (*connect.Response[hubv1.OfferResponse], error) {
	id, answer, sig, err := l.d.Sessions.Accept(ctx, req.Msg.GetOfferSdp())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.OfferResponse{SessionId: id, AnswerSdp: answer, Signature: sig}), nil
}

func (l lanService) Trickle(_ context.Context, req *connect.Request[hubv1.TrickleRequest]) (*connect.Response[hubv1.TrickleResponse], error) {
	if err := l.d.Sessions.AddCandidate(req.Msg.GetSessionId(), req.Msg.GetCandidate()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&hubv1.TrickleResponse{}), nil
}

// pairingError is the code and ErrorInfo of a pairing error, nil for
// another: an unknown, used or expired ticket is failed_precondition with
// PAIRING_EXPIRED (X1); an owned hub failed_precondition (X3); a bad proof
// or device key invalid_argument.
func pairingError(err error) (*connect.Code, *commonv1.ErrorInfo) {
	info := &commonv1.ErrorInfo{}
	var code connect.Code
	switch {
	case errors.Is(err, pairing.ErrExpired):
		code, info.Reason = connect.CodeFailedPrecondition, commonv1.ErrorReason_ERROR_REASON_PAIRING_EXPIRED
	case errors.Is(err, pairing.ErrOwned):
		code = connect.CodeFailedPrecondition
	case errors.Is(err, pairing.ErrBadProof), errors.Is(err, pairing.ErrBadDeviceKey):
		code = connect.CodeInvalidArgument
	default:
		return nil, nil
	}
	return &code, info
}

// isPairingError reports whether pairingError maps err.
func isPairingError(err error) bool {
	code, _ := pairingError(err)
	return code != nil
}
