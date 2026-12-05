package onvif

import (
	"context"
	"time"
)

// This file is the Client's surface for the hub's other ONVIF packages
// (events): the requests, the timeouts and the services' addresses. The
// logins, the clock offset and the pause stay inside the client.

// Client sends a camera's SOAP requests with what its logins learned.
type Client struct{ c *client }

// Services are the XAddrs of a camera's services, rebased on the device
// XAddr: "" for a service the camera does not have.
type Services struct {
	Events, Media string
	PullPoint     bool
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

// Services reads the XAddrs of the camera's events and media services.
func (c *Client) Services(ctx context.Context) (Services, error) {
	s, err := c.c.services(ctx)
	return Services{Events: s.events, Media: s.media, PullPoint: s.pullPoint}, err
}

// Call sends a request with the client's login: header goes into the SOAP
// header after the WS-Security one, and out decodes the body's response.
func (c *Client) Call(ctx context.Context, endpoint, action, header, body string, out any) error {
	return c.c.call(ctx, endpoint, action, header, body, out)
}

// Rebase is a service's XAddr on the camera's device XAddr (see rebase).
func (c *Client) Rebase(service string) string { return rebase(service, c.c.cam.XAddr) }

// EscapeText is s escaped for XML character data.
func EscapeText(s string) string { return escapeText(s) }
