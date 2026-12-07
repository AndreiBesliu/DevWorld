package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/lanapi"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rpc"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

// inDocker reports whether the hub runs in its Docker image.
func inDocker() bool { return os.Getenv("IPCAM_DOCKER") == "1" }

// startLive starts F1-03's parts (§4.4, §8.1, §8.3): the hub identity,
// pairing, the live gateway fed by the cameras' streams, the session
// manager and the LAN API.
func (h *hubd) startLive(ctx context.Context, o startOptions, sealer crypto.Sealer, deps *rpc.Deps) (step string, err error) {
	if h.id, err = crypto.LoadOrCreateIdentity(ctx, sealer, h.layout.Keys, rand.Reader); err != nil {
		return "identity", err
	}
	pd := pairing.Deps{Catalog: h.cat, Identity: h.id, HubID: h.hubID, TicketPath: filepath.Join(h.layout.Pairing, "ticket.txt"),
		LANIPs: lanapi.HostLANIPs, Now: time.Now, Rand: rand.Reader, Log: h.log}
	if inDocker() {
		// docker logs is the owner's only window into a headless
		// container: the ticket goes there, and to no log file (§8.1).
		pd.OnTicket = func(text string) { ownerNotice(o.stderr, text) }
	}
	h.pair = pairing.New(pd)
	owned, err := h.pair.Owned(ctx)
	if err != nil {
		return "pairing", err
	}
	if !owned {
		if _, err := h.pair.Current(ctx); err != nil {
			return "pairing", err
		}
		h.log.Info("hub has no owner; pairing ticket written", slog.String("file", "pairing/ticket.txt"))
	}

	lh := newLiveHealth(h.comps)
	h.live = live.New(live.Options{Log: h.log, Health: lh.set})
	if step, err := h.startRecording(ctx, o.record); err != nil {
		return step, err
	}
	if h.recording != nil && h.recording.mgr != nil {
		deps.Recording = h.recording.mgr
	}
	h.sess, err = session.New(session.Options{
		Live: h.live, Identity: h.id, HubID: h.hubID, Protocol: deps.Protocol, Trust: h.pair.Trusted,
		Handler: rpc.New(*deps), Authorize: rpc.Authorize, ICEPort: o.icePort, MDNS: o.mdns,
		Tier: health.DetectTier(health.SystemRoots, runtime.GOOS, inDocker()), OnClose: h.sessionClosed, Log: h.log,
		Audit: func(ctx context.Context, e audit.Event) error { return audit.Append(ctx, h.cat, e) },
	})
	if err != nil {
		return "session", err
	}
	h.comps.Set("session", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	h.lan, err = lanapi.New(ctx, lanapi.Options{
		Addr: ":" + strconv.Itoa(o.lanPort), HubID: h.hubID, Identity: h.id, Pairing: h.pair, Sessions: h.sess,
		CertDir: h.layout.Certs, Sealer: sealer, LANIPs: lanapi.HostLANIPs, StartedAt: h.started, MDNS: o.mdns, Log: h.log,
	})
	if err != nil {
		return "lanapi", err
	}
	h.comps.Set("lanapi", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	lanCtx, cancel := context.WithCancel(context.Background())
	h.lanCancel, h.lanDone = cancel, &sync.WaitGroup{}
	h.lanDone.Go(func() {
		if err := h.lan.Serve(lanCtx); err != nil {
			h.log.Error("lan api stopped", slog.Any("error", err))
			h.comps.Set("lanapi", hubv1.ComponentState_COMPONENT_STATE_DOWN, "stopped")
		}
	})
	h.streamsChanged()
	h.lanDone.Go(func() { h.applyStreams(lanCtx) })
	if !owned {
		h.lanDone.Go(func() { h.pair.Keep(lanCtx) })
	}
	return "", nil
}

// streamsChanged asks the streams loop to apply the cameras' streams.
func (h *hubd) streamsChanged() {
	select {
	case h.streams <- struct{}{}:
	default:
	}
}

// applyStreams keeps the live gateway's streams equal to the cameras'
// until ctx ends.
func (h *hubd) applyStreams(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.streams:
		}
		srcs, err := h.cams.StreamSources(ctx)
		if err != nil {
			h.log.Warn("camera streams not read", slog.Any("error", err))
			continue
		}
		specs := make([]live.StreamSpec, 0, len(srcs))
		for _, s := range srcs {
			specs = append(specs, live.StreamSpec{CameraID: s.CameraID, Profile: live.Profile(s.Profile), URL: s.URL, User: s.User, Pass: s.Pass})
		}
		if err := h.live.Apply(ctx, specs); err != nil {
			h.log.Warn("live streams not applied", slog.Any("error", err))
		}
		if h.recording != nil && h.recording.mgr != nil {
			h.recording.mgr.Changed()
		}
	}
}

// ownerNotice writes a new pairing ticket to stderr, the container's log,
// between two marker lines.
func ownerNotice(w io.Writer, text string) {
	_, _ = fmt.Fprintf(w, "==== ipcam hub pairing (scan in the app) ====\n%s==== end of pairing ====\n", text)
}

// liveHealth is the "live" component: OK while every stream is live or
// connecting, DEGRADED with the count of those down.
type liveHealth struct {
	comps *health.Components

	mu   sync.Mutex
	down map[string]bool
}

func newLiveHealth(comps *health.Components) *liveHealth {
	comps.Set("live", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	return &liveHealth{comps: comps, down: map[string]bool{}}
}

func (l *liveHealth) set(cam string, p live.Profile, st live.StreamStatus) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := cam + "/" + string(p)
	if st.State == live.StateDown {
		l.down[key] = true
	} else {
		delete(l.down, key)
	}
	if len(l.down) == 0 {
		l.comps.Set("live", hubv1.ComponentState_COMPONENT_STATE_OK, "")
		return
	}
	l.comps.Set("live", hubv1.ComponentState_COMPONENT_STATE_DEGRADED, "down="+strconv.Itoa(len(l.down)))
}
