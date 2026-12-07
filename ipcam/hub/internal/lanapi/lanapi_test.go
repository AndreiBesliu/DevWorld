package lanapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
)

const testHubID = "0190f5a4-7b2c-7def-8abc-0123456789ab"

// clock is a settable time.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// hub is the pieces a Server stands on, which survive its restarts.
type hub struct {
	dir     string
	id      *crypto.Identity
	sealer  crypto.Sealer
	pairing *pairing.Pairing
	clock   *clock
	ips     []netip.Addr
	mu      sync.Mutex
}

func newHub(t *testing.T) *hub {
	t.Helper()
	dir := t.TempDir()
	db, err := catalog.Open(t.Context(), filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sealer, err := crypto.NewSealer(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := crypto.LoadOrCreateIdentity(t.Context(), sealer, filepath.Join(dir, "keys"), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "certs"), 0o700); err != nil {
		t.Fatal(err)
	}
	h := &hub{dir: dir, id: id, sealer: sealer, clock: &clock{t: time.Now()},
		ips: []netip.Addr{netip.MustParseAddr("192.168.1.10")}}
	h.pairing = pairing.New(pairing.Deps{Catalog: db, Identity: id, HubID: testHubID, TicketPath: filepath.Join(dir, "ticket.txt"),
		Now: h.clock.Now, Rand: rand.Reader, Log: slog.New(slog.DiscardHandler)})
	return h
}

func (h *hub) lanIPs() []netip.Addr {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]netip.Addr(nil), h.ips...)
}

// fakeSessions answers every offer with a fixed session.
type fakeSessions struct{}

func (fakeSessions) Accept(_ context.Context, offer string) (string, string, []byte, error) {
	return "0190f5a4-7b2c-7def-8abc-000000000001", "answer to " + offer, []byte("sig"), nil
}
func (fakeSessions) AddCandidate(string, string) error { return nil }

// server starts a Server of h on a free loopback port, started now.
func (h *hub) server(t *testing.T, mdns bool) *Server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s, err := New(ctx, Options{Addr: "127.0.0.1:0", HubID: testHubID, Identity: h.id, Pairing: h.pairing, Sessions: fakeSessions{},
		CertDir: filepath.Join(h.dir, "certs"), Sealer: h.sealer, LANIPs: h.lanIPs, StartedAt: h.clock.Now(), MDNS: mdns,
		Now: h.clock.Now})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return s
}

func (s *Server) url(scheme string) string { return scheme + "://127.0.0.1:" + strconv.Itoa(s.Port()) }

// tlsClient trusts any certificate and records the server's SPKI, as the
// app's lan-http plugin does before it checks GetIdentity's signature.
func tlsClient(spki *[]byte) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // G402: the test pins HIK's signature over the SPKI instead
		VerifyConnection: func(cs tls.ConnectionState) error {
			if spki != nil {
				*spki = cs.PeerCertificates[0].RawSubjectPublicKeyInfo
			}
			return nil
		}}}}
}

// TestLan_GetIdentityCoversSPKI (§11.5 mode 2): the signature covers the
// nonce, the hub id and the SPKI the client saw; the other one leaves the
// SPKI out.
func TestLan_GetIdentityCoversSPKI(t *testing.T) {
	h := newHub(t)
	s := h.server(t, false)
	var spki []byte
	c := hubv1connect.NewLanServiceClient(tlsClient(&spki), s.url("https"))
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	res, err := c.GetIdentity(t.Context(), connect.NewRequest(&hubv1.GetIdentityRequest{Nonce: nonce}))
	if err != nil {
		t.Fatal(err)
	}
	m := res.Msg
	pub := ed25519.PublicKey(m.GetHubPublicKey())
	if m.GetHubId() != testHubID || !pub.Equal(h.id.Public()) || m.GetFingerprint() != h.id.Fingerprint() || m.GetOwned() {
		t.Fatalf("GetIdentity %v", m)
	}
	if len(spki) == 0 || !bytes.Equal(spki, s.SPKI()) {
		t.Fatal("the client saw another certificate")
	}
	if !ed25519.Verify(pub, crypto.LanIDTranscript(nonce, testHubID, spki), m.GetSignature()) {
		t.Fatal("the signature does not cover the SPKI the client saw")
	}
	if !ed25519.Verify(pub, crypto.LanIDTranscript(nonce, testHubID, nil), m.GetSignatureNoSpki()) {
		t.Fatal("the signature without the SPKI does not verify")
	}
	if _, err := c.GetIdentity(t.Context(), connect.NewRequest(&hubv1.GetIdentityRequest{Nonce: nonce[:31]})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a short nonce: %v", err)
	}
}

