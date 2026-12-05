package discovery

import (
	"net"
	"net/netip"
)

// maxBits is the widest subnet the scan covers: a wider one is cut to the
// /24 that holds the hub's address (ARH-02).
const maxBits = 24

// interfacePrefixes are the IPv4 addresses, with their prefixes, of the
// hub's up, non-loopback interfaces.
func interfacePrefixes() ([]netip.Prefix, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipn.IP.To4())
			if !ok {
				continue
			}
			bits, _ := ipn.Mask.Size()
			out = append(out, netip.PrefixFrom(ip, bits))
		}
	}
	return out, nil
}

// scanPrefixes are the subnets the scan covers, from the hub's addresses:
// private IPv4 subnets only (RFC 1918), each at most a /24, without
// duplicates. A public, loopback or link-local address gives none.
func scanPrefixes(addrs []netip.Prefix) []netip.Prefix {
	var out []netip.Prefix
	seen := map[netip.Prefix]bool{}
	for _, p := range addrs {
		ip := p.Addr().Unmap()
		if !ip.Is4() || !ip.IsPrivate() || p.Bits() <= 0 {
			continue
		}
		bits := max(p.Bits(), maxBits)
		if bits > 30 {
			continue
		}
		q := netip.PrefixFrom(ip, bits).Masked()
		if !seen[q] {
			seen[q] = true
			out = append(out, q)
		}
	}
	return out
}

// hosts are the host addresses of prefixes, without the network and
// broadcast addresses and without skip (the hub's own).
func hosts(prefixes []netip.Prefix, skip map[netip.Addr]bool) []netip.Addr {
	var out []netip.Addr
	for _, p := range prefixes {
		p = p.Masked()
		last := lastAddr(p)
		for a := p.Addr().Next(); a.IsValid() && a.Less(last); a = a.Next() {
			if !skip[a] {
				out = append(out, a)
			}
		}
	}
	return out
}

// lastAddr is p's broadcast address.
func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Addr().As4()
	host := 32 - p.Bits()
	for i := 3; i >= 0 && host > 0; i-- {
		n := min(host, 8)
		b[i] |= byte(1<<n - 1)
		host -= n
	}
	return netip.AddrFrom4(b)
}
