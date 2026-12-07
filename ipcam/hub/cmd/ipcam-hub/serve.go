package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/discovery"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/datadir"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/lanapi"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/logging"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rpc"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

// exitUsage is serve's exit code for bad flags.
const exitUsage = 2

const serveUsage = "ipcam-hub serve --data <dir> [--debug-listen 127.0.0.1:<port>] [--lan-port 7443] [--ice-port 7445] [--no-mdns] [--mediamtx <path>] [--no-record]"

// backupHour is the local hour of the daily catalog backup (§4.6).
const backupHour = 3

// serveCommand runs the hub daemon (F1-01) until SIGINT, SIGTERM or, on
// Windows, the console's close, which Go delivers as SIGTERM.
func serveCommand(args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, args, stderr, nil)
}

// servePorts are where a started serve listens.
type servePorts struct {
	// Debug is the debug listener's address, empty without one.
	Debug    string
	LAN, ICE int
}

// startFailed writes serve's one startup error line to stderr.
func startFailed(stderr io.Writer, step string, err error) {
	log := slog.New(logging.NewJSONHandler(stderr, slog.LevelInfo))
	log.Error("start failed", slog.String("step", step), slog.Any("error", err))
}

// serve is serveCommand on ctx: it stops when ctx ends. ready, when set, gets
// the ports once the hub serves.
func serve(ctx context.Context, args []string, stderr io.Writer, ready func(servePorts)) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dataDir := flags.String("data", "", "the hub's data folder")
	debugListen := flags.String("debug-listen", "", "serve the Connect services on this loopback address")
	var o startOptions
	flags.IntVar(&o.lanPort, "lan-port", lanapi.DefaultPort, "the LAN API's TCP port; 0 picks one")
	flags.IntVar(&o.icePort, "ice-port", session.DefaultICEPort, "the live sessions' ICE UDP port; 0 picks one")
	noMDNS := flags.Bool("no-mdns", false, "neither announce the hub nor resolve .local candidates")
	flags.StringVar(&o.record.mediamtx, "mediamtx", "", "the MediaMTX fork's binary; next to ipcam-hub by default")
	flags.BoolVar(&o.record.off, "no-record", false, "record nothing: no restream, no MediaMTX")
	flags.IntVar(&o.record.segmentSecs, "test-segment-secs", 0, "the segments' length in seconds, for tests; 0 is 300")
	flags.BoolVar(&o.record.sdCard, "test-sd-card", false, "take rec/ for an SD card, for tests")
	if err := flags.Parse(args); err != nil || *dataDir == "" || flags.NArg() != 0 ||
		o.lanPort < 0 || o.lanPort > 65535 || o.icePort < 0 || o.icePort > 65535 {
		_, _ = fmt.Fprintln(stderr, "usage: "+serveUsage)
		return exitUsage
	}
	if *debugListen != "" {
		if err := checkLoopback(*debugListen); err != nil {
			startFailed(stderr, "flags", err)
			return exitUsage
		}
	}

	// The lock comes first: Ensure empties tmp/, which a running hub uses.
	stateDir := filepath.Join(*dataDir, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		startFailed(stderr, "datadir", err)
		return exitFatal
	}
	release, err := lockHub(stateDir)
	if err != nil {
		startFailed(stderr, "lock", err)
		return exitFatal
	}
	defer release()
	layout, err := datadir.Ensure(*dataDir)
	if err != nil {
		startFailed(stderr, "datadir", err)
		return exitFatal
	}
	log, logCloser, err := logging.New(layout.Logs, time.Now)
	if err != nil {
		startFailed(stderr, "logs", err)
		return exitFatal
	}
	defer func() { _ = logCloser.Close() }()
	o.debugListen, o.mdns, o.stderr = *debugListen, !*noMDNS, stderr
	h := &hubd{layout: layout, log: log, started: time.Now()}
	if step, err := h.start(ctx, o); err != nil {
		h.stop()
		log.Error("start failed", slog.String("step", step), slog.Any("error", err))
		startFailed(stderr, step, err)
		return exitFatal
	}
	log.Info("started", slog.String("hub_id", h.hubID), slog.String("debug_listen", h.addr()),
		slog.Int("lan_port", h.lan.Port()), slog.Int("ice_port", h.sess.ICEPort()))
	if ready != nil {
		ready(servePorts{Debug: h.addr(), LAN: h.lan.Port(), ICE: h.sess.ICEPort()})
	}
	<-ctx.Done()
	h.stop()
	log.Info("stopped")
	return exitOK
}

