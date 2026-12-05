package crypto

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
)

// The hub identity's files in the keys directory (§4.9): the sealed Ed25519
// seed of HIK and the DNS label, which is no secret.
const (
	hikFile      = "hik.sealed"
	dnsLabelFile = "dns_label"
	hikLabel     = "hik"
)

// The transcripts' domain prefixes (§7.6 CTR-10, §8.1, §11.5).
const (
	domainLanID = "ipcam-lan-id-v1"
	domainRTC   = "ipcam-rtc-v1"
	domainClaim = "ipcam-claim-v1"
)

// Identity is the hub's identity key HIK (Ed25519, §10.3), its DNS label
// (T25) and the signatures the spec names. The private key exists in
// plaintext only in memory; on disk it is sealed with the hub's Sealer.
type Identity struct {
	priv  ed25519.PrivateKey
	label string
}

// LoadOrCreateIdentity loads the identity from keysDir, or creates it there
// on the hub's first start with rand. A sealed key that does not open is an
// error, never a reason to make a new key: the clients pinned the old one.
func LoadOrCreateIdentity(ctx context.Context, s Sealer, keysDir string, rand io.Reader) (*Identity, error) {
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		return nil, fmt.Errorf("crypto: identity: %w", err)
	}
	sealed, err := os.ReadFile(filepath.Join(keysDir, hikFile)) //nolint:gosec // G304: the hub's own keys directory
	switch {
	case errors.Is(err, os.ErrNotExist):
		return createIdentity(ctx, s, keysDir, rand)
	case err != nil:
		return nil, fmt.Errorf("crypto: identity: %w", err)
	}
	seed, err := s.Unseal(ctx, hikLabel, sealed)
	if err != nil {
		return nil, fmt.Errorf("crypto: identity: %w", err)
	}
	defer clear(seed)
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("crypto: identity: the sealed key has the wrong size")
	}
	label, err := os.ReadFile(filepath.Join(keysDir, dnsLabelFile)) //nolint:gosec // G304: the hub's own keys directory
	if err != nil {
		return nil, fmt.Errorf("crypto: identity: %w", err)
	}
	return &Identity{priv: ed25519.NewKeyFromSeed(seed), label: strings.TrimSpace(string(label))}, nil
}

func createIdentity(ctx context.Context, s Sealer, keysDir string, rand io.Reader) (*Identity, error) {
	seed := make([]byte, ed25519.SeedSize)
	defer clear(seed)
	if _, err := io.ReadFull(rand, seed); err != nil {
		return nil, fmt.Errorf("crypto: identity: %w", err)
	}
	raw := make([]byte, 16)
	if _, err := io.ReadFull(rand, raw); err != nil {
		return nil, fmt.Errorf("crypto: identity: %w", err)
	}
	label := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw))
	sealed, err := s.Seal(ctx, hikLabel, seed)
	if err != nil {
		return nil, fmt.Errorf("crypto: identity: %w", err)
	}
	// The label first: a cut between the two writes leaves no key, so the
	// next start creates both again.
	if err := writeAtomic(filepath.Join(keysDir, dnsLabelFile), []byte(label+"\n")); err != nil {
		return nil, err
	}
	if err := writeAtomic(filepath.Join(keysDir, hikFile), sealed); err != nil {
		return nil, err
	}
	return &Identity{priv: ed25519.NewKeyFromSeed(seed), label: label}, nil
}

// writeAtomic writes b to path through a temporary file, 0600, synced.
func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: the hub's own keys directory
	if err != nil {
		return fmt.Errorf("crypto: identity: %w", err)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return fmt.Errorf("crypto: identity: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("crypto: identity: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("crypto: identity: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("crypto: identity: %w", err)
	}
	return nil
}

// Public is HIK's public key.
func (id *Identity) Public() ed25519.PublicKey { return id.priv.Public().(ed25519.PublicKey) } //nolint:forcetypeassert // always ed25519

// DNSLabel is the hub's 16 random bytes in lowercase base32 (T25).
func (id *Identity) DNSLabel() string { return id.label }

// Fingerprint is the first 16 hex digits of SHA-256(HIK public), in groups
// of 4 (T24), such as "a1b2 c3d4 e5f6 0718".
func (id *Identity) Fingerprint() string { return Fingerprint(id.Public()) }

// Fingerprint is pub's fingerprint (T24).
func Fingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	h := hex.EncodeToString(sum[:8])
	return h[0:4] + " " + h[4:8] + " " + h[8:12] + " " + h[12:16]
}

