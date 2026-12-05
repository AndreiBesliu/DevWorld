// Package discovery finds the cameras on the hub's LAN (F2 step 1, D1):
// a WS-Discovery probe, a TCP connect scan of the D1 ports on the hub's
// own private subnets (each at most a /24, ARH-02), and fingerprints
// without credentials: the Server header of RTSP OPTIONS and HTTP GET /,
// ONVIF GetSystemDateAndTime, and the OUI of the MAC address. It never
// tries a login.
package discovery

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"
)

// D1Ports are the ports the scan connects to (spec §8.2, D1): web and
// ONVIF (80, 443, 8000, 8899, 2020), RTSP (554), and the vendors' own
// (37777 Dahua, 9000, 34567 XMeye).
var D1Ports = []int{80, 443, 554, 8000, 37777, 9000, 2020, 34567, 8899}

// The scan's limits.
const (
	// maxScan is the longest a scan runs.
	maxScan = 30 * time.Second
	// connectTimeout bounds each TCP connect.
	connectTimeout = 500 * time.Millisecond
	// maxConnects is how many connects and fingerprints run at once.
	maxConnects = 64
)

// State is what the scan learned of a camera's ONVIF or RTSP service.
type State int

// The states of a service.
const (
	StateUnknown State = iota
	StateOn
	StateOff
)

// Found is a host the scan found, as it knows it so far.
type Found struct {
	Host netip.Addr
	// Ports are its open D1 ports, sorted.
	Ports []int
	// Vendor, Model and Firmware are what the fingerprints say; "" when
	// unknown. Firmware needs a login and stays "" in a scan.
	Vendor, Model, Firmware string
	// Onvif is StateOn when its device service answered, StateOff when
	// its web server answered but not ONVIF; OnvifPort is the port.
	Onvif     State
	OnvifPort int
	// RTSP is StateOn when an RTSP server answered; RTSPPort is its port.
	RTSP     State
	RTSPPort int
	// OUI is its MAC address's first three bytes, "AA:BB:CC", from the
	// neighbour table; never the whole MAC.
	OUI string
}

// dialFunc dials a TCP address.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Options are a scan's seams. A zero field takes its default.
type Options struct {
	// Prefixes are the hub's interface addresses; by default its up,
	// non-loopback interfaces'. The scan keeps the private ones, each at
	// most a /24.
	Prefixes func() ([]netip.Prefix, error)
	// Targets, when set, are the subnets to scan as they are, without the
	// private-only and /24 rules: the tests' seam to scan loopback.
	Targets []netip.Prefix
	// Ports are the ports to scan; D1Ports by default.
	Ports []int
	// Dial dials a TCP address; a net.Dialer by default.
	Dial dialFunc
	// ListenUDP opens the WS-Discovery socket; an IPv4 one on any port by
	// default.
	ListenUDP func() (net.PacketConn, error)
	// WSDAddr is where the Probe goes; the WS-Discovery multicast group by
	// default.
	WSDAddr string
	// Neighbours reads the neighbour table (address to MAC); the OS's by
	// default.
	Neighbours func() (map[netip.Addr]string, error)
	// MaxDuration bounds the scan; 30 s by default.
	MaxDuration time.Duration
}

// withDefaults is o with its zero fields set.
func (o Options) withDefaults() Options {
	if o.Prefixes == nil {
		o.Prefixes = interfacePrefixes
	}
	if o.Ports == nil {
		o.Ports = D1Ports
	}
	if o.Dial == nil {
		o.Dial = (&net.Dialer{}).DialContext
	}
	if o.ListenUDP == nil {
		o.ListenUDP = func() (net.PacketConn, error) { return net.ListenPacket("udp4", ":0") }
	}
	if o.WSDAddr == "" {
		o.WSDAddr = wsdMulticast
	}
	if o.Neighbours == nil {
		o.Neighbours = readNeighbours
	}
	if o.MaxDuration <= 0 || o.MaxDuration > maxScan {
		o.MaxDuration = maxScan
	}
	return o
}

// Scan finds the cameras of the hub's LAN, and calls found with a host's
// state each time it changes, from one goroutine at a time. It returns
// when the scan ends: after at most 30 s, or when ctx is done.
func Scan(ctx context.Context, opts Options, found func(Found)) {
	opts = opts.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, opts.MaxDuration)
	defer cancel()
	s := &scan{opts: opts, found: found, hosts: map[netip.Addr]*Found{}, seen: map[netip.Addr]Found{},
		neigh: &neighbourCache{read: opts.Neighbours}, sem: make(chan struct{}, maxConnects)}

	targets, own := opts.Targets, map[netip.Addr]bool{}
	if targets == nil {
		addrs, _ := opts.Prefixes()
		for _, p := range addrs {
			own[p.Addr().Unmap()] = true
		}
		targets = scanPrefixes(addrs)
	}
	s.allowed = targets

	var wsdDone sync.WaitGroup
	wsdDone.Add(1)
	wsdCtx, stopWSD := context.WithCancel(ctx)
	go func() {
		defer wsdDone.Done()
		probeWSD(wsdCtx, opts.ListenUDP, opts.WSDAddr, s.onWSD)
	}()

	var hostsDone sync.WaitGroup
	for _, h := range hosts(targets, own) {
		hostsDone.Add(1)
		go func() {
			defer hostsDone.Done()
			s.scanHost(ctx, h)
		}()
	}
	hostsDone.Wait()
	// The port scan is done: WS-Discovery answers that come late are
	// waited for a moment, as cameras answer within a second or two.
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
	stopWSD()
	wsdDone.Wait()
}

