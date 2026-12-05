// Package pairing is the hub's side of local pairing (F1.X2, §8.1) and its
// trust list (§10.5, §11.3): the PairingTicket (128-bit secret, 10 min,
// single use, rotated), pairing/ticket.txt, the check of a claim's HMAC
// proof and the owner's row in trusted_devices.
package pairing

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
)

// The ticket's limits (§8.1 step 3, FLW-01) and the claims a ticket
// survives before it rotates.
const (
	TicketTTL       = 10 * time.Minute
	maxFailedClaims = 5
)

// The claim's refusals. The caller maps them to Connect codes and
// ErrorReasons; none holds the secret or the proof.
var (
	// ErrExpired: the ticket is unknown, used or expired (X1,
	// PAIRING_EXPIRED).
	ErrExpired = errors.New("pairing: the ticket is unknown, used or expired")
	// ErrOwned: the hub already has an owner (X3, failed_precondition).
	ErrOwned = errors.New("pairing: the hub already has an owner")
	// ErrBadProof: the proof does not match the ticket.
	ErrBadProof = errors.New("pairing: the proof does not match")
	// ErrBadDeviceKey: the device key is no ECDSA P-256 SPKI.
	ErrBadDeviceKey = errors.New("pairing: the device key is not ECDSA P-256")
)

// Device is a trusted device.
type Device struct {
	ID, Name, Role string
	DKSPKI         []byte
}

// Deps are what Pairing uses.
type Deps struct {
	Catalog  *catalog.DB
	Identity *crypto.Identity
	HubID    string
	// TicketPath is <data>/pairing/ticket.txt.
	TicketPath string
	// LANIPs are the hub's private addresses, the ticket's hints.
	LANIPs func() []netip.Addr
	Now    func() time.Time
	Rand   io.Reader
	Log    *slog.Logger
	// OnTicket, when set, is called with each new ticket's file text (the
	// Docker log's owner notice, §8.1 step 3).
	OnTicket func(text string)
}

// Pairing issues tickets and admits the owner. It is safe for concurrent
// use.
type Pairing struct {
	d Deps

	mu      sync.Mutex
	ticket  *commonv1.PairingTicket // nil once used, until the next Current
	failed  int
	claimed chan struct{} // closed once, by the claim
	rotated chan struct{} // signaled when failed claims drop the ticket
}

// New returns a Pairing. It issues no ticket until Current.
func New(d Deps) *Pairing {
	return &Pairing{d: d, claimed: make(chan struct{}), rotated: make(chan struct{}, 1)}
}

// Current returns the live ticket, issuing a new one, and rewriting
// ticket.txt, when there is none or it expired. A hub with an owner has no
// ticket: ErrOwned.
func (p *Pairing) Current(ctx context.Context) (*commonv1.PairingTicket, error) {
	owned, err := p.Owned(ctx)
	if err != nil {
		return nil, err
	}
	if owned {
		return nil, ErrOwned
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ticket != nil && p.d.Now().Before(p.ticket.GetExpiresAt().AsTime()) {
		return proto.CloneOf(p.ticket), nil
	}
	return p.issueLocked()
}

func (p *Pairing) issueLocked() (*commonv1.PairingTicket, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("pairing: %w", err)
	}
	secret := make([]byte, 16)
	if _, err := io.ReadFull(p.d.Rand, secret); err != nil {
		return nil, fmt.Errorf("pairing: %w", err)
	}
	t := &commonv1.PairingTicket{
		HubId: p.d.HubID, HubPublicKey: p.d.Identity.Public(), TicketId: id.String(), Secret: secret,
		ExpiresAt: timestamppb.New(p.d.Now().Add(TicketTTL)), DnsLabel: p.d.Identity.DNSLabel(),
	}
	if p.d.LANIPs != nil {
		for _, ip := range p.d.LANIPs() {
			t.LanIps = append(t.LanIps, ip.String())
		}
	}
	text, err := ticketText(t, p.d.Identity.Fingerprint())
	if err != nil {
		return nil, err
	}
	if err := writeTicketFile(p.d.TicketPath, []byte(text)); err != nil {
		return nil, err
	}
	p.ticket, p.failed = t, 0
	p.d.Log.Info("pairing ticket issued", "ticket_id", t.GetTicketId(), "expires_at", t.GetExpiresAt().AsTime())
	if p.d.OnTicket != nil {
		p.d.OnTicket(text)
	}
	return proto.CloneOf(t), nil
}

