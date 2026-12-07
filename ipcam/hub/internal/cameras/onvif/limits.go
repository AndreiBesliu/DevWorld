package onvif

import "time"

// The limits on a camera's replies (Review Focus 6): a hostile or broken
// camera's huge, endless or silent reply ends in a typed error.
const (
	// maxResponse bounds a reply's body: a longer one is cut there with
	// ErrBadReply. ONVIF replies are a few KiB; a PullMessages of 64
	// notifications stays far under it.
	maxResponse = 1 << 20
	// defaultCallTimeout is a call's time to answer, unless Options says
	// otherwise.
	defaultCallTimeout = 10 * time.Second
)