func get(t *testing.T, c *http.Client, url, host string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// TestLan_PairPageWindow (FLW-28): an unowned hub shows /pair for 30 min
// after its start, again after a restart, and never once it has an owner.
func TestLan_PairPageWindow(t *testing.T) {
	h := newHub(t)
	s := h.server(t, false)
	plain := &http.Client{Timeout: 10 * time.Second}
	code, _, body := get(t, plain, s.url("http")+"/pair", "")
	if code != http.StatusOK || !strings.Contains(body, h.id.Fingerprint()) || !strings.Contains(body, "▀") {
		t.Fatalf("at 0 min: %d", code)
	}
	h.clock.Add(pairWindow + time.Second)
	if code, _, _ := get(t, plain, s.url("http")+"/pair", ""); code != http.StatusNotFound {
		t.Fatalf("at 30 min 1 s: %d; want 404", code)
	}
	s2 := h.server(t, false) // a restart
	if code, _, _ := get(t, plain, s2.url("http")+"/pair", ""); code != http.StatusOK {
		t.Fatalf("after a restart: %d; want 200", code)
	}
	claim(t, h)
	if code, _, _ := get(t, plain, s2.url("http")+"/pair", ""); code != http.StatusNotFound {
		t.Fatalf("after the claim: %d; want 404", code)
	}
	if code, _, _ := get(t, plain, s2.url("http")+"/", ""); code != http.StatusNotFound {
		t.Fatalf("/: %d; want 404", code)
	}
}

// claim pairs a new device as the owner, and returns its request.
func claim(t *testing.T, h *hub) *hubv1.PairDeviceRequest {
	t.Helper()
	tk, err := h.pairing.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	req := pairRequest(t, tk.GetTicketId(), tk.GetSecret())
	if _, err := h.pairing.Claim(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	return req
}

func pairRequest(t *testing.T, ticketID string, secret []byte) *hubv1.PairDeviceRequest {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	return &hubv1.PairDeviceRequest{TicketId: ticketID, DevicePublicKey: spki, Nonce: nonce, DeviceName: "Galaxy A54",
		Proof: pairing.Proof(secret, testHubID, "", spki, nonce)}
}

// TestLan_PairPageNoScript: the page runs no script and cannot be framed.
func TestLan_PairPageNoScript(t *testing.T) {
	h := newHub(t)
	s := h.server(t, false)
	code, hdr, body := get(t, &http.Client{Timeout: 10 * time.Second}, s.url("http")+"/pair", "")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if strings.Contains(strings.ToLower(body), "<script") || strings.Contains(strings.ToLower(body), "javascript:") {
		t.Fatal("the pair page holds a script")
	}
	if csp := hdr.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("CSP %q", csp)
	}
	if hdr.Get("Cache-Control") != "no-store" {
		t.Fatal("the page may be cached")
	}
}

// TestLan_HostGuard: a Host that does not name the hub gets 421, on TLS
// and on plain HTTP; the hub's own names pass.
func TestLan_HostGuard(t *testing.T) {
	h := newHub(t)
	s := h.server(t, false)
	port := strconv.Itoa(s.Port())
	for _, c := range []struct {
		url  string
		cl   *http.Client
		host string
		want int
	}{
		{s.url("http") + "/pair", &http.Client{}, "evil.example", http.StatusMisdirectedRequest},
		{s.url("http") + "/pair", &http.Client{}, "evil.example:" + port, http.StatusMisdirectedRequest},
		{s.url("http") + "/pair", &http.Client{}, "192.168.1.99:" + port, http.StatusMisdirectedRequest},
		{s.url("http") + "/pair", &http.Client{}, "192.168.1.10:1", http.StatusMisdirectedRequest},
		{s.url("http") + "/pair", &http.Client{}, "192.168.1.10:" + port, http.StatusOK},
		{s.url("http") + "/pair", &http.Client{}, h.id.DNSLabel() + ".local", http.StatusOK},
		{s.url("https") + "/", tlsClient(nil), "evil.example", http.StatusMisdirectedRequest},
	} {
		if code, _, _ := get(t, c.cl, c.url, c.host); code != c.want {
			t.Errorf("%s Host %q: %d; want %d", c.url, c.host, code, c.want)
		}
	}
}

// TestLan_CORS: each app shell's origin passes its preflight; another
// origin is refused before any handler.
func TestLan_CORS(t *testing.T) {
	h := newHub(t)
	s := h.server(t, false)
	c := tlsClient(nil)
	preflight := func(origin string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, s.url("https")+"/ipcam.hub.v1.LanService/GetIdentity", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "POST")
		req.Header.Set("Access-Control-Request-Headers", "content-type,connect-protocol-version")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
	for origin := range allowedOrigins {
		resp := preflight(origin)
		if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != origin {
			t.Errorf("%s: %d %q", origin, resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
		}
	}
	if resp := preflight("https://evil.example"); resp.StatusCode != http.StatusForbidden || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("evil origin: %d", resp.StatusCode)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.url("https")+"/ipcam.hub.v1.LanService/GetIdentity",
		strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a call from an evil origin: %d", resp.StatusCode)
	}
}

// TestLan_OnlyLanService (T12): no other service is reachable on 7443.
func TestLan_OnlyLanService(t *testing.T) {
	h := newHub(t)
	s := h.server(t, false)
	cams := hubv1connect.NewCameraServiceClient(tlsClient(nil), s.url("https"))
	if _, err := cams.ListCameras(t.Context(), connect.NewRequest(&hubv1.ListCamerasRequest{})); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("ListCameras over 7443: %v; want a 404 (unimplemented)", err)
	}
	lan := hubv1connect.NewLanServiceClient(tlsClient(nil), s.url("https"))
	res, err := lan.Offer(t.Context(), connect.NewRequest(&hubv1.OfferRequest{OfferSdp: "v=0"}))
	if err != nil || res.Msg.GetAnswerSdp() != "answer to v=0" {
		t.Fatalf("Offer: %v, %v", res, err)
	}
}

