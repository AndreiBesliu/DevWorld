package onvif

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// TestErrors_NameNoSecret (HUB-03): every Client call's error, on a closed
// port, a refused login, a fixed camera's PTZ, a locked encoder and an
// oversized reply, names no address, port, user, password or URI.
func TestErrors_NameNoSecret(t *testing.T) {
	closed := sentinelCamera()
	closed.XAddr = closedXAddr(t)

	_, wrong := newSim(t, onviftest.Config{StreamURIs: map[string]string{"main": "rtsp://SENT" + "INEL-uri/main"}})
	wrong.Pass = "SENT" + "INEL-wrong"

	_, locked := newSim(t, onviftest.Config{ProfileLocked: true})

	huge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("<a>SENT"+"INEL-reply</a>", 200000)))
	}))
	t.Cleanup(huge.Close)
	big := sentinelCamera()
	big.XAddr = huge.URL + "/onvif/device_service"

	calls := map[string]func(context.Context, *Client) error{
		"DeviceInfo": func(ctx context.Context, c *Client) error { _, err := c.DeviceInfo(ctx); return err },
		"Profiles":   func(ctx context.Context, c *Client) error { _, err := c.Profiles(ctx); return err },
		"StreamURI": func(ctx context.Context, c *Client) error {
			_, err := c.StreamURI(ctx, onviftest.MainProfile)
			return err
		},
		"SnapshotURI": func(ctx context.Context, c *Client) error {
			_, err := c.SnapshotURI(ctx, onviftest.MainProfile)
			return err
		},
		"EncoderOptions": func(ctx context.Context, c *Client) error {
			_, err := c.EncoderOptions(ctx, "enc-Profile_1")
			return err
		},
		"SetEncoder": func(ctx context.Context, c *Client) error {
			return c.SetEncoder(ctx, Encoder{Token: "enc-" + onviftest.SubProfile, Codec: "H264", W: 640, H: 360, FPS: 15, GovLength: 15})
		},
		"PTZNodes": func(ctx context.Context, c *Client) error { _, err := c.PTZNodes(ctx); return err },
		"PTZStatus": func(ctx context.Context, c *Client) error {
			_, err := c.PTZStatus(ctx, onviftest.MainProfile)
			return err
		},
		"ContinuousMove": func(ctx context.Context, c *Client) error {
			return c.ContinuousMove(ctx, onviftest.MainProfile, Velocity{Pan: 1}, time.Second)
		},
		"Stop": func(ctx context.Context, c *Client) error { return c.Stop(ctx, onviftest.MainProfile) },
		"Presets": func(ctx context.Context, c *Client) error {
			_, err := c.Presets(ctx, onviftest.MainProfile)
			return err
		},
		"SetPreset": func(ctx context.Context, c *Client) error {
			_, err := c.SetPreset(ctx, onviftest.MainProfile, "p")
			return err
		},
	}
	for camName, cam := range map[string]CameraRef{"closed": closed, "wrong": wrong, "locked": locked, "huge": big} {
		secrets := []string{"SENT" + "INEL", "127.0.0.1", "192.0.2.77", hostPort(t, cam.XAddr), "http://", "rtsp://", cam.User, cam.Pass}
		for name, call := range calls {
			err := call(t.Context(), NewClient(cam, fastOptions()))
			if err == nil {
				if camName != "locked" {
					t.Errorf("%s on %s camera succeeded", name, camName)
				}
				continue
			}
			for _, s := range secrets {
				if strings.Contains(err.Error(), s) {
					t.Errorf("%s on %s camera: error %q holds %q", name, camName, err, s)
				}
			}
		}
	}
}
