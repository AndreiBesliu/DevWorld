package lanapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
)

// The LAN certificate (T42): self-signed, its key sealed under certLabel.
const (
	certLabel    = "lan-tls"
	certValidity = 825 * 24 * time.Hour
	// renewBefore reissues a certificate this close to its end.
	renewBefore = 30 * 24 * time.Hour
	certFile    = "lan.crt"
	keyFile     = "lan-key.sealed"
)

// lanCert is the certificate that serves 7443 and its SPKI.
type lanCert struct {
	tls  tls.Certificate
	spki []byte
}

// certNames are the certificate's SANs: the hub's private IPs and
// <dns_label>.local.
type certNames struct {
	ips []netip.Addr
	dns string
}

func (n certNames) match(c *x509.Certificate) bool {
	if len(c.DNSNames) != 1 || c.DNSNames[0] != n.dns || len(c.IPAddresses) != len(n.ips) {
		return false
	}
	have := make([]netip.Addr, 0, len(c.IPAddresses))
	for _, ip := range c.IPAddresses {
		a, ok := netip.AddrFromSlice(ip)
		if !ok {
			return false
		}
		have = append(have, a.Unmap())
	}
	slices.SortFunc(have, func(a, b netip.Addr) int { return a.Compare(b) })
	return slices.Equal(have, n.ips)
}

// loadOrIssueCert loads the certificate under dir, and issues a new one,
// with the same key, when it is missing, names other addresses, or ends
// within renewBefore. The key is created and sealed on first use.
func loadOrIssueCert(ctx context.Context, s crypto.Sealer, dir string, names certNames, now time.Time, rnd io.Reader) (*lanCert, error) {
	slices.SortFunc(names.ips, func(a, b netip.Addr) int { return a.Compare(b) })
	key, err := loadOrCreateKey(ctx, s, dir, rnd)
	if err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(filepath.Join(dir, certFile)); err == nil { //nolint:gosec // G304: the hub's own certs folder
		if blk, _ := pem.Decode(b); blk != nil && blk.Type == "CERTIFICATE" {
			c, err := x509.ParseCertificate(blk.Bytes)
			if err == nil && names.match(c) && now.Add(renewBefore).Before(c.NotAfter) && samePublic(c, key) {
				return &lanCert{tls: tls.Certificate{Certificate: [][]byte{c.Raw}, PrivateKey: key, Leaf: c}, spki: c.RawSubjectPublicKeyInfo}, nil
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("lanapi: read the certificate: %w", err)
	}
	serial, err := randSerial(rnd)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: names.dns},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(certValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{names.dns},
	}
	for _, a := range names.ips {
		tmpl.IPAddresses = append(tmpl.IPAddresses, net.IP(a.AsSlice()))
	}
	der, err := x509.CreateCertificate(rnd, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("lanapi: issue the certificate: %w", err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("lanapi: %w", err)
	}
	if err := writeAtomic(filepath.Join(dir, certFile), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})); err != nil {
		return nil, err
	}
	return &lanCert{tls: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: c}, spki: c.RawSubjectPublicKeyInfo}, nil
}

func samePublic(c *x509.Certificate, key *ecdsa.PrivateKey) bool {
	pub, ok := c.PublicKey.(*ecdsa.PublicKey)
	return ok && pub.Equal(&key.PublicKey)
}

func randSerial(rnd io.Reader) (*big.Int, error) {
	b := make([]byte, 16)
	if _, err := io.ReadFull(rnd, b); err != nil {
		return nil, fmt.Errorf("lanapi: %w", err)
	}
	return new(big.Int).SetBytes(b), nil
}

// loadOrCreateKey is the certificate's ECDSA P-256 key, sealed on disk.
func loadOrCreateKey(ctx context.Context, s crypto.Sealer, dir string, rnd io.Reader) (*ecdsa.PrivateKey, error) {
	path := filepath.Join(dir, keyFile)
	sealed, err := os.ReadFile(path) //nolint:gosec // G304: the hub's own certs folder
	if err == nil {
		der, err := s.Unseal(ctx, certLabel, sealed)
		if err != nil {
			return nil, fmt.Errorf("lanapi: unseal the TLS key: %w", err)
		}
		k, err := x509.ParsePKCS8PrivateKey(der)
		if err != nil {
			return nil, fmt.Errorf("lanapi: the TLS key: %w", err)
		}
		ek, ok := k.(*ecdsa.PrivateKey)
		if !ok || ek.Curve != elliptic.P256() {
			return nil, errors.New("lanapi: the TLS key is not ECDSA P-256")
		}
		return ek, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("lanapi: read the TLS key: %w", err)
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rnd)
	if err != nil {
		return nil, fmt.Errorf("lanapi: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, fmt.Errorf("lanapi: %w", err)
	}
	sealed, err = s.Seal(ctx, certLabel, der)
	clear(der)
	if err != nil {
		return nil, fmt.Errorf("lanapi: seal the TLS key: %w", err)
	}
	if err := writeAtomic(path, sealed); err != nil {
		return nil, err
	}
	return k, nil
}

// writeAtomic writes b to path through a temporary file, 0600, synced.
func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: the hub's own certs folder
	if err != nil {
		return fmt.Errorf("lanapi: %w", err)
	}
	if _, err := io.Copy(f, bytes.NewReader(b)); err != nil {
		_ = f.Close()
		return fmt.Errorf("lanapi: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("lanapi: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("lanapi: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("lanapi: %w", err)
	}
	return nil
}
