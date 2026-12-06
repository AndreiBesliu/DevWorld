package lanapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
)

// The DNS-SD service the hub announces (§4.2): its TXT carries v=1 alone;
// the hub id is not broadcast, GetIdentity proves it.
const (
	serviceType = "_ipcam-hub._tcp.local."
	servicesAll = "_services._dns-sd._udp.local."
	mdnsTTL     = 120
	mdnsPort    = 5353
)

var mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}

// responder answers mDNS queries for the hub's service, host name and
// addresses, and announces them at start.
type responder struct {
	conn     *net.UDPConn
	pc       *ipv4.PacketConn
	instance dnsmessage.Name // <instance>._ipcam-hub._tcp.local.
	host     dnsmessage.Name // <dns_label>.local.
	service  dnsmessage.Name
	all      dnsmessage.Name
	port     uint16
	ips      func() []netip.Addr
	log      *slog.Logger
}

// newResponder binds the shared mDNS port and joins the group on every
// multicast interface with a private IPv4 address; joining fails only
// when no interface takes it.
func newResponder(label string, port uint16, ips func() []netip.Addr, log *slog.Logger) (*responder, error) {
	lc := net.ListenConfig{Control: reuseAddr}
	pconn, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf("0.0.0.0:%d", mdnsPort))
	if err != nil {
		return nil, fmt.Errorf("lanapi: mdns: %w", err)
	}
	conn, ok := pconn.(*net.UDPConn)
	if !ok {
		_ = pconn.Close()
		return nil, errors.New("lanapi: mdns: not a UDP socket")
	}
	pc := ipv4.NewPacketConn(conn)
	ifaces, _ := net.Interfaces()
	joined := 0
	for i := range ifaces {
		if ifaces[i].Flags&net.FlagUp == 0 || ifaces[i].Flags&net.FlagMulticast == 0 || !hasPrivateV4(&ifaces[i]) {
			continue
		}
		if pc.JoinGroup(&ifaces[i], mdnsGroup) == nil {
			joined++
		}
	}
	if joined == 0 {
		log.Warn("mdns: no interface joined the group; only unicast queries are answered")
	}
	_ = pc.SetMulticastTTL(255)
	_ = pc.SetMulticastLoopback(true)
	r := &responder{conn: conn, pc: pc, port: port, ips: ips, log: log}
	inst := "ipcam-hub-" + label[:min(8, len(label))]
	if r.instance, err = dnsmessage.NewName(inst + "." + serviceType); err == nil {
		if r.host, err = dnsmessage.NewName(label + ".local."); err == nil {
			if r.service, err = dnsmessage.NewName(serviceType); err == nil {
				r.all, err = dnsmessage.NewName(servicesAll)
			}
		}
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("lanapi: mdns: %w", err)
	}
	return r, nil
}

// hasPrivateV4 reports whether ifc has a private (LAN) IPv4 address.
func hasPrivateV4(ifc *net.Interface) bool {
	addrs, err := ifc.Addrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && privateAddr(p.Addr()) {
			return true
		}
	}
	return false
}

// run answers queries until ctx ends; it announces the service at start
// and says goodbye at the end.
func (r *responder) run(ctx context.Context) {
	stop := context.AfterFunc(ctx, func() { _ = r.conn.SetReadDeadline(time.Now()) })
	defer stop()
	go func() {
		for i := range 2 {
			if i > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
			r.send(r.answers(true, true, true, mdnsTTL), mdnsGroup)
		}
	}()
	buf := make([]byte, 9000)
	for {
		n, from, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				r.send(r.answers(true, true, true, 0), mdnsGroup) // goodbye
				_ = r.conn.Close()
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			r.log.Warn("mdns: read failed; the responder stops", "error", err.Error())
			_ = r.conn.Close()
			return
		}
		r.handle(buf[:n], from)
	}
}

// handle answers one query: to the group, or to the sender when it asked
// for a unicast answer or is not an mDNS port (a legacy query, RFC 6762
// §6.7), with the query's id and question.
func (r *responder) handle(msg []byte, from *net.UDPAddr) {
	if a, ok := netip.AddrFromSlice(from.IP); !ok || !privateAddr(a) {
		return // only the LAN learns the hub's names
	}
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil || h.Response {
		return
	}
	qs, err := p.AllQuestions()
	if err != nil {
		return
	}
	var ptr, srv, addr, unicast bool
	var asked []dnsmessage.Question
	for _, q := range qs {
		if q.Class&0x8000 != 0 {
			unicast = true
		}
		hit := true
		switch {
		case eqName(q.Name, r.service) && (q.Type == dnsmessage.TypePTR || q.Type == dnsmessage.TypeALL):
			ptr = true
		case eqName(q.Name, r.all) && (q.Type == dnsmessage.TypePTR || q.Type == dnsmessage.TypeALL):
			ptr = true
		case eqName(q.Name, r.instance):
			srv = true
		case eqName(q.Name, r.host) && (q.Type == dnsmessage.TypeA || q.Type == dnsmessage.TypeALL):
			addr = true
		default:
			hit = false
		}
		if hit {
			asked = append(asked, dnsmessage.Question{Name: q.Name, Type: q.Type, Class: dnsmessage.ClassINET})
		}
	}
	if !ptr && !srv && !addr {
		return
	}
	ans := r.answers(ptr, srv || ptr, true, mdnsTTL)
	if from.Port != mdnsPort {
		ans.ID = h.ID
		ans.Questions = asked
		r.send(ans, from)
		return
	}
	if unicast {
		r.send(ans, from)
		return
	}
	r.send(ans, mdnsGroup)
}

func eqName(a, b dnsmessage.Name) bool { return strings.EqualFold(a.String(), b.String()) }

// answers are the hub's records: the service's PTR, its SRV and TXT, and
// the host's A records, with ttl (0 says goodbye).
func (r *responder) answers(ptr, srv, addr bool, ttl uint32) dnsmessage.Message {
	m := dnsmessage.Message{Header: dnsmessage.Header{Response: true, Authoritative: true}}
	hdr := func(name dnsmessage.Name, flush bool) dnsmessage.ResourceHeader {
		class := dnsmessage.ClassINET
		if flush {
			class |= 0x8000 // cache-flush: the hub owns these records
		}
		return dnsmessage.ResourceHeader{Name: name, Class: class, TTL: ttl}
	}
	if ptr {
		m.Answers = append(m.Answers,
			dnsmessage.Resource{Header: hdr(r.service, false), Body: &dnsmessage.PTRResource{PTR: r.instance}},
			dnsmessage.Resource{Header: hdr(r.all, false), Body: &dnsmessage.PTRResource{PTR: r.service}})
	}
	if srv {
		m.Answers = append(m.Answers,
			dnsmessage.Resource{Header: hdr(r.instance, true), Body: &dnsmessage.SRVResource{Target: r.host, Port: r.port}},
			dnsmessage.Resource{Header: hdr(r.instance, true), Body: &dnsmessage.TXTResource{TXT: []string{"v=1"}}})
	}
	if addr {
		for _, a := range r.ips() {
			if a.Is4() {
				m.Answers = append(m.Answers, dnsmessage.Resource{Header: hdr(r.host, true), Body: &dnsmessage.AResource{A: a.As4()}})
			}
		}
	}
	return m
}

func (r *responder) send(m dnsmessage.Message, to *net.UDPAddr) {
	b, err := m.Pack()
	if err != nil {
		r.log.Warn("mdns: pack failed", "error", err.Error())
		return
	}
	_, _ = r.conn.WriteToUDP(b, to)
}
