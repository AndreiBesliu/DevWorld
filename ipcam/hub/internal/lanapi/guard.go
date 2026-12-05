package lanapi

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// allowedOrigins are the app shells' origins (§11.5); the cloud's arrive
// with the domain.
var allowedOrigins = map[string]bool{
	"capacitor://localhost":   true,
	"https://localhost":       true,
	"http://tauri.localhost":  true,
	"https://tauri.localhost": true,
}

// cgnat is 100.64.0.0/10, which some LANs (and Tailscale) use.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// privateAddr reports whether a is on the LAN or the hub itself: loopback,
// RFC 1918 and ULA, link-local, or CGNAT.
func privateAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || cgnat.Contains(a)
}

// remotePrivate reports whether a connection's peer is on the LAN.
func remotePrivate(addr net.Addr) bool {
	ap, err := netip.ParseAddrPort(addr.String())
	return err == nil && privateAddr(ap.Addr())
}

// hostGuard answers 421 unless the Host header names the hub: one of its
// addresses with the port, or <dns_label>.local with or without it. It
// keeps a page on another name (DNS rebinding) from reaching the API.
func hostGuard(next http.Handler, s *Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.ownHost(r.Host) {
			http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ownHost reports whether host names the hub.
func (s *Server) ownHost(host string) bool {
	h, port, err := net.SplitHostPort(host)
	if err != nil {
		h, port = host, ""
	}
	if strings.EqualFold(strings.TrimSuffix(h, "."), s.label+".local") {
		return port == "" || port == s.portStr
	}
	if port != s.portStr {
		return false
	}
	a, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	a = a.Unmap().WithZone("")
	if a.IsLoopback() {
		return true
	}
	for _, own := range s.o.LANIPs() {
		if own == a {
			return true
		}
	}
	return false
}

// cors allows the app shells' origins and refuses any other: a request
// with a foreign Origin gets 403 and no handler runs.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		if !allowedOrigins[origin] {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
		h.Set("Access-Control-Expose-Headers", "Grpc-Status, Grpc-Message, Grpc-Status-Details-Bin, Connect-Content-Encoding")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST")
			h.Set("Access-Control-Allow-Headers", "Content-Type, Connect-Protocol-Version, Connect-Timeout-Ms, Connect-Accept-Encoding, X-User-Agent")
			h.Set("Access-Control-Max-Age", "7200")
			if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
				h.Set("Access-Control-Allow-Private-Network", "true")
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// HostLANIPs are the host's private addresses, without loopback: the
// certificate's names, the ticket's hints and the mDNS A records.
func HostLANIPs() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipn.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if privateAddr(ip) && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
			out = append(out, ip)
		}
	}
	return out
}