// checkLoopback refuses an address that is not a loopback IP and port: in
// F1-01 the services have no authentication, so they must not reach the LAN.
func checkLoopback(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--debug-listen %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("--debug-listen %q: only a loopback IP such as 127.0.0.1 is allowed", addr)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("--debug-listen %q: bad port", addr)
	}
	return nil
}

// hubd is the running daemon's parts; stop closes them in reverse order.
type hubd struct {
	layout  datadir.Layout
	log     *slog.Logger
	started time.Time

	hubID string
	cat   *catalog.DB
	comps *health.Components
	cfg   *config.Store
	cams  *cameras.Service
	id    *crypto.Identity
	pair  *pairing.Pairing
	live  live.Gateway
	sess  *session.Manager
	lan   *lanapi.Server
	// lanCancel stops the LAN API and the streams loop; lanDone closes
	// when both returned.
	lanCancel context.CancelFunc
	lanDone   *sync.WaitGroup
	streams   chan struct{} // a change of the cameras' streams
	recording *recordingParts
	playback  *playbackParts
	ln        net.Listener
	srv       *http.Server
	cancel    context.CancelFunc // the backup loop's
	done      chan struct{}      // closed when the backup loop returns
}

func (h *hubd) addr() string {
	if h.ln == nil {
		return ""
	}
	return h.ln.Addr().String()
}

// startOptions are serve's flags that start uses.
type startOptions struct {
	debugListen      string
	lanPort, icePort int
	mdns             bool
	stderr           io.Writer
	record           recordOptions
}

// start opens the hub's parts and returns the step that failed.
func (h *hubd) start(ctx context.Context, o startOptions) (step string, err error) {
	debugListen := o.debugListen
	if h.hubID, err = readOrCreateHubID(h.layout.State); err != nil {
		return "hub_id", err
	}
	if h.cat, err = catalog.Open(ctx, filepath.Join(h.layout.State, "catalog.db")); err != nil {
		return "catalog", err
	}
	h.comps = health.NewComponents(time.Now)
	h.comps.Set("catalog", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	if err := h.checkAudit(ctx); err != nil {
		return "audit", err
	}
	if h.cfg, err = config.Open(ctx, h.cat, audit.Writer{}); err != nil {
		return "config", err
	}
	h.comps.Set("config", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	// The cameras' passwords are sealed: DPAPI on Windows, the software
	// key under state/keys elsewhere (as c2's OAuth secrets).
	sealer, err := crypto.NewSealer(h.layout.Root)
	if err != nil {
		return "sealer", err
	}
	camHealth := newCameraHealth(h.comps)
	h.streams = make(chan struct{}, 1)
	h.cams = cameras.New(cameras.Deps{Catalog: h.cat, Config: h.cfg, Sealer: sealer, Log: h.log, OnHealth: camHealth.set,
		OnStreamsChanged: h.streamsChanged})
	protocol := &commonv1.ProtocolInfo{Component: "hub", BuildVersion: buildVersion(), ApiLevel: 1, MinPeerApiLevel: 1}
	deps := rpc.Deps{
		HubID:     h.hubID,
		Protocol:  protocol,
		StartedAt: h.started,
		Config:    h.cfg,
		Catalog:   h.cat,
		Health:    h.comps,
		Cameras:   h.cams,
		Scan: func(ctx context.Context, found func(discovery.Found)) {
			discovery.Scan(ctx, discovery.Options{}, found)
		},
		Log: h.log,
	}
	h.startPlayback(&deps)
	if step, err := h.startLive(ctx, o, sealer, &deps); err != nil {
		return step, err
	}

	loopCtx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan struct{})
	go h.backups(loopCtx)

	if debugListen != "" {
		if h.ln, err = net.Listen("tcp", debugListen); err != nil {
			return "listen", err
		}
		h.srv = &http.Server{
			Handler:           rpc.New(deps),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			if err := h.srv.Serve(h.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				h.log.Error("debug listener stopped", slog.Any("error", err))
			}
		}()
	}
	return "", nil
}

// checkAudit verifies the audit chain. A broken one does not stop the hub:
// the audit component turns DEGRADED with the first bad sequence, and an
// audit_broken alert is raised once until it is cleared.
func (h *hubd) checkAudit(ctx context.Context) error {
	firstBad, err := audit.Verify(ctx, h.cat)
	if err != nil {
		return err
	}
	if firstBad == 0 {
		h.comps.Set("audit", hubv1.ComponentState_COMPONENT_STATE_OK, "")
		return nil
	}
	detail := "first_bad_seq=" + strconv.FormatInt(firstBad, 10)
	h.comps.Set("audit", hubv1.ComponentState_COMPONENT_STATE_DEGRADED, detail)
	h.log.Warn("audit chain broken", slog.Int64("first_bad_seq", firstBad))
	return h.cat.WithTx(ctx, func(tx *sql.Tx) error {
		var open int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM alerts WHERE kind = 'audit_broken' AND cleared_ms IS NULL").Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return nil
		}
		id, err := uuid.NewV7()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO alerts (id, kind, raised_ms) VALUES (?, 'audit_broken', ?)", id.String(), time.Now().UnixMilli())
		return err
	})
}

