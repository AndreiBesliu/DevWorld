// Package lanapi is the hub's LAN endpoint on TCP 7443 (§4.2, §11.5, T42):
// TLS with a self-signed certificate that GetIdentity's HIK signature
// covers, serving LanService alone; plain HTTP on the same port for the
// pair page of a new hub (FLW-28); and the mDNS announcement of
// _ipcam-hub._tcp.
package lanapi

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rpc"
)

// DefaultPort is the LAN API's TCP port (HUB-02).
const DefaultPort = 7443

// The listener's limits.
const (
	firstByteTimeout  = 10 * time.Second
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 2 * time.Minute
	// namesCheck is how often the certificate's names are compared with
	// the hub's addresses.
	namesCheck = time.Minute
)

// Pairing is what the LAN API needs of pairing.Pairing.
type Pairing interface {
	rpc.LanPairing
	Current(ctx context.Context) (*commonv1.PairingTicket, error)
}

// Options configure a Server.
type Options struct {
	// Addr is the TCP address, ":7443"; ":0" picks a port (tests).
	Addr     string
	HubID    string
	Identity *crypto.Identity
	Pairing  Pairing
	Sessions rpc.LanSessions
	// CertDir holds the certificate and its sealed key (<data>/state/certs).
	CertDir string
	Sealer  crypto.Sealer
	// LANIPs are the hub's private addresses: the certificate's names and
	// the Host header's allowed values.
	LANIPs func() []netip.Addr
	// StartedAt opens the pair page's window.
	StartedAt time.Time
	// MDNS announces the service on the LAN.
	MDNS bool
	Now  func() time.Time
	Rand io.Reader
	Log  *slog.Logger
}

// Server is the LAN endpoint.
type Server struct {
	o       Options
	ln      net.Listener
	label   string
	portStr string
	mdns    *responder

	mu      sync.Mutex
	cert    *lanCert
	checked time.Time
}

