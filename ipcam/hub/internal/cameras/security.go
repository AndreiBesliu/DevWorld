package cameras

import (
	_ "embed"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
)

// defaultPasswordsJSON is the brands' factory passwords (security.go's
// table), from their public manuals.
//
//go:embed testdata/default_passwords.json
var defaultPasswordsJSON []byte

// defaultPasswords is defaultPasswordsJSON decoded: brand (lower case, "*"
// for every brand) to passwords.
var defaultPasswords = sync.OnceValue(func() map[string][]string {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(defaultPasswordsJSON, &m); err != nil {
		panic("cameras: default_passwords.json: " + err.Error())
	}
	out := map[string][]string{}
	for k, v := range m {
		if strings.HasPrefix(k, "_") {
			continue
		}
		var list []string
		if err := json.Unmarshal(v, &list); err != nil {
			panic("cameras: default_passwords.json: " + k + ": " + err.Error())
		}
		out[k] = list
	}
	return out
})

// minAdminPassword is the shortest password of an admin account that is
// not WEAK_ADMIN.
const minAdminPassword = 8

// The reasons of the checks that Warnings cannot run yet.
const (
	// ReasonNeedsPortCheck: the exposed ports are checked from outside, by
	// the cloud's PortCheckRequest (F1-11 or Phase 2).
	ReasonNeedsPortCheck = "needs_cloud_port_check"
	// ReasonNeedsFirmwareFeed: vulnerable firmware is checked against the
	// signed CDN feed, which comes after Faza 0-bis.
	ReasonNeedsFirmwareFeed = "needs_signed_firmware_feed"
)

// Warnings are the security warnings of a camera of brand with the login
// user and pass (§8.2 step 8). It compares locally only: it never logs in
// again, and no warning holds the password. DEFAULT_PASSWORD is a factory
// password of the brand (or of every brand), WEAK_ADMIN an admin account
// with a password under 8 characters. The exposed ports and the firmware
// are returned unchecked, with the reason.
func Warnings(brand, user, pass string) []*hubv1.SecurityWarning {
	var out []*hubv1.SecurityWarning
	table := defaultPasswords()
	b := strings.ToLower(strings.TrimSpace(brand))
	if slices.Contains(table["*"], pass) || (b != "" && slices.Contains(table[b], pass)) {
		out = append(out, &hubv1.SecurityWarning{Kind: hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_DEFAULT_PASSWORD, Checked: true,
			Params: map[string]string{"vendor": brand}})
	}
	if strings.EqualFold(strings.TrimSpace(user), "admin") && len([]rune(pass)) < minAdminPassword {
		out = append(out, &hubv1.SecurityWarning{Kind: hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_WEAK_ADMIN, Checked: true,
			Params: map[string]string{"min_length": "8"}})
	}
	out = append(out,
		&hubv1.SecurityWarning{Kind: hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_EXPOSED_PORTS, Reason: ReasonNeedsPortCheck},
		&hubv1.SecurityWarning{Kind: hubv1.SecurityWarningKind_SECURITY_WARNING_KIND_VULNERABLE_FIRMWARE, Reason: ReasonNeedsFirmwareFeed})
	return out
}
