package pairing

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// ticketSDDL allows SYSTEM, Administrators and the file's owner (the user
// that runs the hub, or the one that installed it), and inherits nothing.
const ticketSDDL = "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;OW)"

// restrictTicketFile sets ticket.txt's DACL (§8.1 step 3).
func restrictTicketFile(path string) error {
	sd, err := windows.SecurityDescriptorFromString(ticketSDDL)
	if err != nil {
		return fmt.Errorf("pairing: acl: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("pairing: acl: %w", err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("pairing: acl: %w", err)
	}
	return nil
}
