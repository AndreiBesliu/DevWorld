package cameras

import (
	"strings"
	"testing"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
)

// kinds is the checked warnings' kinds.
func kinds(ws []*hubv1.SecurityWarning) map[hubv1.SecurityWarningKind]bool {
	out := map[hubv1.SecurityWarningKind]bool{}
	for _, w := range ws {
		if w.GetChecked() {
			out[w.GetKind()] = true
		}
	}
	return out
}

func TestWarnings_DefaultPassword(t *testing.T) {
	for _, tc := range []struct {
		brand, pass string
		want        bool
	}{
		{"Hikvision", "12345", true},
		{"Dahua", "888888", true},
		{"Uniview", "123456", true},
		{"Reolink", "", true},
		{"SomeBrand", "admin", true},
		{"Hikvision", "a-long-Unique-pass-91", false},
	} {
		ws := Warnings(tc.brand, "viewer", tc.pass)
		if got := kinds(ws)[hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_DEFAULT_PASSWORD]; got != tc.want {
			t.Errorf("Warnings(%s, %q): DEFAULT_PASSWORD %v; want %v", tc.brand, tc.pass, got, tc.want)
		}
		for _, w := range ws {
			for k, v := range w.GetParams() {
				if tc.pass != "" && strings.Contains(v, tc.pass) && k != "vendor" {
					t.Errorf("warning %v holds the password in %s", w.GetKind(), k)
				}
			}
		}
	}
}

func TestWarnings_WeakAdmin(t *testing.T) {
	if !kinds(Warnings("Hikvision", "admin", "Ab3$xyz"))[hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_WEAK_ADMIN] {
		t.Error("admin with 7 characters is not WEAK_ADMIN")
	}
	if kinds(Warnings("Hikvision", "admin", "Ab3$xyz9"))[hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_WEAK_ADMIN] {
		t.Error("admin with 8 characters is WEAK_ADMIN")
	}
	if kinds(Warnings("Hikvision", "viewer", "Ab3$"))[hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_WEAK_ADMIN] {
		t.Error("a short password of another user is WEAK_ADMIN")
	}
}

func TestWarnings_NoCloudChecksAreNotChecked(t *testing.T) {
	want := map[hubv1.SecurityWarningKind]string{
		hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_EXPOSED_PORTS:       ReasonNeedsPortCheck,
		hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_VULNERABLE_FIRMWARE: ReasonNeedsFirmwareFeed,
	}
	for _, w := range Warnings("Dahua", "viewer", "a-long-Unique-pass-91") {
		reason, ok := want[w.GetKind()]
		if !ok {
			t.Errorf("unexpected warning %v", w.GetKind())
			continue
		}
		if w.GetChecked() || w.GetReason() != reason {
			t.Errorf("%v: checked %v, reason %q; want not checked, %q", w.GetKind(), w.GetChecked(), w.GetReason(), reason)
		}
		delete(want, w.GetKind())
	}
	if len(want) != 0 {
		t.Errorf("missing: %v", want)
	}
}
