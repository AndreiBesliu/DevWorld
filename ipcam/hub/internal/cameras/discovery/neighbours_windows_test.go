package discovery

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

// TestNeighbours_ParseIPNetTable: valid rows are read, invalid ones and
// non-Ethernet addresses are left out, and the OS's table reads.
func TestNeighbours_ParseIPNetTable(t *testing.T) {
	buf := make([]byte, 4+3*ipNetRowSize)
	binary.LittleEndian.PutUint32(buf, 3)
	row := func(i int, mac []byte, ip [4]byte, typ uint32) {
		r := buf[4+i*ipNetRowSize:]
		binary.LittleEndian.PutUint32(r[4:], uint32(len(mac))) //nolint:gosec // G115: a test MAC
		copy(r[8:], mac)
		copy(r[16:], ip[:])
		binary.LittleEndian.PutUint32(r[20:], typ)
	}
	row(0, []byte{0x28, 0x57, 0xbe, 1, 2, 3}, [4]byte{192, 168, 1, 10}, 3)
	row(1, []byte{0x28, 0x57, 0xbe, 1, 2, 4}, [4]byte{192, 168, 1, 11}, ipNetTypeInvalid)
	row(2, []byte{1, 2, 3, 4}, [4]byte{192, 168, 1, 12}, 3)
	table := parseIPNetTable(buf)
	if len(table) != 1 || table[netip.MustParseAddr("192.168.1.10")] != "28:57:be:01:02:03" {
		t.Errorf("table = %v", table)
	}
	if _, err := readNeighbours(); err != nil {
		t.Errorf("readNeighbours: %v", err)
	}
}
