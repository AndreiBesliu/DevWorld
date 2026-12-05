package discovery

import (
	"encoding/binary"
	"net"
	"net/netip"
	"syscall"
	"unsafe"
)

// getIPNetTable is iphlpapi's GetIpNetTable: the IPv4 neighbour table as
// MIB_IPNETTABLE, a count then MIB_IPNETROW rows of 24 bytes.
var getIPNetTable = syscall.NewLazyDLL("iphlpapi.dll").NewProc("GetIpNetTable")

// The MIB_IPNETROW layout: dwIndex, dwPhysAddrLen, bPhysAddr[8], dwAddr,
// dwType.
const (
	ipNetRowSize     = 24
	ipNetTypeInvalid = 2
	errInsufficient  = 122 // ERROR_INSUFFICIENT_BUFFER
)

// maxNeighbourTable bounds the table's buffer.
const maxNeighbourTable = 4 << 20

// readNeighbours is the IPv4 neighbour table, address to MAC.
func readNeighbours() (map[netip.Addr]string, error) {
	size := uint32(16 << 10)
	for {
		buf := make([]byte, size)
		r, _, _ := getIPNetTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0) //nolint:gosec // G103: GetIpNetTable takes the buffer and its size by pointer
		switch {
		case r == 0:
			return parseIPNetTable(buf), nil
		case r == errInsufficient && size <= maxNeighbourTable:
			continue
		}
		return nil, syscall.Errno(r)
	}
}

// parseIPNetTable parses a MIB_IPNETTABLE, leaving out invalid entries.
func parseIPNetTable(buf []byte) map[netip.Addr]string {
	out := map[netip.Addr]string{}
	if len(buf) < 4 {
		return out
	}
	n := int(binary.LittleEndian.Uint32(buf))
	for i := range n {
		row := buf[4+i*ipNetRowSize:]
		if len(row) < ipNetRowSize {
			break
		}
		hwLen := int(binary.LittleEndian.Uint32(row[4:]))
		typ := binary.LittleEndian.Uint32(row[20:])
		if hwLen != 6 || typ == ipNetTypeInvalid {
			continue
		}
		ip := netip.AddrFrom4([4]byte(row[16:20]))
		out[ip] = net.HardwareAddr(row[8:14]).String()
	}
	return out
}
