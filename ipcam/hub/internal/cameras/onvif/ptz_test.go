package onvif

import (
	"errors"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// TestPTZ_MoveStopStatus (FLW-09): the nodes say which axes the head has,
// a ContinuousMove moves it, Stop stops it, and the presets round-trip.
func TestPTZ_MoveStopStatus(t *testing.T) {
	sim, cam := newSim(t, onviftest.Config{PTZ: &onviftest.PTZ{Pan: true, Tilt: true, Zoom: true}})
	c := NewClient(cam, fastOptions())
	nodes, err := c.PTZNodes(t.Context())
	if err != nil || len(nodes) != 1 || !nodes[0].PanTilt || !nodes[0].Zoom || nodes[0].MaxPresets != onviftest.MaxPresets {
		t.Fatalf("PTZNodes = %+v, %v; want one node with pan-tilt, zoom and 8 presets", nodes, err)
	}
	before, err := c.PTZStatus(t.Context(), onviftest.MainProfile)
	if err != nil || !before.HasPanTilt || !before.HasZoom || before.Moving {
		t.Fatalf("PTZStatus = %+v, %v; want an idle head with positions", before, err)
	}
	if err := c.ContinuousMove(t.Context(), onviftest.MainProfile, Velocity{Pan: 1, Zoom: 1}, time.Second); err != nil {
		t.Fatalf("ContinuousMove: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	moving, err := c.PTZStatus(t.Context(), onviftest.MainProfile)
	if err != nil || !moving.Moving || moving.Pan <= before.Pan || moving.Zoom <= before.Zoom {
		t.Fatalf("PTZStatus while moving = %+v, %v; want pan and zoom up from %+v", moving, err, before)
	}
	if err := c.Stop(t.Context(), onviftest.MainProfile); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped, err := c.PTZStatus(t.Context(), onviftest.MainProfile)
	if err != nil || stopped.Moving {
		t.Fatalf("PTZStatus after Stop = %+v, %v; want idle", stopped, err)
	}
	calls := sim.PTZCalls()
	if len(calls) != 2 || calls[0].Op != "ContinuousMove" || calls[0].Pan != 1 || calls[0].Zoom != 1 || calls[1].Op != "Stop" {
		t.Errorf("the camera saw %+v; want ContinuousMove(1, 0, 1) then Stop", calls)
	}

	token, err := c.SetPreset(t.Context(), onviftest.MainProfile, "Poartă")
	if err != nil || token == "" {
		t.Fatalf("SetPreset = %q, %v", token, err)
	}
	presets, err := c.Presets(t.Context(), onviftest.MainProfile)
	if err != nil || len(presets) != 1 || presets[0].Token != token || presets[0].Name != "Poartă" {
		t.Fatalf("Presets = %+v, %v; want the one saved", presets, err)
	}
	if err := c.GotoPreset(t.Context(), onviftest.MainProfile, token); err != nil {
		t.Errorf("GotoPreset: %v", err)
	}
	if err := c.RemovePreset(t.Context(), onviftest.MainProfile, token); err != nil {
		t.Errorf("RemovePreset: %v", err)
	}
	if presets, err := c.Presets(t.Context(), onviftest.MainProfile); err != nil || len(presets) != 0 {
		t.Errorf("Presets after RemovePreset = %+v, %v; want none", presets, err)
	}
}

// TestPTZ_FixedCameraNotSupported: a camera without a PTZ service gives
// ErrNotSupported, and a bad velocity is refused before it is sent.
func TestPTZ_FixedCameraNotSupported(t *testing.T) {
	sim, cam := newSim(t, onviftest.Config{})
	c := NewClient(cam, fastOptions())
	if _, err := c.PTZNodes(t.Context()); !errors.Is(err, ErrNotSupported) {
		t.Errorf("PTZNodes on a fixed camera: %v; want ErrNotSupported", err)
	}
	if err := c.ContinuousMove(t.Context(), onviftest.MainProfile, Velocity{Pan: 2}, time.Second); !errors.Is(err, ErrBadVelocity) {
		t.Errorf("ContinuousMove(pan 2): %v; want ErrBadVelocity", err)
	}
	if calls := sim.PTZCalls(); len(calls) != 0 {
		t.Errorf("the camera saw %+v", calls)
	}
}
