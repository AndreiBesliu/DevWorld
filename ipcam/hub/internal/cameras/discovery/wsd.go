package discovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// wsdMulticast is WS-Discovery's multicast group and port.
const wsdMulticast = "239.255.255.250:3702"

// maxDatagram bounds a ProbeMatch the scan reads.
const maxDatagram = 64 << 10

// probeMatch is what a WS-Discovery ProbeMatch says of a device: its
// device service XAddrs and its scopes.
type probeMatch struct {
	Matches []struct {
		XAddrs string `xml:"XAddrs"`
		Scopes string `xml:"Scopes"`
		Types  string `xml:"Types"`
	} `xml:"Body>ProbeMatches>ProbeMatch"`
}

// wsdHit is a device that answered a Probe.
type wsdHit struct {
	host          netip.Addr
	port          int
	vendor, model string
}

// probeMessage is a WS-Discovery Probe for types ("" for any type).
func probeMessage(types string) []byte {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	h := hex.EncodeToString(id)
	typ := ""
	if types != "" {
		typ = `<d:Types>` + types + `</d:Types>`
	}
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" ` +
		`xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" ` +
		`xmlns:dn="http://www.onvif.org/ver10/network/wsdl"><s:Header><a:MessageID>urn:uuid:` +
		h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32] + `</a:MessageID>` +
		`<a:To>urn:schemas-xmlsoap-org:ws:2005:04:discovery</a:To>` +
		`<a:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe</a:Action></s:Header>` +
		`<s:Body><d:Probe>` + typ + `</d:Probe></s:Body></s:Envelope>`)
}

// probeWSD sends a typed (NetworkVideoTransmitter) and an untyped Probe to
// to, then reports each device that answers until ctx ends.
func probeWSD(ctx context.Context, listen func() (net.PacketConn, error), to string, hit func(wsdHit)) {
	conn, err := listen()
	if err != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer func() { _ = conn.Close() }()
	dst, err := net.ResolveUDPAddr("udp4", to)
	if err != nil {
		return
	}
	for _, typ := range []string{"dn:NetworkVideoTransmitter", ""} {
		if _, err := conn.WriteTo(probeMessage(typ), dst); err != nil {
			return
		}
	}
	buf := make([]byte, maxDatagram)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		n, _, err := conn.ReadFrom(buf)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			continue
		}
		for _, h := range parseProbeMatch(buf[:n]) {
			hit(h)
		}
	}
}

// parseProbeMatch is the devices of a ProbeMatches datagram: the host and
// port of each IPv4 http XAddr, and the vendor and model of its scopes.
func parseProbeMatch(b []byte) []wsdHit {
	var pm probeMatch
	if xml.Unmarshal(b, &pm) != nil {
		return nil
	}
	var out []wsdHit
	for _, m := range pm.Matches[:min(len(pm.Matches), 16)] {
		vendor, model := scopesVendorModel(m.Scopes)
		for _, x := range strings.Fields(m.XAddrs)[:min(len(strings.Fields(m.XAddrs)), 8)] {
			u, err := url.Parse(x)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
				continue
			}
			ip, err := netip.ParseAddr(u.Hostname())
			if err != nil || !ip.Is4() {
				continue
			}
			port := 80
			if u.Scheme == "https" {
				port = 443
			}
			if p, err := strconv.Atoi(u.Port()); err == nil && p > 0 && p < 65536 {
				port = p
			}
			out = append(out, wsdHit{host: ip, port: port, vendor: vendor, model: model})
			break
		}
	}
	return out
}

// scopesVendorModel reads the onvif://www.onvif.org/name/ and /hardware/
// scopes: the vendor (from the name, by the vendor table, else as it is)
// and the model.
func scopesVendorModel(scopes string) (vendor, model string) {
	for _, s := range strings.Fields(scopes) {
		v, ok := strings.CutPrefix(s, "onvif://www.onvif.org/")
		if !ok {
			continue
		}
		key, val, ok := strings.Cut(v, "/")
		if !ok {
			continue
		}
		val, err := url.PathUnescape(val)
		if err != nil {
			continue
		}
		val = cleanText(val)
		switch key {
		case "name":
			vendor = vendorFromBanner(val)
			if vendor == "" {
				vendor = val
			}
		case "hardware":
			model = val
		}
	}
	return vendor, model
}

// cleanText is s as a vendor or model to show: printable, at most 64
// characters.
func cleanText(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 64 {
		s = string(r[:64])
	}
	return s
}
