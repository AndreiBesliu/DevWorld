package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// runningHub is a serve running in the test's process.
type runningHub struct {
	addr   string
	ports  servePorts
	stop   context.CancelFunc
	code   chan int
	stderr *syncBuffer
}

// startServe runs serve on data with a loopback debug listener, free LAN
// and ICE ports and no mDNS, and waits until it serves; it fails the test
// if serve exits first. extra are more flags.
func startServe(t *testing.T, data string, extra ...string) *runningHub {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	h := &runningHub{stop: cancel, code: make(chan int, 1), stderr: &syncBuffer{}}
	ready := make(chan servePorts, 1)
	args := append([]string{"--data", data, "--debug-listen", "127.0.0.1:0", "--lan-port", "0", "--ice-port", "0", "--no-mdns"}, extra...)
	if !slices.Contains(extra, "--mediamtx") {
		// Recording needs the MediaMTX fork: only the recording tests run it.
		args = append(args, "--no-record")
	}
	go func() {
		h.code <- serve(ctx, args, h.stderr, func(p servePorts) { ready <- p })
	}()
	select {
	case h.ports = <-ready:
		h.addr = h.ports.Debug
	case code := <-h.code:
		cancel()
		t.Fatalf("serve exited with %d before it served: %s", code, h.stderr)
	case <-time.After(30 * time.Second):
		cancel()
		t.Fatal("serve did not start in 30 s")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.code:
		case <-time.After(30 * time.Second):
		}
	})
	return h
}

func (h *runningHub) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-h.code:
		h.code <- code // for Cleanup
		return code
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not stop in 30 s")
		return -1
	}
}

func (h *runningHub) client() hubv1connect.HubServiceClient {
	return hubv1connect.NewHubServiceClient(http.DefaultClient, "http://"+h.addr)
}

// logText is every log file of data, joined.
func logText(t *testing.T, data string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(data, "logs", "hub-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, f := range files {
		content, err := os.ReadFile(f) //nolint:gosec // G304: the test's own files
		if err != nil {
			t.Fatal(err)
		}
		b.Write(content)
	}
	return b.String()
}

// stderrLine checks that out is one JSON line of a failed start at step.
func stderrLine(t *testing.T, out, step string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 {
		t.Fatalf("stderr has %d lines; want 1: %q", len(lines), out)
	}
	var line struct{ Level, Msg, Step, Error string }
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("stderr %q is not JSON: %v", out, err)
	}
	if line.Level != "ERROR" || line.Msg != "start failed" || line.Step != step || line.Error == "" {
		t.Fatalf("stderr line = %+v; want ERROR, start failed, step %s", line, step)
	}
}

func TestServe_StartsAndStops(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	h := startServe(t, data)
	info, err := h.client().GetHubInfo(t.Context(), connect.NewRequest(&hubv1.GetHubInfoRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if info.Msg.GetHubId() == "" || info.Msg.GetProtocol().GetApiLevel() != 1 || len(info.Msg.GetComponents()) != 8 { // catalog, audit, config, cameras, playback, live, session, lanapi
		t.Fatalf("GetHubInfo = %v", info.Msg)
	}
	for _, c := range info.Msg.GetComponents() {
		if c.GetState() != hubv1.ComponentState_COMPONENT_STATE_OK {
			t.Errorf("component %v; want OK", c)
		}
	}
	h.stop()
	if code := h.wait(t); code != exitOK {
		t.Fatalf("exit %d; want 0: %s", code, h.stderr)
	}
	logs := logText(t, data)
	if !strings.Contains(logs, `"msg":"started"`) || !strings.Contains(logs, `"msg":"stopped"`) {
		t.Fatalf("the log lacks started or stopped: %s", logs)
	}
	if _, err := os.Stat(filepath.Join(data, "state", "catalog.db")); err != nil {
		t.Fatalf("no catalog: %v", err)
	}
}

// TestServe_UnwritableDataDir: a data folder that cannot be created ends the
// start with one JSON line and no catalog. A path under a regular file fails
// on every system, as root too.
func TestServe_UnwritableDataDir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(file, "data")
	var stderr syncBuffer
	if code := serve(t.Context(), []string{"--data", data}, &stderr, nil); code != exitFatal {
		t.Fatalf("exit %d; want 1", code)
	}
	stderrLine(t, stderr.String(), "datadir")
	if _, err := os.Stat(filepath.Join(data, "state", "catalog.db")); err == nil {
		t.Fatal("a catalog was created")
	}
}

func TestServe_SecondInstanceRefused(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	first := startServe(t, data)
	var stderr syncBuffer
	if code := serve(t.Context(), []string{"--data", data}, &stderr, nil); code != exitFatal {
		t.Fatalf("the second serve: exit %d; want 1", code)
	}
	stderrLine(t, stderr.String(), "lock")
	// The first keeps serving.
	if _, err := first.client().GetHubInfo(t.Context(), connect.NewRequest(&hubv1.GetHubInfoRequest{})); err != nil {
		t.Fatalf("the first hub after the refusal: %v", err)
	}
}

func TestServe_RefusesNonLoopback(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:7444", "192.168.1.10:7444", "localhost:7444", "127.0.0.1"} {
		var stderr syncBuffer
		data := filepath.Join(t.TempDir(), "data")
		if code := serve(t.Context(), []string{"--data", data, "--debug-listen", addr}, &stderr, nil); code != exitUsage {
			t.Fatalf("--debug-listen %s: exit %d; want 2", addr, code)
		}
		if _, err := os.Stat(data); err == nil {
			t.Fatalf("--debug-listen %s created the data folder", addr)
		}
	}
	var stderr syncBuffer
	if code := serve(t.Context(), nil, &stderr, nil); code != exitUsage || !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("no --data: exit %d, %q; want 2 and the usage", code, stderr.String())
	}
}

