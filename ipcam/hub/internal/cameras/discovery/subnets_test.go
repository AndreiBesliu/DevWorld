package discovery

import (
	"net/netip"
	"slices"
	"testing"
)

// TestSubnets_CappedAt24AndPrivateOnly (ARH-02): a /16 interface gives the
// /24 that holds its address, a /25 stays a /25, a public, loopback or
// link-local address gives nothing, and the hub's own address is not a
// target.
func TestSubnets_CappedAt24AndPrivateOnly(t *testing.T) {
	in := []netip.Prefix{
		netip.MustParsePrefix("192.168.7.20/16"),
		netip.MustParsePrefix("10.1.2.200/25"),
		netip.MustParsePrefix("8.8.8.8/24"),
		netip.MustParsePrefix("127.0.0.1/8"),
		netip.MustParsePrefix("169.254.3.4/16"),
		netip.MustParsePrefix("192.168.7.21/24"),
	}
	got := scanPrefixes(in)
	want := []netip.Prefix{netip.MustParsePrefix("192.168.7.0/24"), netip.MustParsePrefix("10.1.2.128/25")}
	if !slices.Equal(got, want) {
		t.Fatalf("scanPrefixes = %v; want %v", got, want)
	}
	hs := hosts(got, map[netip.Addr]bool{netip.MustParseAddr("192.168.7.20"): true})
	if len(hs) != 253+126 {
		t.Errorf("%d hosts; want 253 + 126", len(hs))
	}
	for _, h := range hs {
		if h == netip.MustParseAddr("192.168.7.20") || h == netip.MustParseAddr("192.168.7.0") ||
			h == netip.MustParseAddr("192.168.7.255") || h == netip.MustParseAddr("10.1.2.128") || h == netip.MustParseAddr("10.1.2.255") {
			t.Errorf("host %v is the hub, a network or a broadcast address", h)
		}
	}
	if got := lastAddr(netip.MustParsePrefix("10.1.2.128/25")); got != netip.MustParseAddr("10.1.2.255") {
		t.Errorf("lastAddr = %v", got)
	}
}
