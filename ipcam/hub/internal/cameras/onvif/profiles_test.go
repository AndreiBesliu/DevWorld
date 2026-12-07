package onvif

import (
	"errors"
	"testing"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// TestProfiles_EncoderSettings: Profiles gives each profile's encoder as the
// camera has it, and DeviceInfo gives no serial number.
func TestProfiles_EncoderSettings(t *testing.T) {
	_, cam := newSim(t, onviftest.Config{
		Brand: "Acme", Model: "PT-1", Serial: "SENT" + "INEL-serial", PTZ: &onviftest.PTZ{Pan: true},
		Encoders: map[string]onviftest.Encoder{onviftest.SubProfile: {FPS: 12, GovLength: 24}},
	})
	c := NewClient(cam, fastOptions())
	info, err := c.DeviceInfo(t.Context())
	if err != nil || info != (DeviceInfo{Manufacturer: "Acme", Model: "PT-1", Firmware: "1.0"}) {
		t.Errorf("DeviceInfo = %+v, %v", info, err)
	}
	profiles, err := c.Profiles(t.Context())
	if err != nil || len(profiles) != 2 {
		t.Fatalf("Profiles = %+v, %v; want 2", profiles, err)
	}
	main, sub := profiles[0], profiles[1]
	if main.Token != onviftest.MainProfile || !main.PTZ || main.Encoder.W != 1920 || main.Encoder.H != 1080 ||
		main.Encoder.FPS != 25 || main.Encoder.GovLength != 50 || main.Encoder.Codec != "H264" || main.Encoder.Profile != "Main" {
		t.Errorf("main profile = %+v", main)
	}
	if sub.Token != onviftest.SubProfile || sub.Encoder.W != 640 || sub.Encoder.FPS != 12 || sub.Encoder.GovLength != 24 ||
		sub.Encoder.BitrateKbps != 512 || sub.Encoder.Token == "" {
		t.Errorf("sub profile = %+v", sub)
	}
}

// TestEncoder_SetAndReadBack (FLW-08): a configuration within the options
// is applied and read back; one outside them, or on a locked camera, is
// refused with a typed error and changes nothing.
func TestEncoder_SetAndReadBack(t *testing.T) {
	sim, cam := newSim(t, onviftest.Config{})
	c := NewClient(cam, fastOptions())
	profiles, err := c.Profiles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	sub := profiles[1].Encoder
	opts, err := c.EncoderOptions(t.Context(), sub.Token)
	if err != nil || opts.FPSMax != 30 || opts.GovMax != 150 || len(opts.Resolutions) == 0 || opts.BitrateMax != 8192 {
		t.Fatalf("EncoderOptions = %+v, %v", opts, err)
	}
	want := sub
	want.FPS, want.GovLength, want.BitrateKbps, want.W, want.H = 15, 15, 768, 640, 360
	if !opts.Allows(want) {
		t.Fatalf("the options %+v do not allow %+v", opts, want)
	}
	if err := c.SetEncoder(t.Context(), want); err != nil {
		t.Fatalf("SetEncoder: %v", err)
	}
	profiles, err = c.Profiles(t.Context())
	if err != nil || profiles[1].Encoder.FPS != 15 || profiles[1].Encoder.GovLength != 15 || profiles[1].Encoder.BitrateKbps != 768 {
		t.Errorf("read back %+v, %v; want 15 fps, GOP 15, 768 kbps", profiles[1].Encoder, err)
	}

	bad := want
	bad.FPS = 60
	if opts.Allows(bad) {
		t.Errorf("the options allow 60 fps")
	}
	if err := c.SetEncoder(t.Context(), bad); !errors.Is(err, ErrFault) {
		t.Errorf("SetEncoder(60 fps): %v; want ErrFault", err)
	}
	if got := sim.Encoder(onviftest.SubProfile); got.FPS != 15 {
		t.Errorf("the camera's substream is %+v after a refused set", got)
	}

	_, lockedCam := newSim(t, onviftest.Config{ProfileLocked: true})
	locked := NewClient(lockedCam, fastOptions())
	if err := locked.SetEncoder(t.Context(), want); !errors.Is(err, ErrNotSupported) {
		t.Errorf("SetEncoder on a locked camera: %v; want ErrNotSupported", err)
	}
	if err := c.SetEncoder(t.Context(), Encoder{}); !errors.Is(err, errBadEncoder) {
		t.Errorf("SetEncoder(zero): %v", err)
	}
}
