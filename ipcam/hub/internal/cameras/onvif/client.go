package onvif

import (
	"context"
	"sync"
	"time"
)

// This file is the Client's surface: for the hub's other ONVIF packages
// (events) the requests, the timeouts and the services' addresses; for the
// camera service the device, media (profiles.go) and PTZ (ptz.go) calls.
// The logins, the clock offset and the pause stay inside the client.

// Client sends a camera's SOAP requests with what its logins learned. Its
// device, media and PTZ calls read the camera's clock and services once,
// at the first of them.
type Client struct {
	c *client

	mu  sync.Mutex
	svc *Services // nil until connect succeeds
}

// Services are the XAddrs of a camera's services, rebased on the device
// XAddr: "" for a service the camera does not have.
type Services struct {
	Events, Media, PTZ string
	PullPoint          bool
}

// NewClient is a client of cam with opts' defaults.
func NewClient(cam CameraRef, opts Options) *Client {
	return &Client{c: newClient(cam, opts)}
}

// Cam is the client's camera.
func (c *Client) Cam() CameraRef { return c.c.cam }

// Now is the hub's time.
func (c *Client) Now() time.Time { return c.c.now() }

// CallTimeout is the time a request gets to answer.
func (c *Client) CallTimeout() time.Duration { return c.c.opts.CallTimeout }

// WithTimeout is ctx bounded by the client's call timeout.
func (c *Client) WithTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return c.c.withTimeout(ctx)
}

// SyncClock reads the camera's clock, for the WS-UsernameToken's Created.
func (c *Client) SyncClock(ctx context.Context) error { return c.c.syncClock(ctx) }

// Services reads the XAddrs of the camera's events, media and PTZ
// services.
func (c *Client) Services(ctx context.Context) (Services, error) {
	s, err := c.c.services(ctx)
	return Services{Events: s.events, Media: s.media, PTZ: s.ptz, PullPoint: s.pullPoint}, err
}

// connect reads the camera's clock and services the first time, and gives
// the services read then.
func (c *Client) connect(ctx context.Context) (Services, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.svc != nil {
		return *c.svc, nil
	}
	if err := c.c.syncClock(ctx); err != nil {
		return Services{}, err
	}
	s, err := c.Services(ctx)
	if err != nil {
		return Services{}, err
	}
	c.svc = &s
	return s, nil
}

// DeviceInfo is the camera's manufacturer, model and firmware, never its
// serial number.
func (c *Client) DeviceInfo(ctx context.Context) (DeviceInfo, error) {
	if _, err := c.connect(ctx); err != nil {
		return DeviceInfo{}, err
	}
	return c.c.deviceInfo(ctx)
}

// ClockOffset is the camera's clock minus the hub's, as the last
// GetSystemDateAndTime read it.
func (c *Client) ClockOffset() time.Duration { return c.c.clockOffset() }

// AuthMethod is the login method that last worked: AuthWSSEDigest,
// AuthHTTPDigest, AuthBasic, or "" before one did.
func (c *Client) AuthMethod() string { return c.c.authMethod() }

// Call sends a request with the client's login: header goes into the SOAP
// header after the WS-Security one, and out decodes the body's response.
func (c *Client) Call(ctx context.Context, endpoint, action, header, body string, out any) error {
	return c.c.call(ctx, endpoint, action, header, body, out)
}

// Rebase is a service's XAddr on the camera's device XAddr (see rebase).
func (c *Client) Rebase(service string) string { return rebase(service, c.c.cam.XAddr) }

// EscapeText is s escaped for XML character data.
func EscapeText(s string) string { return escapeText(s) }
