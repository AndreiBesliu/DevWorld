//go:build linux

package recording

import (
	"os"

	"golang.org/x/sys/unix"
)

// preallocate gives f size bytes of real blocks, not a sparse hole.
func preallocate(f *os.File, size int64) error {
	return unix.Fallocate(int(f.Fd()), 0, 0, size) //nolint:gosec // G115: a file descriptor fits an int
}
