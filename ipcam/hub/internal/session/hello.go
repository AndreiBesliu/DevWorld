package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
)

// Hello's refusals (CTR-10). The RPC layer maps them to Connect codes;
// each but ErrHelloRepeated also ends the session.
var (
	// ErrProtocolTooOld: the two api levels do not meet (failed_precondition,
	// PROTOCOL_TOO_OLD).
	ErrProtocolTooOld = errors.New("session: the peer's protocol is too old")
	// ErrBadHello: the signature does not verify over this session's DTLS
	// fingerprints, or the key is no P-256 key (unauthenticated).
	ErrBadHello = errors.New("session: the Hello signature does not verify")
	// ErrNotTrusted: the device is not on the trust list
	// (permission_denied, DEVICE_NOT_TRUSTED).
	ErrNotTrusted = errors.New("session: the device is not trusted")
	// ErrHelloRepeated: the session already said Hello (failed_precondition).
	ErrHelloRepeated = errors.New("session: Hello was already called")
)

// helloFailClose is how long a session that failed Hello lives on at
// least, so that the refusal reaches the client before the connection
// closes.
const helloFailClose = 250 * time.Millisecond

// flushWait bounds how long closeSoon waits for the rpc channel to drain.
const flushWait = 2 * time.Second

// closeSoon closes the session once the refusal it just sent has left: after
// helloFailClose, and once the rpc channel's buffer is empty (at most
// flushWait), with a short margin for SCTP to put it on the wire. A Close
// at once could drop it with the connection.
func (s *Session) closeSoon() {
	t := time.NewTimer(helloFailClose)
	defer t.Stop()
	select {
	case <-s.done:
		return
	case <-t.C:
	}
	s.mu.Lock()
	dc := s.rpc
	s.mu.Unlock()
	deadline := time.Now().Add(flushWait)
	for dc != nil && dc.BufferedAmount() > 0 && time.Now().Before(deadline) {
		select {
		case <-s.done:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	select {
	case <-s.done:
	case <-time.After(100 * time.Millisecond):
	}
	s.Close()
}

// Grant is what a session's device may do.
type Grant struct {
	DeviceID, Role string
	Permissions    []commonv1.Permission
}

// Has reports whether the grant holds p.
func (g Grant) Has(p commonv1.Permission) bool { return slices.Contains(g.Permissions, p) }

// Hello authenticates the session's device (CTR-10): the device key's
// signature over "ipcam-rtc-v1" ‖ "client" ‖ session_id ‖ the client's and
// the hub's DTLS fingerprints ‖ client_nonce binds the device to this
// DTLS channel; the device must be trusted. The response carries the
// grant and HIK's signature over the same transcript with the role "hub".
// A refused Hello closes the session.
func (s *Session) Hello(ctx context.Context, req *hubv1.HelloRequest) (*hubv1.HelloResponse, error) {
	if _, ok := s.Grant(); ok {
		return nil, ErrHelloRepeated
	}
	res, err := s.hello(ctx, req)
	if err != nil {
		s.log.Warn("Hello refused; closing the session", "reason", helloReason(err))
		s.m.refused(s, helloReason(err))
		go s.closeSoon()
		return nil, err
	}
	return res, nil
}

func (s *Session) hello(ctx context.Context, req *hubv1.HelloRequest) (*hubv1.HelloResponse, error) {
	own := s.m.o.Protocol
	peer := req.GetProtocol()
	if own != nil && (peer.GetApiLevel() < own.GetMinPeerApiLevel() || own.GetApiLevel() < peer.GetMinPeerApiLevel()) {
		return nil, ErrProtocolTooOld
	}
	hubFP, clientFP, err := s.Fingerprints()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadHello, err)
	}
	dk, nonce := req.GetDevicePublicKey(), req.GetClientNonce()
	if err := crypto.VerifyDevice(dk, crypto.HelloTranscript("client", s.id, clientFP, hubFP, nonce), req.GetSignature()); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadHello, err)
	}
	if s.m.o.Trust == nil {
		return nil, ErrNotTrusted
	}
	d, ok, err := s.m.o.Trust(ctx, dk)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotTrusted
	}
	g := Grant{DeviceID: d.ID, Role: d.Role}
	if d.Role == "owner" {
		g.Permissions = pairing.OwnerGrant().GetPermissions()
	}
	s.mu.Lock()
	if s.grant != nil {
		s.mu.Unlock()
		return nil, ErrHelloRepeated
	}
	s.grant = &g
	s.mu.Unlock()
	s.log.Info("session authenticated", "device_id", d.ID, "role", d.Role)
	return &hubv1.HelloResponse{
		HubId:     s.m.o.HubID,
		Protocol:  own,
		Grant:     &commonv1.Grant{Permissions: slices.Clone(g.Permissions)},
		Signature: s.m.o.Identity.Sign(crypto.HelloTranscript("hub", s.id, clientFP, hubFP, nonce)),
	}, nil
}

// helloReason names a refusal for the log, without its details.
func helloReason(err error) string {
	switch {
	case errors.Is(err, ErrProtocolTooOld):
		return "protocol_too_old"
	case errors.Is(err, ErrBadHello):
		return "bad_signature"
	case errors.Is(err, ErrNotTrusted):
		return "not_trusted"
	default:
		return "internal"
	}
}
