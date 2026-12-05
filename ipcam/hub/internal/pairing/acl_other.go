//go:build !windows

package pairing

// restrictTicketFile does nothing beyond the 0600 mode the file was
// written with, in the 0700 pairing folder.
func restrictTicketFile(string) error { return nil }
