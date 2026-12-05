package onvif

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// Options are a client's settings. A zero field takes its default.
type Options struct {
	// HTTP is the client of the SOAP requests; by default one that goes
	// through no proxy and follows no redirect.
	HTTP *http.Client
	// Clock is the hub's clock; time.Now by default.
	Clock func() time.Time
	// CallTimeout is the time a request gets to answer (10 s).
	CallTimeout time.Duration
	// AuthPause is the pause after 3 refused logins (60 s, §8.2).
	AuthPause time.Duration
}

// withDefaults is o with its zero fields set to their defaults.
func (o Options) withDefaults() Options {
	if o.HTTP == nil {
		o.HTTP = sharedHTTPClient()
	}
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.CallTimeout <= 0 {
		o.CallTimeout = defaultCallTimeout
	}
	if o.AuthPause <= 0 {
		o.AuthPause = 60 * time.Second
	}
	return o
}

// sharedHTTPClient is the default client, one for every camera, so that
// their idle connections share one pool.
var sharedHTTPClient = sync.OnceValue(defaultHTTPClient)

// defaultHTTPClient reaches a camera on the LAN directly: no proxy of the
// environment, no redirect.
func defaultHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
