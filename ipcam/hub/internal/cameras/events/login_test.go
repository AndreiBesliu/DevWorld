package events

import (
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// TestEvents_ClockSkewUsesOffset (§8.2, P42): a camera whose clock is 2 h
// ahead still accepts the WS-UsernameToken digest, since Created is shifted
// by GetSystemDateAndTime's offset.
func TestEvents_ClockSkewUsesOffset(t *testing.T) {
	sim, cam := newSim(t, onviftest.Config{ClockSkew: 2 * time.Hour, WSSEOnly: true})
	res, err := onvif.Probe(t.Context(), cam, clientOptions())
	if err != nil {
		t.Fatalf("onvif.Probe: %v", err)
	}
	if res.Auth != onvif.AuthWSSEDigest {
		t.Errorf("Auth = %q; want %q", res.Auth, onvif.AuthWSSEDigest)
	}
	if off := time.Duration(res.ClockOffsetMs) * time.Millisecond; off < 2*time.Hour-5*time.Second || off > 2*time.Hour+5*time.Second {
		t.Errorf("ClockOffsetMs = %d; want about 2 h", res.ClockOffsetMs)
	}
	sub := subscribe(t, cam, fastOptions())
	if !sub.Healthy() {
		t.Error("Healthy() = false on a skewed camera")
	}
	for _, r := range sim.Requests() {
		if r.Credentialed() && !r.Accepted {
			t.Errorf("request %s with %s was refused", r.Op, r.Auth)
		}
	}
}

// TestEvents_DigestOnlyCamera (§8.2): a camera that refuses the
// WS-UsernameToken falls back to HTTP digest, and keeps using it.
func TestEvents_DigestOnlyCamera(t *testing.T) {
	sim, cam := newSim(t, onviftest.Config{DigestOnly: true, Brand: "Acme", Model: "X1"})
	res, err := onvif.Probe(t.Context(), cam, clientOptions())
	if err != nil {
		t.Fatalf("onvif.Probe: %v", err)
	}
	if res.Auth != onvif.AuthHTTPDigest || res.Brand != "Acme" || res.Model != "X1" || !res.EventsService || !res.PullPoint {
		t.Errorf("onvif.Probe = %+v; want http-digest, Acme X1, events with PullPoint", res)
	}
	sub := subscribe(t, cam, fastOptions())
	sim.Emit("tns1:VideoSource/MotionAlarm", true)
	select {
	case e := <-sub.Events():
		if !e.Motion {
			t.Errorf("event = %+v; want motion", e)
		}
	case <-time.After(time.Second):
		t.Fatal("no event from a digest-only camera")
	}
	refused := 0
	for _, r := range sim.Requests() {
		if r.Credentialed() && !r.Accepted {
			refused++
		}
	}
	// Each login (Probe's, Subscribe's) tries the WS-UsernameToken once;
	// its later requests go straight to digest.
	if refused > 2 {
		t.Errorf("%d refused requests; want the WS-UsernameToken tried once per login", refused)
	}
}

// TestEvents_NeverSendsPasswordText (§8.2): no request carries the
// WS-UsernameToken PasswordText, nor the password in clear, whatever the
// camera accepts or refuses.
func TestEvents_NeverSendsPasswordText(t *testing.T) {
	for _, cfg := range []onviftest.Config{{}, {DigestOnly: true}, {WSSEOnly: true}, {ClockSkew: time.Hour}} {
		sim, cam := newSim(t, cfg)
		_, _ = onvif.Probe(t.Context(), cam, clientOptions())
		_, _ = onvif.StreamURI(t.Context(), cam, "sub", clientOptions())
		if sub, err := Subscribe(t.Context(), cam, fastOptions()); err == nil {
			time.Sleep(2 * minute)
			_ = sub.Close(t.Context())
		}
		wrong := cam
		wrong.Pass = "SENT" + "INEL-wrong"
		_, _ = onvif.Probe(t.Context(), wrong, clientOptions())
		for _, r := range sim.Requests() {
			if r.Auth == onviftest.AuthWSSEText {
				t.Errorf("%+v: %s sent a PasswordText", cfg, r.Op)
			}
			for _, pass := range []string{cam.Pass, wrong.Pass} {
				if r.Contains(pass) {
					t.Errorf("%+v: %s carries the password in clear", cfg, r.Op)
				}
			}
		}
	}
}

// clientOptions are fastOptions' settings for onvif's own calls.
func clientOptions() onvif.Options { return fastOptions().Client() }