// TestServe_BrokenAuditChainDegrades: an edited audit row does not stop the
// hub; GetHubInfo shows audit DEGRADED and an alert is raised once.
func TestServe_BrokenAuditChainDegrades(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	h := startServe(t, data)
	settings := &hubv1.HubSettings{DisplayName: "Acasă", Language: "ro"}
	for rev := range uint64(3) {
		if _, err := h.client().UpdateSettings(t.Context(), connect.NewRequest(&hubv1.UpdateSettingsRequest{Settings: settings, ExpectedConfigRevision: rev})); err != nil {
			t.Fatal(err)
		}
	}
	h.stop()
	h.wait(t)

	db, err := catalog.Open(t.Context(), filepath.Join(data, "state", "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WithTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE audit_log SET device_id = 'someone-else' WHERE seq = 2")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	for range 2 { // two starts raise one alert
		h = startServe(t, data)
		info, err := h.client().GetHubInfo(t.Context(), connect.NewRequest(&hubv1.GetHubInfoRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		var auditState *hubv1.ComponentHealth
		for _, c := range info.Msg.GetComponents() {
			if c.GetComponent() == "audit" {
				auditState = c
			}
		}
		if auditState.GetState() != hubv1.ComponentState_COMPONENT_STATE_DEGRADED || auditState.GetDetail() != "first_bad_seq=2" {
			t.Fatalf("audit = %v; want DEGRADED, first_bad_seq=2", auditState)
		}
		h.stop()
		h.wait(t)
	}
	db, err = catalog.Open(t.Context(), filepath.Join(data, "state", "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var alerts int
	if err := db.WithTx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), "SELECT count(*) FROM alerts WHERE kind = 'audit_broken'").Scan(&alerts)
	}); err != nil || alerts != 1 {
		t.Fatalf("%d audit_broken alerts, %v; want 1", alerts, err)
	}
	if bad, _ := audit.Verify(t.Context(), db); bad != 2 {
		t.Fatalf("Verify = %d; want 2", bad)
	}
}

func TestNextBackup(t *testing.T) {
	loc := time.FixedZone("EET", 2*3600)
	for _, c := range []struct{ now, want time.Time }{
		{time.Date(2026, 11, 29, 2, 59, 0, 0, loc), time.Date(2026, 11, 29, 3, 0, 0, 0, loc)},
		{time.Date(2026, 11, 29, 3, 0, 0, 0, loc), time.Date(2026, 11, 30, 3, 0, 0, 0, loc)},
		{time.Date(2026, 12, 31, 23, 0, 0, 0, loc), time.Date(2027, 1, 1, 3, 0, 0, 0, loc)},
	} {
		if got := nextBackup(c.now); !got.Equal(c.want) {
			t.Errorf("nextBackup(%v) = %v; want %v", c.now, got, c.want)
		}
	}
}
