package onviftest

import (
	"bytes"
	"encoding/xml"
	"net"
	"strings"
)

// The simulated camera's WS-Discovery responder (ONVIF Core §7.3): a UDP
// socket on the camera's Host that answers a Probe for NetworkVideoTransmitter
// with a ProbeMatch of its device service XAddr. CI runners have no
// multicast, so the tests send their probe unicast to DiscoveryAddr; the
// hub's scan sends the same probe to the multicast group.

// probeIn is a WS-Discovery Probe's fields that the responder reads.
type probeIn struct {
	MessageID string `xml:"Header>MessageID"`
	Action    string `xml:"Header>Action"`
	Types     string `xml:"Body>Probe>Types"`
}

// actionProbe is the WS-Discovery Probe's action.
const actionProbe = "http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe"

// maxProbe bounds a Probe datagram.
const maxProbe = 64 << 10

// startDiscovery starts the responder.
func (s *Sim) startDiscovery() error {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(s.cfg.Host)})
	if err != nil {
		return err
	}
	s.discovery = conn
	go s.answerProbes(conn)
	return nil
}

// DiscoveryAddr is the responder's address, "" on a camera without one.
func (s *Sim) DiscoveryAddr() string {
	if s.discovery == nil {
		return ""
	}
	return s.discovery.LocalAddr().String()
}

// Probes is how many Probes the responder answered.
func (s *Sim) Probes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.probes
}

// answerProbes answers each Probe for a NetworkVideoTransmitter, or for
// any type, until the socket closes.
func (s *Sim) answerProbes(conn *net.UDPConn) {
	buf := make([]byte, maxProbe)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		var p probeIn
		if xml.Unmarshal(buf[:n], &p) != nil || strings.TrimSpace(p.Action) != actionProbe {
			continue
		}
		types := strings.TrimSpace(p.Types)
		if types != "" && !strings.Contains(types, "NetworkVideoTransmitter") {
			continue
		}
		s.mu.Lock()
		s.probes++
		s.mu.Unlock()
		_, _ = conn.WriteToUDP(s.probeMatch(strings.TrimSpace(p.MessageID)), from)
	}
}

// probeMatch is the ProbeMatches of the camera, in answer to relatesTo.
func (s *Sim) probeMatch(relatesTo string) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" ` +
		`xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" ` +
		`xmlns:dn="http://www.onvif.org/ver10/network/wsdl"><s:Header>` +
		`<a:MessageID>urn:uuid:` + uuidLike() + `</a:MessageID><a:RelatesTo>` + esc(relatesTo) + `</a:RelatesTo>` +
		`<a:To>http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</a:To>` +
		`<a:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/ProbeMatches</a:Action></s:Header><s:Body>` +
		`<d:ProbeMatches><d:ProbeMatch><a:EndpointReference><a:Address>urn:uuid:` + s.endpoint + `</a:Address>` +
		`</a:EndpointReference><d:Types>dn:NetworkVideoTransmitter</d:Types><d:Scopes>` +
		`onvif://www.onvif.org/type/video_encoder onvif://www.onvif.org/name/` + scopeValue(s.cfg.Brand) +
		` onvif://www.onvif.org/hardware/` + scopeValue(s.cfg.Model) + `</d:Scopes>` +
		`<d:XAddrs>` + esc(s.XAddr()) + `</d:XAddrs><d:MetadataVersion>1</d:MetadataVersion></d:ProbeMatch>` +
		`</d:ProbeMatches></s:Body></s:Envelope>`)
	return b.Bytes()
}

// scopeValue is v as a scope's last segment: spaces as %20, as cameras
// write them.
func scopeValue(v string) string {
	return esc(strings.ReplaceAll(v, " ", "%20"))
}

// uuidLike is a random UUID's text.
func uuidLike() string {
	h := randomHex(16)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