// backupCatchUp is how soon after the start a hub whose newest backup is
// older than a day backs up: a PC that is off at backupHour still gets its
// daily copy (§4.6).
const backupCatchUp = 2 * time.Minute

// backups runs the catalog's Backup every day at backupHour, local time,
// and once soon after the start when the newest copy is older than a day,
// until ctx ends.
func (h *hubd) backups(ctx context.Context) {
	defer close(h.done)
	now := time.Now()
	next := nextBackup(now)
	if at, ok := catalog.NewestBackup(h.layout.Backup); !ok || now.Sub(at) > 24*time.Hour {
		next = now.Add(backupCatchUp)
	}
	for {
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		path, err := h.cat.Backup(ctx, h.layout.Backup, time.Now())
		if path != "" {
			h.log.Info("backup written", slog.String("file", filepath.Base(path)))
		}
		if err != nil {
			h.log.Error("backup failed", slog.Any("error", err))
		}
		// After a suspend the timer fires late; the next run is still the
		// next backupHour.
		next = nextBackup(time.Now())
	}
}

// nextBackup is the first backupHour:00 in now's location after now.
func nextBackup(now time.Time) time.Time {
	next := time.Date(now.Year(), now.Month(), now.Day(), backupHour, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// stop closes what start opened, in reverse order. It is safe after a
// failed start.
func (h *hubd) stop() {
	if h.lanCancel != nil {
		h.lanCancel()
		h.lanDone.Wait()
	}
	if h.sess != nil {
		h.sess.Shutdown()
	}
	h.recording.stop()
	h.playback.stop()
	if h.live != nil {
		h.live.Close()
	}
	if h.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = h.srv.Shutdown(ctx)
		cancel()
	} else if h.ln != nil {
		_ = h.ln.Close()
	}
	if h.cancel != nil {
		h.cancel()
		<-h.done
	}
	if h.cat != nil {
		_ = h.cat.Close()
	}
}

// cameraHealth is the "cameras" component: OK while every probed camera
// is OK, DEGRADED with the count of the others.
type cameraHealth struct {
	comps *health.Components

	mu    sync.Mutex
	state map[string]hubv1.CameraHealthState
}

func newCameraHealth(comps *health.Components) *cameraHealth {
	comps.Set("cameras", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	return &cameraHealth{comps: comps, state: map[string]hubv1.CameraHealthState{}}
}

// set records a camera's health (nil for a removed camera) and sets the
// component.
func (c *cameraHealth) set(id string, h *hubv1.CameraHealth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h == nil {
		delete(c.state, id) // the camera was removed
	} else {
		c.state[id] = h.GetState()
	}
	bad := 0
	for _, st := range c.state {
		if st != hubv1.CameraHealthState_CAMERA_HEALTH_STATE_OK {
			bad++
		}
	}
	if bad == 0 {
		c.comps.Set("cameras", hubv1.ComponentState_COMPONENT_STATE_OK, "")
		return
	}
	c.comps.Set("cameras", hubv1.ComponentState_COMPONENT_STATE_DEGRADED, "not_ok="+strconv.Itoa(bad))
}

// buildVersion is the binary's module version, "(devel)" for a local build.
func buildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}
