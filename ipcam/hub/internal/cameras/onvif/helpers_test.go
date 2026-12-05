package onvif

import (
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// The tests run §8.2's minutes as fractions of a second: one minute of its
// timing is minute below.
const minute = 250 * time.Millisecond

// fastOptions are Options with the pause after 3 refused logins (60 s)
// scaled so that one minute is minute.
func fastOptions() Options {
	return Options{CallTimeout: minute / 3, AuthPause: minute}
}

// newSim starts a simulated camera with the sentinel credentials, and the
// camera that reaches it.
func newSim(t *testing.T, cfg onviftest.Config) (*onviftest.Sim, CameraRef) {
	t.Helper()
	cam := sentinelCamera()
	cfg.User, cfg.Pass = cam.User, cam.Pass
	sim := onviftest.New(cfg)
	t.Cleanup(sim.Close)
	cam.XAddr = sim.XAddr()
	return sim, cam
}

// closedXAddr is a device service XAddr on a loopback port that nothing
// listens on.
func closedXAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + addr + "/onvif/device_service"
}

// hostPort is the host:port of rawURL.
func hostPort(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}