// scan is one Scan's state.
type scan struct {
	opts    Options
	found   func(Found)
	allowed []netip.Prefix
	neigh   *neighbourCache
	sem     chan struct{}

	mu    sync.Mutex
	hosts map[netip.Addr]*Found
	seen  map[netip.Addr]Found // what found was last given, by host
	emit  sync.Mutex           // serialises found
}

// acquire takes a connect slot, false when ctx ended first.
func (s *scan) acquire(ctx context.Context) bool {
	select {
	case s.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// release gives a slot back.
func (s *scan) release() { <-s.sem }

// scanHost connects to each port of h, then fingerprints the open ones.
func (s *scan) scanHost(ctx context.Context, h netip.Addr) {
	var open []int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, port := range s.opts.Ports {
		if !s.acquire(ctx) {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer s.release()
			cctx, cancel := context.WithTimeout(ctx, connectTimeout)
			defer cancel()
			conn, err := s.opts.Dial(cctx, "tcp", addrOf(h, port))
			if err != nil {
				return
			}
			_ = conn.Close()
			mu.Lock()
			open = append(open, port)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(open) == 0 || ctx.Err() != nil {
		return
	}
	slices.Sort(open)
	s.update(h, func(f *Found) {
		f.Ports = mergePorts(f.Ports, open)
		if f.Vendor == "" {
			for _, p := range open {
				if v := vendorFromPort(p); v != "" {
					f.Vendor = v
				}
			}
		}
	})
	s.fingerprint(ctx, h, open)
}

// fingerprint asks each open port of h what it is, without credentials:
// RTSP OPTIONS, and on a web server GET / and ONVIF GetSystemDateAndTime.
func (s *scan) fingerprint(ctx context.Context, h netip.Addr, open []int) {
	sawWeb, sawOnvif, sawRTSP := false, false, false
	for _, port := range open {
		if vendorFromPort(port) != "" {
			continue // a vendor's binary protocol: the open port says enough
		}
		if !s.acquire(ctx) {
			return
		}
		addr := addrOf(h, port)
		kind, server := rtspOptions(ctx, s.opts.Dial, addr)
		var onvif bool
		if kind == portHTTP {
			sawWeb = true
			if banner, ok := httpBanner(ctx, s.opts.Dial, addr); ok && banner != "" {
				server = banner
			}
			onvif = onvifAnswers(ctx, s.opts.Dial, addr)
		}
		s.release()
		sawOnvif = sawOnvif || onvif
		sawRTSP = sawRTSP || kind == portRTSP
		s.update(h, func(f *Found) {
			if v := vendorFromBanner(server); v != "" && f.Vendor == "" {
				f.Vendor = v
			}
			if kind == portRTSP && f.RTSP != StateOn {
				f.RTSP, f.RTSPPort = StateOn, port
			}
			if onvif && f.Onvif != StateOn {
				f.Onvif, f.OnvifPort = StateOn, port
			}
		})
	}
	s.update(h, func(f *Found) {
		if !sawOnvif && sawWeb && f.Onvif == StateUnknown {
			f.Onvif = StateOff
		}
		if !sawRTSP && f.RTSP == StateUnknown && slices.Contains(s.opts.Ports, 554) && !slices.Contains(open, 554) {
			f.RTSP = StateOff
		}
		if mac := s.neigh.mac(h); mac != "" {
			f.OUI = ouiOf(mac)
			if f.Vendor == "" {
				f.Vendor = vendorFromOUI(mac)
			}
		}
	})
}

// onWSD records a device that answered the WS-Discovery Probe, when its
// address is in a scanned subnet.
func (s *scan) onWSD(hit wsdHit) {
	if !slices.ContainsFunc(s.allowed, func(p netip.Prefix) bool { return p.Contains(hit.host) }) {
		return
	}
	s.update(hit.host, func(f *Found) {
		f.Onvif, f.OnvifPort = StateOn, hit.port
		if hit.vendor != "" && f.Vendor == "" {
			f.Vendor = hit.vendor
		}
		if hit.model != "" && f.Model == "" {
			f.Model = hit.model
		}
	})
}

// update changes h's state with change, and gives found the new state when
// it differs from the last one given.
func (s *scan) update(h netip.Addr, change func(*Found)) {
	s.emit.Lock()
	defer s.emit.Unlock()
	s.mu.Lock()
	f := s.hosts[h]
	if f == nil {
		f = &Found{Host: h}
		s.hosts[h] = f
	}
	change(f)
	cur := *f
	cur.Ports = slices.Clone(f.Ports)
	last, ok := s.seen[h]
	changed := !ok || !equalFound(last, cur)
	if changed {
		s.seen[h] = cur
	}
	s.mu.Unlock()
	if changed {
		s.found(cur)
	}
}

// equalFound reports whether a and b say the same.
func equalFound(a, b Found) bool {
	return a.Host == b.Host && slices.Equal(a.Ports, b.Ports) && a.Vendor == b.Vendor && a.Model == b.Model &&
		a.Firmware == b.Firmware && a.Onvif == b.Onvif && a.OnvifPort == b.OnvifPort && a.RTSP == b.RTSP &&
		a.RTSPPort == b.RTSPPort && a.OUI == b.OUI
}

// mergePorts is the sorted union of a and b.
func mergePorts(a, b []int) []int {
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}

// addrOf is h:port.
func addrOf(h netip.Addr, port int) string { return net.JoinHostPort(h.String(), strconv.Itoa(port)) }
