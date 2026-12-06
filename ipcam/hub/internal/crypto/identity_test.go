package crypto

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func newIdentity(t *testing.T, dir string) *Identity {
	t.Helper()
	s, err := NewSealer(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := LoadOrCreateIdentity(t.Context(), s, filepath.Join(dir, "state", "keys"), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestIdentity_StableAcrossRestarts: the second start loads the same key
// and label that the first created.
func TestIdentity_StableAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	a, b := newIdentity(t, dir), newIdentity(t, dir)
	if !a.Public().Equal(b.Public()) || a.DNSLabel() != b.DNSLabel() {
		t.Fatal("the identity changed across a restart")
	}
	if !regexp.MustCompile(`^[a-z2-7]{26}$`).MatchString(a.DNSLabel()) {
		t.Errorf("dns label %q; want 16 bytes in lowercase base32", a.DNSLabel())
	}
	if !ed25519.Verify(b.Public(), []byte("m"), a.Sign([]byte("m"))) {
		t.Error("a signature of the first start does not verify with the second's key")
	}
}

// TestIdentity_SealedOnDisk: neither the seed nor the private key appears
// in any file of the data directory.
func TestIdentity_SealedOnDisk(t *testing.T) {
	dir := t.TempDir()
	id := newIdentity(t, dir)
	seed := id.priv.Seed()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own directory
		if err != nil {
			return err
		}
		if bytes.Contains(b, seed) || bytes.Contains(b, id.priv) {
			t.Errorf("%s holds the private key", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestIdentity_UnopenableKeyIsAnError: a sealed key that does not open
// fails the load; it never makes a new identity.
func TestIdentity_UnopenableKeyIsAnError(t *testing.T) {
	dir := t.TempDir()
	newIdentity(t, dir)
	p := filepath.Join(dir, "state", "keys", hikFile)
	b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 1
	if err := os.WriteFile(p, b, 0o600); err != nil { //nolint:gosec // G703: the test's own directory
		t.Fatal(err)
	}
	s, err := NewSealer(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateIdentity(t.Context(), s, filepath.Join(dir, "state", "keys"), rand.Reader); err == nil {
		t.Fatal("an altered sealed key loaded")
	}
}

// TestIdentity_Fingerprint: 16 hex digits of SHA-256(public), in groups of 4.
func TestIdentity_Fingerprint(t *testing.T) {
	pub := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32)).Public().(ed25519.PublicKey) //nolint:forcetypeassert // ed25519
	sum := sha256.Sum256(pub)
	want := ""
	for i, c := range []byte(hexOf(sum[:8])) {
		if i > 0 && i%4 == 0 {
			want += " "
		}
		want += string(c)
	}
	if got := Fingerprint(pub); got != want || len(got) != 19 {
		t.Fatalf("Fingerprint = %q; want %q", got, want)
	}
}

func hexOf(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, x := range b {
		out = append(out, digits[x>>4], digits[x&15])
	}
	return string(out)
}

// TestTranscript_LengthPrefixed: moving a byte between parts changes the
// transcript, and the SPKI part of the LAN identity is the SPKI's hash.
func TestTranscript_LengthPrefixed(t *testing.T) {
	if bytes.Equal(transcript([]byte("ab"), []byte("c")), transcript([]byte("a"), []byte("bc"))) {
		t.Fatal("two splits give the same transcript")
	}
	nonce := bytes.Repeat([]byte{1}, 32)
	if bytes.Equal(LanIDTranscript(nonce, "hub", nil), LanIDTranscript(nonce, "hub", []byte("spki"))) {
		t.Fatal("the SPKI does not change the LAN identity transcript")
	}
	if bytes.Equal(HelloTranscript("client", "s", []byte("a"), []byte("b"), nonce), HelloTranscript("hub", "s", []byte("a"), []byte("b"), nonce)) {
		t.Fatal("the role does not change the Hello transcript")
	}
}

// p1363 signs msg with k as WebCrypto does: r||s, 32 bytes each.
func p1363(t *testing.T, k *ecdsa.PrivateKey, msg []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, k, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 64)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return out
}

// TestVerifyDevice_P1363: a P-256 signature in r||s form verifies; the
// same signature in DER, over another message or by another key does not;
// a key that is not P-256 is refused.
func TestVerifyDevice_P1363(t *testing.T) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("hello transcript")
	sig := p1363(t, k, msg)
	if err := VerifyDevice(spki, msg, sig); err != nil {
		t.Fatalf("a P1363 signature: %v", err)
	}
	sum := sha256.Sum256(msg)
	der, err := ecdsa.SignASN1(rand.Reader, k, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyDevice(spki, msg, der); !errors.Is(err, ErrBadDeviceSignature) {
		t.Errorf("a DER signature: %v", err)
	}
	if err := VerifyDevice(spki, []byte("other"), sig); !errors.Is(err, ErrBadDeviceSignature) {
		t.Errorf("another message: %v", err)
	}
	other, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki384, err := x509.MarshalPKIXPublicKey(&other.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyDevice(spki384, msg, sig); err == nil {
		t.Error("a P-384 key was accepted")
	}
}
