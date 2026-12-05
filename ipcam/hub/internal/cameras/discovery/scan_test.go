package discovery

import (
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// portOf is the port of a URL or a host:port.
func portOf(t *testing.T, s string) int {
	t.Helper()
	if u, err := url.Parse(s); err == nil && u.Port() != "" {
		s = u.Host
	}
	_, p, err := net.SplitHostPort(s)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// lab is three simulated cameras, each on a loopback address of its own:
// ONVIF on (with WS-Discovery), ONVIF off, and RTSP only.
type lab struct {
	onvifOn, onvifOff, rtspOnly *onviftest.Sim
	opts                        Options
}

// newLab starts the cameras, and the scan options that point at them.
func newLab(t *testing.T) lab {
	t.Helper()
	start := func(cfg onviftest.Config) *onviftest.Sim {
		cfg.User, cfg.Pass, cfg.RTSP = "admin", "SENT"+"INEL-pass", &onviftest.RTSP{}
		s := onviftest.New(cfg)
		t.Cleanup(s.Close)
		return s
	}
	l := lab{
		onvifOn:  start(onviftest.Config{Host: "127.0.0.2", Discovery: true, Brand: "HIKVISION", Model: "DS-2CD1043", WebServer: "App-webs/"}),
		onvifOff: start(onviftest.Config{Host: "127.0.0.3", OnvifOff: true, WebServer: "Reolink"}),
		rtspOnly: start(onviftest.Config{Host: "127.0.0.4", NoHTTP: true}),
	}
	var ports []int
	for _, s := range []*onviftest.Sim{l.onvifOn, l.onvifOff, l.rtspOnly} {
		if s.XAddr() != "" {
			ports = append(ports, portOf(t, s.XAddr()))
		}
		ports = append(ports, portOf(t, s.RTSPURL(onviftest.MainProfile)))
	}
	l.opts = Options{
		Targets: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/29")},
		Ports:   ports,
		WSDAddr: l.onvifOn.DiscoveryAddr(),
		Neighbours: func() (map[netip.Addr]string, error) {
			return map[netip.Addr]string{netip.MustParseAddr("127.0.0.4"): "ec:71:db:00:00:01"}, nil
		},
		MaxDuration: 10 * time.Second,
	}
	return l
}

// scanLab scans the lab and returns each host's last state.
func scanLab(t *testing.T, l lab) map[string]Found {
	t.Helper()
	var mu sync.Mutex
	last := map[string]Found{}
	start := time.Now()
	Scan(t.Context(), l.opts, func(f Found) {
		mu.Lock()
		last[f.Host.String()] = f
		mu.Unlock()
	})
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the scan took %v", d)
	}
	return last
}

// TestScan_FindsSimulatedCameras (FLW-06 on loopback): the three cameras
// are found with their ONVIF and RTSP states, vendors and model.
func TestScan_FindsSimulatedCameras(t *testing.T) {
	l := newLab(t)
	got := scanLab(t, l)
	on, off, rtsp := got["127.0.0.2"], got["127.0.0.3"], got["127.0.0.4"]
	if on.Onvif != StateOn || on.OnvifPort != portOf(t, l.onvifOn.XAddr()) || on.RTSP != StateOn ||
		on.Vendor != "Hikvision" || on.Model != "DS-2CD1043" || len(on.Ports) != 2 {
		t.Errorf("ONVIF camera = %+v", on)
	}
	if off.Onvif != StateOff || off.RTSP != StateOn || off.Vendor != "Reolink" || len(off.Ports) != 2 {
		t.Errorf("ONVIF-off camera = %+v", off)
	}
	if rtsp.Onvif != StateUnknown || rtsp.RTSP != StateOn || rtsp.RTSPPort != portOf(t, l.rtspOnly.RTSPURL(onviftest.MainProfile)) ||
		rtsp.OUI != "EC:71:DB" || rtsp.Vendor != "Reolink" || len(rtsp.Ports) != 1 {
		t.Errorf("RTSP-only camera = %+v", rtsp)
	}
	for h := range got {
		if !slices.Contains([]string{"127.0.0.2", "127.0.0.3", "127.0.0.4"}, h) {
			t.Errorf("found %s, which has no camera", h)
		}
	}
}

// TestScan_NoLoginAttempts (D1): the scan sends no request with
// credentials, ONVIF, web or RTSP.
func TestScan_NoLoginAttempts(t *testing.T) {
	l := newLab(t)
	_ = scanLab(t, l)
	for _, s := range []*onviftest.Sim{l.onvifOn, l.onvifOff, l.rtspOnly} {
		for _, r := range s.Requests() {
			if r.Credentialed() {
				t.Errorf("%s: %s carried a login (%s)", s.XAddr(), r.Op, r.Auth)
			}
		}
		reqs := s.RTSPRequests()
		if len(reqs) == 0 {
			t.Errorf("%s: no RTSP request", s.RTSPURL(onviftest.MainProfile))
		}
		for _, r := range reqs {
			if r != "OPTIONS" {
				t.Errorf("RTSP %q; want OPTIONS without credentials only", r)
			}
		}
	}
	if ops := opsOf(l.onvifOn); !slices.Contains(ops, "GetSystemDateAndTime") || !slices.Contains(ops, "GET /") {
		t.Errorf("the ONVIF camera saw %v; want GET / and GetSystemDateAndTime", ops)
	}
}

// opsOf are the operations a camera received.
func opsOf(s *onviftest.Sim) []string {
	var ops []string
	for _, r := range s.Requests() {
		ops = append(ops, strings.TrimSpace(r.Op))
	}
	return ops
}
