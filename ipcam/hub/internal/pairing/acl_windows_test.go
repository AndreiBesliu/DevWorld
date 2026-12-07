package pairing

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestTicketFile_ACL: ticket.txt's DACL is protected and allows only
// SYSTEM, Administrators and the owner (§8.1 step 3).
func TestTicketFile_ACL(t *testing.T) {
	f := newFixture(t)
	current(t, f)
	sd, err := windows.GetNamedSecurityInfo(f.path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	s := sd.String()
	if !strings.HasPrefix(s, "D:P") {
		t.Fatalf("DACL %s is not protected", s)
	}
	for _, who := range []string{";;;WD)", ";;;BU)", ";;;AU)", ";;;IU)"} {
		if strings.Contains(s, who) {
			t.Errorf("DACL %s allows %s", s, who)
		}
	}
}
