package lanapi

import (
	"net"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// TestLan_MDNSAnnounces: a DNS-SD query for _ipcam-hub._tcp gets the
// service's PTR, an SRV on the LAN API's port, TXT v=1 alone and the
// host's addresses; nothing names the hub id.
func TestLan_MDNSAnnounces(t *testing.T) {
	h := newHub(t)
	s := h.server(t, true)
	if s.mdns == nil {
		t.Skip("UDP 5353 cannot be bound here")
	}
	q := dnsmessage.Message{Header: dnsmessage.Header{ID: 77}, Questions: []dnsmessage.Question{
		{Name: dnsmessage.MustNewName(serviceType), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET}}}
	b, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	buf := make([]byte, 9000)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := conn.WriteToUDP(b, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: mdnsPort}); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatalf("no answer: %v", err)
			}
			continue
		}
		var m dnsmessage.Message
		if err := m.Unpack(buf[:n]); err != nil {
			t.Fatal(err)
		}
		if m.ID != 77 || !m.Response {
			continue
		}
		var ptr, srv, txt, a bool
		for _, r := range m.Answers {
			switch body := r.Body.(type) {
			case *dnsmessage.PTRResource:
				ptr = ptr || r.Header.Name.String() == serviceType
			case *dnsmessage.SRVResource:
				srv = int(body.Port) == s.Port() && body.Target.String() == h.id.DNSLabel()+".local."
			case *dnsmessage.TXTResource:
				txt = len(body.TXT) == 1 && body.TXT[0] == "v=1"
			case *dnsmessage.AResource:
				a = net.IP(body.A[:]).String() == "192.168.1.10"
			}
		}
		if !ptr || !srv || !txt || !a {
			t.Fatalf("answers %v", m.Answers)
		}
		return
	}
}
