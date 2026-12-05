package onvif

import (
	"errors"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// TestClient_PausesAfter3AuthFailures (§8.2): after 3 refused logins the
// client sends nothing to the camera for 60 s, so the owner's camera account
// is not locked; then it tries again.
func TestClient_PausesAfter3AuthFailures(t *testing.T) {
	sim, cam := newSim(t, onviftest.Config{})
	cam.Pass = "SENT" + "INEL-wrong"
	opts := fastOptions()
	opts.AuthPause = 5 * minute
	c := newClient(cam, opts)
	var err error
	for range 5 {
		if _, _, err = c.deviceInformation(t.Context()); errors.Is(err, ErrAuthPaused) {
			break
		}
		if !errors.Is(err, ErrAuth) {
			t.Fatalf("err = %v; want ErrAuth", err)
		}
	}
	if !errors.Is(err, ErrAuthPaused) {
		t.Fatalf("err = %v; want ErrAuthPaused after 3 refusals", err)
	}
	if got := sim.Refused(); got != 3 {
		t.Errorf("the camera refused %d logins; want 3 before the pause", got)
	}
	sent := len(sim.Requests())
	for range 3 {
		if _, _, err := c.deviceInformation(t.Context()); !errors.Is(err, ErrAuthPaused) {
			t.Errorf("err = %v during the pause; want ErrAuthPaused", err)
		}
	}
	if got := len(sim.Requests()); got != sent {
		t.Errorf("%d requests during the pause; want 0", got-sent)
	}
	if Reason(ErrAuthPaused) != ReasonAuth {
		t.Errorf("Reason(ErrAuthPaused) = %q; want %q", Reason(ErrAuthPaused), ReasonAuth)
	}
	time.Sleep(opts.AuthPause)
	if _, _, err := c.deviceInformation(t.Context()); !errors.Is(err, ErrAuth) || errors.Is(err, ErrAuthPaused) {
		t.Errorf("err = %v after the pause; want a new attempt refused with ErrAuth", err)
	}
	if got := len(sim.Requests()); got == sent {
		t.Error("no request after the pause")
	}
}
