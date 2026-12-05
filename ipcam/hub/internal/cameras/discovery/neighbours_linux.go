package discovery

import (
	"bufio"
	"io"
	"net/netip"
	"os"
	"strings"
)

// readNeighbours is the IPv4 neighbour table, address to MAC, from
// /proc/net/arp.
func readNeighbours() (map[netip.Addr]string, error) {
	f, err := os.Open("/proc/net/arp")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return parseProcARP(f), nil
}

// parseProcARP parses /proc/net/arp: "IP address HW type Flags HW address
// Mask Device", one header line. Incomplete entries (flags 0x0) are left
// out.
func parseProcARP(r io.Reader) map[netip.Addr]string {
	out := map[netip.Addr]string{}
	sc := bufio.NewScanner(io.LimitReader(r, 1<<20))
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue
		}
		f := strings.Fields(sc.Text())
		if len(f) < 4 || f[2] == "0x0" {
			continue
		}
		ip, err := netip.ParseAddr(f[0])
		if err != nil || ouiOf(f[3]) == "" {
			continue
		}
		out[ip] = f[3]
	}
	return out
}
