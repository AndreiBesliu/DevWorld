package main

import (
	"context"
	"sync"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/playback"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rpc"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/storage/local"
)

// playbackParts are the player and the exporter (§8.5) and their loops.
type playbackParts struct {
	player *playback.Player
	export *playback.Exporter
	cancel context.CancelFunc
	done   sync.WaitGroup
}

// playbackHealthEvery is how often component playback is set.
const playbackHealthEvery = 30 * time.Second

// startPlayback builds the player and the exporter, starts their loops
// and gives them to deps: CatalogService, PlaybackService and
// ExportService are served on the sessions and the debug listener.
func (h *hubd) startPlayback(deps *rpc.Deps) {
	p := &playbackParts{}
	h.playback = p
	p.player = playback.NewPlayer(playback.Deps{Catalog: h.cat, RecDir: h.layout.Rec, Log: h.log})
	p.export = playback.NewExporter(playback.ExportDeps{Catalog: h.cat, RecDir: h.layout.Rec, Dir: h.layout.Exports, Log: h.log,
		DiskFree: func(dir string) (int64, error) {
			free, _, err := local.DiskSpace(dir)
			return free, err
		},
		Name: func(ctx context.Context, cam string) string {
			c, err := h.cams.Get(ctx, cam)
			if err != nil {
				return ""
			}
			return c.GetName()
		}})
	h.comps.Set("playback", hubv1.ComponentState_COMPONENT_STATE_OK, "")
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done.Go(func() { p.player.Run(ctx) })
	p.done.Go(func() { p.export.Run(ctx) })
	p.done.Go(func() { h.playbackHealth(ctx) })
	deps.Playback, deps.Export, deps.ThumbsDir = p.player, p.export, h.layout.Thumbs
}

// playbackHealth keeps component playback: DEGRADED for an hour after an
// export failed, OK otherwise.
func (h *hubd) playbackHealth(ctx context.Context) {
	t := time.NewTicker(playbackHealthEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if h.playback.export.FailedRecently() {
			h.comps.Set("playback", hubv1.ComponentState_COMPONENT_STATE_DEGRADED, "export_failed")
		} else {
			h.comps.Set("playback", hubv1.ComponentState_COMPONENT_STATE_OK, "")
		}
	}
}

// sessionClosed ends what a closed session held: its PTZ moves and its
// playbacks.
func (h *hubd) sessionClosed(id string) {
	h.cams.StopAll(id)
	if h.playback != nil {
		h.playback.player.CloseSession(id)
	}
}

// stop stops the loops; an export being written fails and its file goes.
func (p *playbackParts) stop() {
	if p == nil {
		return
	}
	p.cancel()
	p.done.Wait()
}
