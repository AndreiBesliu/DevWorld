package live

import (
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// scrubber removes the parts of a camera URL and its credentials from error
// text, and every IP address (ported from the spike's source/rtsp.go,
// PH0-22): a dial error carries the address a name resolved to.
type scrubber struct{ replacer *strings.Replacer }

const redacted = "<redacted>"

var (
	ipv4Literal = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	// ipv6Candidate matches a run of the characters of an IPv6 address, with
	// an optional zone, that holds a colon. redactIPv6 checks that it is one.
	ipv6Candidate = regexp.MustCompile(`[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[0-9A-Za-z_.-]+)?`)
)

func newScrubber(secrets ...string) *scrubber {
	secrets = slices.Clone(secrets)
	// strings.Replacer prefers the earlier of two matches at one position.
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	var oldnew []string
	for _, s := range secrets {
		if s != "" {
			oldnew = append(oldnew, s, redacted)
		}
	}
	return &scrubber{replacer: strings.NewReplacer(oldnew...)}
}

func (s *scrubber) text(err error) string {
	if err == nil {
		return ""
	}
	text := redactIPv6(s.replacer.Replace(err.Error()))
	return ipv4Literal.ReplaceAllString(text, redacted)
}

// redactIPv6 replaces the IPv6 addresses in text, which it finds as the
// longest prefix of each candidate that parses as one.
func redactIPv6(text string) string {
	return ipv6Candidate.ReplaceAllStringFunc(text, func(candidate string) string {
		if strings.Count(candidate, ":") < 2 {
			return candidate
		}
		for end := len(candidate); end >= 2; end-- {
			if _, err := netip.ParseAddr(candidate[:end]); err == nil {
				return redacted + candidate[end:]
			}
		}
		return candidate
	})
}
