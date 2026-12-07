//go:build !linux

package recording

import "os"

// preallocate gives f size bytes; on NTFS extending a file allocates its
// clusters.
func preallocate(f *os.File, size int64) error { return f.Truncate(size) }