// Keep keeps ticket.txt holding a live ticket while the hub has no owner
// (§8.1): it issues a new one when the current one expires or rotates
// after failed claims. It returns when ctx ends or the hub is claimed.
func (p *Pairing) Keep(ctx context.Context) {
	for {
		t, err := p.Current(ctx)
		if errors.Is(err, ErrOwned) || ctx.Err() != nil {
			return
		}
		wait := time.Minute // retry a failed issue
		if err != nil {
			p.d.Log.Warn("pairing ticket not issued", "err", err)
		} else {
			wait = max(t.GetExpiresAt().AsTime().Sub(p.d.Now()), 0)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-p.claimed:
			timer.Stop()
			return
		case <-p.rotated:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Proof is the claim's HMAC (§8.1 step 5), with account_id empty until
// accounts exist (Phase 1b). Clients and tests compute it the same way.
func Proof(secret []byte, hubID, accountID string, dkSPKI, nonce []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write(crypto.ClaimTranscript(hubID, accountID, dkSPKI, nonce))
	return m.Sum(nil)
}

// Claim admits the device of req as the hub's owner (§8.1 step 6, X2): it
// checks the proof against the live ticket, consumes the ticket and
// writes the owner and an audit event in one transaction. The response is
// signed with HIK. A wrong proof writes nothing; after 5 the ticket
// rotates.
func (p *Pairing) Claim(ctx context.Context, req *hubv1.PairDeviceRequest) (*hubv1.PairDeviceResponse, error) {
	if _, err := crypto.ParseDeviceKey(req.GetDevicePublicKey()); err != nil {
		return nil, ErrBadDeviceKey
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.ticket
	if t == nil || t.GetTicketId() != req.GetTicketId() || !p.d.Now().Before(t.GetExpiresAt().AsTime()) {
		return nil, ErrExpired
	}
	want := Proof(t.GetSecret(), p.d.HubID, "", req.GetDevicePublicKey(), req.GetNonce())
	if !hmac.Equal(want, req.GetProof()) {
		p.failed++
		if p.failed >= maxFailedClaims {
			p.ticket = nil
			p.d.Log.Warn("pairing ticket rotated after failed claims", "ticket_id", t.GetTicketId())
			select {
			case p.rotated <- struct{}{}:
			default:
			}
		}
		return nil, ErrBadProof
	}
	deviceID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("pairing: %w", err)
	}
	now := p.d.Now()
	err = p.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM trusted_devices WHERE role = 'owner'").Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrOwned
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO trusted_devices (device_id, dk_spki, name, role, pinned_via, added_at_ms) VALUES (?, ?, ?, 'owner', 'qr', ?)",
			deviceID.String(), req.GetDevicePublicKey(), req.GetDeviceName(), now.UnixMilli()); err != nil {
			return err
		}
		return audit.AppendTx(ctx, tx, audit.Event{AtMs: now.UnixMilli(), DeviceID: deviceID.String(), Action: "pairing.claimed", Target: p.d.HubID})
	})
	if err != nil {
		if errors.Is(err, ErrOwned) {
			p.ticket = nil
			return nil, ErrOwned
		}
		return nil, fmt.Errorf("pairing: claim: %w", err)
	}
	p.ticket = nil
	if err := removeTicketFile(p.d.TicketPath); err != nil {
		p.d.Log.Warn("pairing ticket file not removed", "err", err)
	}
	close(p.claimed)
	p.d.Log.Info("hub claimed", "device_id", deviceID.String())
	res := &commonv1.PairingResult{HubId: p.d.HubID, DevicePublicKey: req.GetDevicePublicKey(), Grant: OwnerGrant()}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(res)
	if err != nil {
		return nil, fmt.Errorf("pairing: %w", err)
	}
	return &hubv1.PairDeviceResponse{Result: res, Signature: p.d.Identity.Sign(b)}, nil
}

// OwnerGrant is the owner's grant: every permission (O8.8, §11.3).
func OwnerGrant() *commonv1.Grant {
	g := &commonv1.Grant{}
	for v := range commonv1.Permission_name {
		if v != int32(commonv1.Permission_PERMISSION_UNSPECIFIED) {
			g.Permissions = append(g.Permissions, commonv1.Permission(v))
		}
	}
	sortPermissions(g.Permissions)
	return g
}

func sortPermissions(ps []commonv1.Permission) {
	for i := 1; i < len(ps); i++ {
		for j := i; j > 0 && ps[j] < ps[j-1]; j-- {
			ps[j], ps[j-1] = ps[j-1], ps[j]
		}
	}
}

// Owned reports whether the hub has an owner.
func (p *Pairing) Owned(ctx context.Context) (bool, error) {
	var n int
	err := p.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM trusted_devices WHERE role = 'owner'").Scan(&n)
	})
	if err != nil {
		return false, fmt.Errorf("pairing: %w", err)
	}
	return n > 0, nil
}

// Trusted returns the trusted device whose key is dkSPKI.
func (p *Pairing) Trusted(ctx context.Context, dkSPKI []byte) (Device, bool, error) {
	var d Device
	err := p.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT device_id, name, role, dk_spki FROM trusted_devices WHERE dk_spki = ?", dkSPKI).
			Scan(&d.ID, &d.Name, &d.Role, &d.DKSPKI)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Device{}, false, nil
	case err != nil:
		return Device{}, false, fmt.Errorf("pairing: %w", err)
	case !bytes.Equal(d.DKSPKI, dkSPKI):
		return Device{}, false, nil
	}
	return d, true, nil
}

// Claimed is closed when the hub gets its owner in this process.
func (p *Pairing) Claimed() <-chan struct{} { return p.claimed }
