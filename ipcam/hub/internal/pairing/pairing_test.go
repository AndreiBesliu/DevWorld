package pairing

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
)

const testHubID = "0193a4b2-7c11-7d2e-9f00-00000000a001"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	p     *Pairing
	db    *catalog.DB
	id    *crypto.Identity
	clock *clock
	path  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	db, err := catalog.Open(t.Context(), filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := crypto.NewSealer(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := crypto.LoadOrCreateIdentity(t.Context(), s, filepath.Join(dir, "keys"), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
	path := filepath.Join(dir, "pairing", "ticket.txt")
	p := New(Deps{Catalog: db, Identity: id, HubID: testHubID, TicketPath: path, Now: c.now, Rand: rand.Reader,
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		LANIPs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.168.1.20")} }})
	return &fixture{p: p, db: db, id: id, clock: c, path: path}
}

// device is a P-256 device key as SPKI.
func device(t *testing.T) []byte {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return spki
}

// claim builds the claim a client makes with ticket tk for the device dk.
func claim(tk *commonv1.PairingTicket, dk []byte) *hubv1.PairDeviceRequest {
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	return &hubv1.PairDeviceRequest{TicketId: tk.GetTicketId(), DevicePublicKey: dk, Nonce: nonce, DeviceName: "Galaxy A54",
		Proof: Proof(tk.GetSecret(), tk.GetHubId(), "", dk, nonce)}
}

func current(t *testing.T, f *fixture) *commonv1.PairingTicket {
	t.Helper()
	tk, err := f.p.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// TestTicket_Fields: 128 bits, 10 min, the hub's key, label and LAN hints.
func TestTicket_Fields(t *testing.T) {
	f := newFixture(t)
	tk := current(t, f)
	if len(tk.GetSecret()) != 16 || !f.id.Public().Equal(ed25519.PublicKey(tk.GetHubPublicKey())) || tk.GetHubId() != testHubID ||
		tk.GetDnsLabel() != f.id.DNSLabel() || len(tk.GetLanIps()) != 1 || tk.GetLanIps()[0] != "192.168.1.20" {
		t.Fatalf("ticket %v", tk)
	}
	if got := tk.GetExpiresAt().AsTime().Sub(f.clock.now()); got != TicketTTL {
		t.Fatalf("expires in %v; want %v", got, TicketTTL)
	}
}

// TestTicket_RotatesAfterExpiry: the same ticket until it expires, then a
// new one (FLW-01).
func TestTicket_RotatesAfterExpiry(t *testing.T) {
	f := newFixture(t)
	a := current(t, f)
	f.clock.add(TicketTTL - time.Second)
	if b := current(t, f); b.GetTicketId() != a.GetTicketId() {
		t.Fatal("the ticket rotated before it expired")
	}
	f.clock.add(2 * time.Second)
	if b := current(t, f); b.GetTicketId() == a.GetTicketId() {
		t.Fatal("an expired ticket was still current")
	}
	if _, err := f.p.Claim(t.Context(), claim(a, device(t))); !errors.Is(err, ErrExpired) {
		t.Fatalf("a claim with the expired ticket: %v; want ErrExpired", err)
	}
}

// TestClaim_SingleUse: the first claim makes the owner and is signed with
// HIK; the second with the same ticket is refused (FLW-01).
func TestClaim_SingleUse(t *testing.T) {
	f := newFixture(t)
	tk := current(t, f)
	dk := device(t)
	res, err := f.p.Claim(t.Context(), claim(tk, dk))
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(res.GetResult())
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(f.id.Public(), b, res.GetSignature()) {
		t.Fatal("the PairingResult's signature does not verify with HIK")
	}
	if len(res.GetResult().GetGrant().GetPermissions()) != 9 {
		t.Errorf("grant %v; want every permission", res.GetResult().GetGrant())
	}
	d, ok, err := f.p.Trusted(t.Context(), dk)
	if err != nil || !ok || d.Role != "owner" || d.Name != "Galaxy A54" {
		t.Fatalf("Trusted = %+v, %v, %v", d, ok, err)
	}
	if _, err := f.p.Claim(t.Context(), claim(tk, device(t))); !errors.Is(err, ErrExpired) {
		t.Fatalf("a second claim with the used ticket: %v; want ErrExpired", err)
	}
	if _, err := os.Stat(f.path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ticket.txt left after the claim: %v", err)
	}
	select {
	case <-f.p.Claimed():
	default:
		t.Error("Claimed() is not closed after the claim")
	}
}

// TestClaim_OwnedHubRefuses: a hub with an owner issues no ticket (X3).
func TestClaim_OwnedHubRefuses(t *testing.T) {
	f := newFixture(t)
	if _, err := f.p.Claim(t.Context(), claim(current(t, f), device(t))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.p.Current(t.Context()); !errors.Is(err, ErrOwned) {
		t.Fatalf("Current on an owned hub: %v; want ErrOwned", err)
	}
}

// TestClaim_WrongProofWritesNothing: a wrong proof is refused, writes no
// device and no audit row; after 5 the ticket rotates.
func TestClaim_WrongProofWritesNothing(t *testing.T) {
	f := newFixture(t)
	tk := current(t, f)
	for i := range maxFailedClaims {
		req := claim(tk, device(t))
		req.Proof[0] ^= 1
		if _, err := f.p.Claim(t.Context(), req); !errors.Is(err, ErrBadProof) {
			t.Fatalf("claim %d with a wrong proof: %v", i, err)
		}
	}
	if owned, _ := f.p.Owned(t.Context()); owned {
		t.Fatal("a wrong proof made an owner")
	}
	rows, err := audit.List(t.Context(), f.db, 0, 10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("audit rows %v, %v; want none", rows, err)
	}
	if _, err := f.p.Claim(t.Context(), claim(tk, device(t))); !errors.Is(err, ErrExpired) {
		t.Fatalf("a right proof after 5 wrong ones: %v; want ErrExpired (rotated)", err)
	}
}

// TestClaim_Audited: the claim writes one pairing.claimed row.
func TestClaim_Audited(t *testing.T) {
	f := newFixture(t)
	if _, err := f.p.Claim(t.Context(), claim(current(t, f), device(t))); err != nil {
		t.Fatal(err)
	}
	rows, err := audit.List(t.Context(), f.db, 0, 10)
	if err != nil || len(rows) != 1 || rows[0].Action != "pairing.claimed" || rows[0].Target != testHubID {
		t.Fatalf("audit rows %+v, %v", rows, err)
	}
}

// TestClaim_BadDeviceKey: a key that is not P-256 SPKI is refused.
func TestClaim_BadDeviceKey(t *testing.T) {
	f := newFixture(t)
	req := claim(current(t, f), []byte("not a key"))
	if _, err := f.p.Claim(t.Context(), req); !errors.Is(err, ErrBadDeviceKey) {
		t.Fatalf("Claim = %v; want ErrBadDeviceKey", err)
	}
}

// TestTicketFile_RoundTrip: ticket.txt's first line is the current ticket,
// and the file shows a QR and the fingerprint, never more than that.
func TestTicketFile_RoundTrip(t *testing.T) {
	f := newFixture(t)
	tk := current(t, f)
	got, err := ReadTicketFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, tk) {
		t.Fatalf("ticket.txt holds %v; want %v", got, tk)
	}
	b, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "▀") || !strings.Contains(string(b), f.id.Fingerprint()) {
		t.Fatalf("ticket.txt has no QR or fingerprint:\n%s", b)
	}
}

// TestTicketFile_Mode: 0600 outside Windows (the ACL is checked on
// Windows by acl_windows_test.go).
func TestTicketFile_Mode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has a DACL instead of a mode")
	}
	f := newFixture(t)
	current(t, f)
	info, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v; want 0600", info.Mode().Perm())
	}
}

// TestKeep_RotatesAndStops: Keep writes a new ticket after 5 wrong proofs
// and returns once the hub is claimed (§8.1, review finding 4).
func TestKeep_RotatesAndStops(t *testing.T) {
	f := newFixture(t)
	done := make(chan struct{})
	go func() { defer close(done); f.p.Keep(t.Context()) }()
	waitFile := func(not string) *commonv1.PairingTicket {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if tk, err := ReadTicketFile(f.path); err == nil && tk.GetTicketId() != not {
				return tk
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("ticket.txt holds no new ticket")
		return nil
	}
	a := waitFile("")
	for range maxFailedClaims {
		req := claim(a, device(t))
		req.Proof[0] ^= 1
		_, _ = f.p.Claim(t.Context(), req)
	}
	b := waitFile(a.GetTicketId())
	if _, err := f.p.Claim(t.Context(), claim(b, device(t))); err != nil {
		t.Fatalf("claim with the rotated ticket: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Keep did not return after the claim")
	}
}
