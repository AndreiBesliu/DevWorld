package main

import (
	"bufio"
	"encoding/hex"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// ownSockets are the inodes of this process's sockets.
func ownSockets(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, pid := range append([]string{"self"}, childPIDs("self")...) {
		dir := filepath.Join("/proc", pid, "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			if pid == "self" {
				t.Fatal(err)
			}
			continue // the child ended
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err != nil {
				continue
			}
			if inode, ok := strings.CutPrefix(link, "socket:["); ok {
				out[strings.TrimSuffix(inode, "]")] = true
			}
		}
	}
	return out
}

// childPIDs lists pid's descendants, MediaMTX among them, from each of its
// threads' children files.
func childPIDs(pid string) []string {
	tasks, err := os.ReadDir(filepath.Join("/proc", pid, "task"))
	if err != nil {
		return nil
	}
	var out []string
	for _, task := range tasks {
		b, err := os.ReadFile(filepath.Join("/proc", pid, "task", task.Name(), "children")) //nolint:gosec // G304: procfs
		if err != nil {
			continue
		}
		for _, c := range strings.Fields(string(b)) {
			out = append(append(out, c), childPIDs(c)...)
		}
	}
	return out
}

// procAddr parses /proc/net's "0100007F:1F90" (or its 32-digit IPv6 form).
func procAddr(s string) (netip.Addr, int, bool) {
	hexIP, hexPort, ok := strings.Cut(s, ":")
	if !ok {
		return netip.Addr{}, 0, false
	}
	b, err := hex.DecodeString(hexIP)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return netip.Addr{}, 0, false
	}
	// The kernel prints each 32-bit word in host (little-endian) order.
	for i := 0; i < len(b); i += 4 {
		slices.Reverse(b[i : i+4])
	}
	port, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil {
		return netip.Addr{}, 0, false
	}
	a, _ := netip.AddrFromSlice(b)
	return a.Unmap(), int(port), true
}

// lanPorts are this process's listening TCP and bound UDP ports that are
// reachable from the LAN (not loopback), as "7443/tcp".
func lanPorts(t *testing.T) []string {
	t.Helper()
	own := ownSockets(t)
	var out []string
	for _, f := range []struct{ file, proto string }{{"tcp", "tcp"}, {"tcp6", "tcp"}, {"udp", "udp"}, {"udp6", "udp"}} {
		fh, err := os.Open(filepath.Join("/proc/self/net", f.file))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(fh)
		sc.Scan() // the header
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) < 10 || !own[fs[9]] {
				continue
			}
			if f.proto == "tcp" && fs[3] != "0A" { // LISTEN
				continue
			}
			if _, rport, _ := procAddr(fs[2]); f.proto == "udp" && rport != 0 { // a connected UDP socket
				continue
			}
			a, port, ok := procAddr(fs[1])
			if !ok || a.IsLoopback() {
				continue
			}
			p := strconv.Itoa(port) + "/" + f.proto
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
		_ = fh.Close()
	}
	slices.Sort(out)
	return out
}

// TestPorts_OnlySpecPortsOnLAN (HUB-02): a hub with its default ports
// listens on the LAN on 7443/tcp, 7445/udp and 5353/udp only; the debug
// listener stays on loopback.
func TestPorts_OnlySpecPortsOnLAN(t *testing.T) {
	before := lanPorts(t)
	if len(before) != 0 {
		t.Skipf("the test process already holds LAN sockets %v", before)
	}
	data := t.TempDir()
	h := startServe(t, data, append([]string{"--lan-port", "7443", "--ice-port", "7445", "--no-mdns=false"}, recordArgs(t)...)...)
	got := lanPorts(t)
	want := []string{"5353/udp", "7443/tcp", "7445/udp"}
	if !slices.Equal(got, want) {
		t.Fatalf("LAN ports %v; want %v", got, want)
	}
	h.stop()
	if code := h.wait(t); code != exitOK {
		t.Fatalf("exit %d", code)
	}
}