// MaxTranscriptPart is the longest part a transcript can carry: its length
// prefix is a uint16. The callers bound every part below it; the SDP
// answer, the only part the hub makes large, is checked before it is
// signed.
const MaxTranscriptPart = 1<<16 - 1

// transcript joins parts, each prefixed with its length as a big-endian
// uint16, so that no two lists of parts give the same bytes. A part longer
// than MaxTranscriptPart panics: a wrapped length would make the
// transcript ambiguous.
func transcript(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += 2 + len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		if len(p) > MaxTranscriptPart {
			panic("crypto: a transcript part is longer than MaxTranscriptPart")
		}
		out = binary.BigEndian.AppendUint16(out, uint16(len(p))) //nolint:gosec // G115: checked above
		out = append(out, p...)
	}
	return out
}

// LanIDTranscript is what GetIdentity signs (§11.5): spki is the SPKI of
// the TLS certificate that serves the answer, or nil for the signature that
// browsers check (mode 1).
func LanIDTranscript(nonce []byte, hubID string, spki []byte) []byte {
	parts := [][]byte{[]byte(domainLanID), nonce, []byte(hubID)}
	if spki != nil {
		sum := sha256.Sum256(spki)
		parts = append(parts, sum[:])
	}
	return transcript(parts...)
}

// AnswerTranscript is what an SDP answer's signature covers (§8.3 step 3).
func AnswerTranscript(offer, answer, sessionID string) []byte {
	sum := sha256.Sum256([]byte(offer))
	return transcript(sum[:], []byte(answer), []byte(sessionID))
}

// HelloTranscript is what Hello's signatures cover (CTR-10); role is
// "client" or "hub".
func HelloTranscript(role, sessionID string, fpClient, fpHub, clientNonce []byte) []byte {
	return transcript([]byte(domainRTC), []byte(role), []byte(sessionID), fpClient, fpHub, clientNonce)
}

// ClaimTranscript is what the claim's HMAC covers (§8.1 step 5).
func ClaimTranscript(hubID, accountID string, dkSPKI, nonce []byte) []byte {
	return transcript([]byte(domainClaim), []byte(hubID), []byte(accountID), dkSPKI, nonce)
}

// Sign signs msg with HIK. Callers pass one of the transcripts above, or
// the deterministic encoding of a PairingResult.
func (id *Identity) Sign(msg []byte) []byte { return ed25519.Sign(id.priv, msg) }

// ErrBadDeviceSignature means a device key's signature does not verify.
var ErrBadDeviceSignature = errors.New("crypto: the device signature does not verify")

// VerifyDevice checks sig, an ECDSA P-256 signature in IEEE-P1363 form
// (r||s, 64 bytes, as WebCrypto gives it, APP-20), over msg with the device
// key dkSPKI (DER SPKI).
func VerifyDevice(dkSPKI, msg, sig []byte) error {
	pub, err := ParseDeviceKey(dkSPKI)
	if err != nil {
		return err
	}
	if len(sig) != 64 {
		return ErrBadDeviceSignature
	}
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	sum := sha256.Sum256(msg)
	if !ecdsa.Verify(pub, sum[:], r, s) {
		return ErrBadDeviceSignature
	}
	return nil
}

// ParseDeviceKey parses a device key: DER SPKI of an ECDSA P-256 key.
func ParseDeviceKey(spki []byte) (*ecdsa.PublicKey, error) {
	k, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		return nil, fmt.Errorf("crypto: device key: %w", err)
	}
	pub, ok := k.(*ecdsa.PublicKey)
	if !ok || pub.Curve.Params().Name != "P-256" {
		return nil, errors.New("crypto: device key: not ECDSA P-256")
	}
	return pub, nil
}
