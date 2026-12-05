package discovery

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// vendorsJSON is the vendor table: OUI prefixes, banner substrings and
// vendor-specific ports of the MVP vendors.
//
//go:embed vendors.json
var vendorsJSON []byte

// vendorTable is vendorsJSON decoded.
type vendorTable struct {
	OUI     map[string]string `json:"oui"`
	Banners []struct {
		Match  string `json:"match"`
		Vendor string `json:"vendor"`
	} `json:"banners"`
	Ports map[string]string `json:"ports"`
}

// vendors is the decoded vendor table.
var vendors = sync.OnceValue(func() vendorTable {
	var t vendorTable
	if err := json.Unmarshal(vendorsJSON, &t); err != nil {
		panic("discovery: vendors.json: " + err.Error())
	}
	return t
})

// vendorFromOUI is the vendor of a MAC address's OUI, "" when unknown.
func vendorFromOUI(mac string) string {
	return vendors().OUI[ouiOf(mac)]
}

// ouiOf is a MAC address's OUI as "AA:BB:CC", "" for one that is not a MAC.
func ouiOf(mac string) string {
	hw, err := net.ParseMAC(strings.TrimSpace(mac))
	if err != nil || len(hw) < 3 {
		return ""
	}
	return strings.ToUpper(hw[:3].String())
}

// vendorFromBanner is the vendor that a Server header or a scope names, ""
// when none.
func vendorFromBanner(banner string) string {
	b := strings.ToLower(banner)
	for _, e := range vendors().Banners {
		if strings.Contains(b, e.Match) {
			return e.Vendor
		}
	}
	return ""
}

// vendorFromPort is the vendor of a vendor-specific port, "" for another.
func vendorFromPort(port int) string {
	return vendors().Ports[strconv.Itoa(port)]
}

// probeTimeout bounds each fingerprint request.
const probeTimeout = 2 * time.Second

// maxHead bounds the response head a fingerprint reads.
const maxHead = 16 << 10

// portKind is what a port answered: RTSP, HTTP, or nothing it understood.
type portKind int

const (
	portUnknown portKind = iota
	portRTSP
	portHTTP
)

// rtspOptions sends an RTSP OPTIONS without credentials to addr, and says
// whether an RTSP or an HTTP server answered, with its Server header.
func rtspOptions(ctx context.Context, dial dialFunc, addr string) (portKind, string) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return portUnknown, ""
	}
	defer func() { _ = conn.Close() }()
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	req := "OPTIONS rtsp://" + addr + "/ RTSP/1.0\r\nCSeq: 1\r\nUser-Agent: ipcam-hub\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return portUnknown, ""
	}
	r := bufio.NewReader(io.LimitReader(conn, maxHead))
	status, err := r.ReadString('\n')
	if err != nil {
		return portUnknown, ""
	}
	var kind portKind
	switch {
	case strings.HasPrefix(status, "RTSP/1."):
		kind = portRTSP
	case strings.HasPrefix(status, "HTTP/1."):
		kind = portHTTP
	default:
		return portUnknown, ""
	}
	server := ""
	for {
		line, err := r.ReadString('\n')
		line = strings.TrimSpace(line)
		if err != nil || line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "server") {
			server = cleanText(v)
		}
	}
	return kind, server
}

// httpClient is a client of one fingerprint: dial's connections, no proxy,
// no redirect, no keep-alive.
func httpClient(dial dialFunc) *http.Client {
	return &http.Client{
		Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true, Proxy: nil,
			ResponseHeaderTimeout: probeTimeout, MaxResponseHeaderBytes: maxHead},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       probeTimeout,
	}
}

// httpBanner is the Server header of GET / at addr, without credentials;
// ok when an HTTP server answered.
func httpBanner(ctx context.Context, dial dialFunc, addr string) (server string, ok bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/", nil)
	if err != nil {
		return "", false
	}
	resp, err := httpClient(dial).Do(req)
	if err != nil {
		return "", false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHead))
	_ = resp.Body.Close()
	return cleanText(resp.Header.Get("Server")), true
}

// onvifTimeRequest is GetSystemDateAndTime, which ONVIF answers without a
// login.
const onvifTimeRequest = `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" ` +
	`xmlns:tds="http://www.onvif.org/ver10/device/wsdl"><s:Body><tds:GetSystemDateAndTime/></s:Body></s:Envelope>`

// onvifAnswers reports whether addr's device service answers
// GetSystemDateAndTime, without credentials, with a SOAP envelope (a fault
// that asks for a login counts: the service is on).
func onvifAnswers(ctx context.Context, dial dialFunc, addr string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/onvif/device_service",
		strings.NewReader(onvifTimeRequest))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", `application/soap+xml; charset=utf-8`)
	resp, err := httpClient(dial).Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxHead))
	return bytes.Contains(body, []byte("Envelope")) &&
		(bytes.Contains(body, []byte("SystemDateAndTime")) || bytes.Contains(body, []byte("Fault")))
}

// neighbourCache reads the OS's neighbour table at most once a second: a
// scan's connects fill it as they go.
type neighbourCache struct {
	read func() (map[netip.Addr]string, error)

	mu    sync.Mutex
	at    time.Time
	table map[netip.Addr]string
}

// mac is host's MAC address from the neighbour table, "" when unknown.
func (n *neighbourCache) mac(host netip.Addr) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.read == nil {
		return ""
	}
	if time.Since(n.at) > time.Second {
		if t, err := n.read(); err == nil {
			n.table = t
		}
		n.at = time.Now()
	}
	return n.table[host]
}