// New loads or issues the certificate and binds the port; Serve serves it.
func New(ctx context.Context, o Options) (*Server, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Rand == nil {
		o.Rand = rand.Reader
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.LANIPs == nil {
		o.LANIPs = func() []netip.Addr { return nil }
	}
	s := &Server{o: o, label: o.Identity.DNSLabel()}
	cert, err := loadOrIssueCert(ctx, o.Sealer, o.CertDir, s.names(), o.Now(), o.Rand)
	if err != nil {
		return nil, err
	}
	s.cert, s.checked = cert, o.Now()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", o.Addr)
	if err != nil {
		return nil, fmt.Errorf("lanapi: %w", err)
	}
	s.ln = ln
	s.portStr = strconv.Itoa(s.Port())
	if o.MDNS {
		r, err := newResponder(s.label, uint16(s.Port()), o.LANIPs, o.Log) //nolint:gosec // G115: a TCP port
		if err != nil {
			// The LAN API works without it: the app also has the
			// ticket's address hints.
			o.Log.Warn("mdns unavailable; the hub is not announced", "error", err.Error())
		}
		s.mdns = r
	}
	return s, nil
}

// Port is the bound TCP port.
func (s *Server) Port() int {
	if a, ok := s.ln.Addr().(*net.TCPAddr); ok {
		return a.Port
	}
	return 0
}

// SPKI is the SPKI of the certificate that serves TLS now.
func (s *Server) SPKI() []byte { return s.currentCert().spki }

// names are the certificate's wanted SANs now.
func (s *Server) names() certNames {
	var ips []netip.Addr
	for _, a := range s.o.LANIPs() {
		if a = a.Unmap(); privateAddr(a) && !a.IsLoopback() {
			ips = append(ips, a)
		}
	}
	return certNames{ips: ips, dns: s.label + ".local"}
}

// currentCert is the certificate, reissued when the hub's addresses
// changed since the last check.
func (s *Server) currentCert() *lanCert {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.o.Now()
	if now.Sub(s.checked) < namesCheck {
		return s.cert
	}
	s.checked = now
	names := s.names()
	if names.match(s.cert.tls.Leaf) && now.Add(renewBefore).Before(s.cert.tls.Leaf.NotAfter) {
		return s.cert
	}
	c, err := loadOrIssueCert(context.Background(), s.o.Sealer, s.o.CertDir, names, now, s.o.Rand)
	if err != nil {
		s.o.Log.Warn("lan certificate not reissued; the old one stays", "error", err.Error())
		return s.cert
	}
	s.o.Log.Info("lan certificate reissued for new addresses", "addresses", len(names.ips))
	s.cert = c
	return c
}

// Serve serves until ctx ends, then closes the listener and waits for
// the servers. Connections from outside the LAN are closed at once.
func (s *Server) Serve(ctx context.Context) error {
	tlsL, plainL := newChanListener(s.ln.Addr()), newChanListener(s.ln.Addr())
	lan := rpc.NewLan(rpc.LanDeps{HubID: s.o.HubID, Identity: s.o.Identity, Pairing: s.o.Pairing, Sessions: s.o.Sessions,
		SPKI: s.SPKI, Log: s.o.Log})
	tlsSrv := &http.Server{
		Handler:           hostGuard(cors(lan), s),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &s.currentCert().tls, nil },
		},
		ErrorLog: slog.NewLogLogger(s.o.Log.Handler(), slog.LevelDebug),
	}
	plainSrv := &http.Server{
		Handler:           hostGuard(s.plainHandler(), s),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(s.o.Log.Handler(), slog.LevelDebug),
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var wg sync.WaitGroup
	wg.Go(func() { _ = tlsSrv.ServeTLS(tlsL, "", "") })
	wg.Go(func() { _ = plainSrv.Serve(plainL) })
	if s.mdns != nil {
		wg.Go(func() { s.mdns.run(ctx) })
	}
	acceptDone := make(chan error, 1)
	go func() { acceptDone <- s.accept(ctx, tlsL, plainL) }()
	var err error
	select {
	case <-ctx.Done():
		_ = s.ln.Close()
		err = <-acceptDone
	case err = <-acceptDone: // the listener failed: stop serving and say so
		stop()
		_ = s.ln.Close()
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tlsSrv.Shutdown(sctx)
	_ = plainSrv.Shutdown(sctx)
	tlsL.close()
	plainL.close()
	wg.Wait()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// accept sorts each connection by its first byte: a TLS handshake
// (0x16) to the TLS server, anything else to the plain one.
func (s *Server) accept(ctx context.Context, tlsL, plainL *chanListener) error {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return net.ErrClosed
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		if !remotePrivate(c.RemoteAddr()) {
			_ = c.Close()
			continue
		}
		go func() {
			_ = c.SetReadDeadline(time.Now().Add(firstByteTimeout))
			br := bufio.NewReader(c)
			b, err := br.Peek(1)
			if err != nil {
				_ = c.Close()
				return
			}
			_ = c.SetReadDeadline(time.Time{})
			pc := &peekedConn{Conn: c, r: br}
			if b[0] == 0x16 {
				tlsL.push(pc)
			} else {
				plainL.push(pc)
			}
		}()
	}
}

// peekedConn is a connection whose first bytes were peeked.
type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// chanListener is a listener fed by accept.
type chanListener struct {
	addr  net.Addr
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newChanListener(addr net.Addr) *chanListener {
	return &chanListener{addr: addr, conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *chanListener) push(c net.Conn) {
	select {
	case l.conns <- c:
	case <-l.done:
		_ = c.Close()
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) close() { l.once.Do(func() { close(l.done) }) }

// Close is the server's; the listener closes with Serve.
func (l *chanListener) Close() error { l.close(); return nil }

func (l *chanListener) Addr() net.Addr { return l.addr }
