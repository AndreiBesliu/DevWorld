//go:build !linux && !windows

package discovery

import (
	"errors"
	"net/netip"
)

// readNeighbours has no neighbour table to read on this OS: the hub runs on
// Linux and Windows.
func readNeighbours() (map[netip.Addr]string, error) {
	return nil, errors.New("discovery: no neighbour table on this OS")
}
