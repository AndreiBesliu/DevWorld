package discovery

import (
	"net/netip"
	"strings"
	"testing"
)

// TestFingerprint_Vendors: OUIs, banners, scopes and vendor ports give the
// MVP vendors; unknown ones give nothing.
func TestFingerprint_Vendors(t *testing.T) {
	for mac, want := range map[string]string{
		"28:57:be:11:22:33": "Hikvision", "3C-EF-8C-00-00-01": "Dahua", "ec:71:db:aa:bb:cc": "Reolink",
		"00:11:22:33:44:55": "", "not a mac": "",
	} {
		if got := vendorFromOUI(mac); got != want {
			t.Errorf("vendorFromOUI(%q) = %q; want %q", mac, got, want)
		}
	}
	for banner, want := range map[string]string{
		"App-webs/": "Hikvision", "DNVRS-Webs": "Hikvision", "Reolink Web Server": "Reolink", "lighttpd/1.4": "",
	} {
		if got := vendorFromBanner(banner); got != want {
			t.Errorf("vendorFromBanner(%q) = %q; want %q", banner, got, want)
		}
	}
	if vendorFromPort(37777) != "Dahua" || vendorFromPort(80) != "" {
		t.Error("vendorFromPort")
	}
	v, m := scopesVendorModel("onvif://www.onvif.org/type/video_encoder onvif://www.onvif.org/name/HIKVISION%20DS " +
		"onvif://www.onvif.org/hardware/DS-2CD2143G2-I")
	if v != "Hikvision" || m != "DS-2CD2143G2-I" {
		t.Errorf("scopes = %q %q", v, m)
	}
	if v, _ := scopesVendorModel("onvif://www.onvif.org/name/Acme"); v != "Acme" {
		t.Errorf("an unknown name gives %q", v)
	}
	if _, m := scopesVendorModel("onvif://www.onvif.org/hardware/" + strings.Repeat("x", 200)); len(m) != 64 {
		t.Errorf("a long model is %d characters", len(m))
	}
}

// TestWSD_ParseProbeMatch: a ProbeMatch gives the XAddr's host and port and
// the scopes' vendor and model; an IPv6 or non-http XAddr is skipped.
func TestWSD_ParseProbeMatch(t *testing.T) {
	hits := parseProbeMatch([]byte(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" ` +
		`xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery"><s:Body><d:ProbeMatches><d:ProbeMatch>` +
		`<d:Scopes>onvif://www.onvif.org/name/Dahua onvif://www.onvif.org/hardware/IPC-HDW</d:Scopes>` +
		`<d:XAddrs>http://[fe80::1]/onvif/device_service http://192.168.1.20:8080/onvif/device_service</d:XAddrs>` +
		`</d:ProbeMatch></d:ProbeMatches></s:Body></s:Envelope>`))
	if len(hits) != 1 || hits[0].host != netip.MustParseAddr("192.168.1.20") || hits[0].port != 8080 ||
		hits[0].vendor != "Dahua" || hits[0].model != "IPC-HDW" {
		t.Errorf("hits = %+v", hits)
	}
	if hits := parseProbeMatch([]byte("<not")); hits != nil {
		t.Errorf("garbage gives %+v", hits)
	}
}
