package discovery

import (
	"net/netip"
	"strings"
	"testing"
)

// TestNeighbours_ParseProcARP: complete entries are read, incomplete ones
// (flags 0x0) and garbage are left out.
func TestNeighbours_ParseProcARP(t *testing.T) {
	table := parseProcARP(strings.NewReader(
		"IP address       HW type     Flags       HW address            Mask     Device\n" +
			"192.168.1.10     0x1         0x2         28:57:be:11:22:33     *        eth0\n" +
			"192.168.1.11     0x1         0x0         00:00:00:00:00:00     *        eth0\n" +
			"garbage\n"))
	if len(table) != 1 || table[netip.MustParseAddr("192.168.1.10")] != "28:57:be:11:22:33" {
		t.Errorf("table = %v", table)
	}
}
