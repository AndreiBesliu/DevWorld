package pairing

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ticketSDDL allows SYSTEM, Administrators and the file's owner (the user
// that runs the hub, or the one that installed it), and inherits nothing.
const ticketSDDL = "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;OW)"

// createTicketFile creates path, which must not exist, with ticket.txt's
// DACL already in place (§8.1 step 3): no moment exists where the secret
// is on disk under the folder's inherited ACL.
func createTicketFile(path string) (*os.File, error) {
	sd, err := windows.SecurityDescriptorFromString(ticketSDDL)
	if err != nil {
		return nil, fmt.Errorf("pairing: acl: %w", err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("pairing: %w", err)
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, fmt.Errorf("pairing: %w", err)
	}
	return os.NewFile(uintptr(h), path), nil
}