// TestLan_PairDeviceOnce (X3): the first device becomes the owner; a
// second one is refused with failed_precondition, and a used ticket too.
func TestLan_PairDeviceOnce(t *testing.T) {
	h := newHub(t)
	s := h.server(t, false)
	lan := hubv1connect.NewLanServiceClient(tlsClient(nil), s.url("https"))
	tk, err := h.pairing.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	req := pairRequest(t, tk.GetTicketId(), tk.GetSecret())
	res, err := lan.PairDevice(t.Context(), connect.NewRequest(req))
	if err != nil || res.Msg.GetResult().GetHubId() != testHubID {
		t.Fatalf("PairDevice: %v, %v", res, err)
	}
	if _, err := lan.PairDevice(t.Context(), connect.NewRequest(pairRequest(t, tk.GetTicketId(), tk.GetSecret()))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("a second device: %v; want failed_precondition", err)
	}
	id, err := lan.GetIdentity(t.Context(), connect.NewRequest(&hubv1.GetIdentityRequest{Nonce: make([]byte, 32)}))
	if err != nil || !id.Msg.GetOwned() {
		t.Fatalf("GetIdentity after the claim: %v, %v", id, err)
	}
}

// TestLan_CertStableAcrossRestart: a restart keeps the certificate; a new
// address reissues it with the same key; the key is sealed on disk.
func TestLan_CertStableAcrossRestart(t *testing.T) {
	h := newHub(t)
	s1 := h.server(t, false)
	spki1, der1 := s1.SPKI(), s1.currentCert().tls.Certificate[0]
	s2 := h.server(t, false)
	if !bytes.Equal(der1, s2.currentCert().tls.Certificate[0]) {
		t.Fatal("a restart issued a new certificate")
	}
	leaf := s2.currentCert().tls.Leaf
	if leaf.DNSNames[0] != h.id.DNSLabel()+".local" || len(leaf.IPAddresses) != 1 || leaf.IPAddresses[0].String() != "192.168.1.10" {
		t.Fatalf("SANs %v %v", leaf.DNSNames, leaf.IPAddresses)
	}
	if d := leaf.NotAfter.Sub(leaf.NotBefore); d < certValidity || d > certValidity+2*time.Hour {
		t.Fatalf("validity %v", d)
	}
	h.mu.Lock()
	h.ips = append(h.ips, netip.MustParseAddr("10.0.0.7"))
	h.mu.Unlock()
	h.clock.Add(namesCheck + time.Second)
	c := s2.currentCert()
	if bytes.Equal(der1, c.tls.Certificate[0]) || len(c.tls.Leaf.IPAddresses) != 2 {
		t.Fatal("a new address did not reissue the certificate")
	}
	if !bytes.Equal(spki1, c.spki) {
		t.Fatal("the reissued certificate has another key")
	}
	key, ok := c.tls.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		t.Fatal("not an ECDSA key")
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := key.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(h.dir, "certs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(h.dir, "certs", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, der) || bytes.Contains(b, raw) {
			t.Fatalf("%s holds the TLS key in the clear", e.Name())
		}
	}
}

func TestPrivateAddr(t *testing.T) {
	for s, want := range map[string]bool{
		"127.0.0.1": true, "192.168.1.2": true, "10.1.2.3": true, "172.16.0.1": true, "100.64.1.1": false,
		"169.254.1.1": true, "fe80::1": true, "fd00::1": true, "::ffff:192.168.1.2": true,
		"8.8.8.8": false, "100.128.0.1": false, "2001:db8::1": false, "172.32.0.1": false,
	} {
		if got := privateAddr(netip.MustParseAddr(s)); got != want {
			t.Errorf("%s: %v", s, got)
		}
	}
}

// failingListener fails every Accept with a lasting error.
type failingListener struct{ net.Listener }

func (failingListener) Accept() (net.Conn, error) {
	return nil, errors.New("accept: too many open files")
}

// TestServe_ReturnsWhenAcceptFails: a listener that stops accepting ends
// Serve with its error, so the hub marks the LAN API down (review
// finding 11).
func TestServe_ReturnsWhenAcceptFails(t *testing.T) {
	h := newHub(t)
	s, err := New(t.Context(), Options{Addr: "127.0.0.1:0", HubID: testHubID, Identity: h.id, Pairing: h.pairing, Sessions: fakeSessions{},
		CertDir: filepath.Join(h.dir, "certs"), Sealer: h.sealer, LANIPs: h.lanIPs, StartedAt: h.clock.Now(), Now: h.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	s.ln = failingListener{s.ln}
	done := make(chan error, 1)
	go func() { done <- s.Serve(t.Context()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Serve returned nil after Accept failed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve kept running after Accept failed")
	}
}
