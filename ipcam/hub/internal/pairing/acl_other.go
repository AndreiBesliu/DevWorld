//go:build !windows

package pairing

import (
	"fmt"
	"os"
)

// createTicketFile creates path, which must not exist, with mode 0600 in
// the 0700 pairing folder.
func createTicketFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: the hub's pairing folder
	if err != nil {
		return nil, fmt.Errorf("pairing: %w", err)
	}
	return f, nil
}
