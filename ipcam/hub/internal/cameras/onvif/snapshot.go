package onvif

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxSnapshot bounds a snapshot (GetSnapshotResponse: at most 2 MiB).
const maxSnapshot = 2 << 20

// ErrNotJPEG is a snapshot whose body is not a JPEG.
var ErrNotJPEG = errors.New("onvif: the snapshot is not a JPEG")

// Snapshot is the JPEG snapshot of the profile token (T18): GetSnapshotUri,
// rebased on the device XAddr, then a GET with the camera's HTTP login
// (digest, or basic when the camera offers it). The URI never leaves the
// call. It returns ErrAuth for a refused login, ErrBadReply for a body over
// 2 MiB, and ErrNotJPEG for a body that is not one.
func (c *Client) Snapshot(ctx context.Context, profile string) ([]byte, error) {
	raw, err := c.SnapshotURI(ctx, profile)
	if err != nil {
		return nil, err
	}
	uri := c.Rebase(raw)
	if u, err := url.Parse(uri); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("%w: no http snapshot URI", ErrNotSupported)
	}
	ctx, cancel := c.WithTimeout(ctx)
	defer cancel()
	status, header, body, err := c.get(ctx, uri, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized {
		values := header.Values("WWW-Authenticate")
		var setAuth func(*http.Request)
		if ch := parseDigestChallenges(values); ch != nil {
			setAuth = func(r *http.Request) {
				r.Header.Set("Authorization", ch.authorization(c.c.cam.User, c.c.cam.Pass, r.Method, r.URL.RequestURI()))
			}
		} else if offersBasic(values) {
			setAuth = func(r *http.Request) { r.SetBasicAuth(c.c.cam.User, c.c.cam.Pass) }
		} else {
			return nil, ErrAuth
		}
		if status, _, body, err = c.get(ctx, uri, setAuth); err != nil {
			return nil, err
		}
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		if c.c.opts.OnRefusal != nil {
			c.c.opts.OnRefusal()
		}
		return nil, ErrAuth
	case status/100 != 2:
		return nil, fmt.Errorf("%w: HTTP %d", ErrUnreachable, status)
	case !bytes.HasPrefix(body, []byte{0xFF, 0xD8}):
		return nil, ErrNotJPEG
	}
	return body, nil
}

// offersBasic reports whether a WWW-Authenticate value offers basic.
func offersBasic(values []string) bool {
	for _, v := range values {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), "basic") {
			return true
		}
	}
	return false
}

// get sends a GET of uri, with setAuth's login when not nil, and reads at
// most maxSnapshot bytes of the body. Its errors name no URL.
func (c *Client) get(ctx context.Context, uri string, setAuth func(*http.Request)) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%w: invalid address", ErrOnvifPort)
	}
	if setAuth != nil {
		setAuth(req)
	}
	resp, err := c.c.opts.HTTP.Do(req)
	if err != nil {
		return 0, nil, nil, transportError(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshot+1))
	if err != nil {
		return 0, nil, nil, transportError(ctx, err)
	}
	if len(body) > maxSnapshot {
		return 0, nil, nil, ErrBadReply
	}
	return resp.StatusCode, resp.Header, body, nil
}
