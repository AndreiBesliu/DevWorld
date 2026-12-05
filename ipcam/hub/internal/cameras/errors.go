package cameras

import (
	"errors"
	"fmt"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/streamprobe"
)

// The camera service's errors, which the RPC layer maps to reasons
// (CTR-13). None names an address, a URL or a credential.
var (
	// ErrNotFound is a camera id that the catalog does not hold.
	ErrNotFound = errors.New("cameras: no such camera")
	// ErrAuth is a camera that refused the login.
	ErrAuth = errors.New("cameras: the camera refused the login")
	// ErrUnreachable is a camera that did not answer.
	ErrUnreachable = errors.New("cameras: the camera did not answer")
	// ErrOnvifDisabled is a camera whose web server answers but whose
	// ONVIF service does not: it is turned off.
	ErrOnvifDisabled = errors.New("cameras: the camera's ONVIF is disabled")
	// ErrSessionLimit is a camera that serves no more RTSP sessions.
	ErrSessionLimit = errors.New("cameras: the camera serves no more stream sessions")
	// ErrNoOnvif is an ONVIF call to a camera added by an RTSP URL.
	ErrNoOnvif = errors.New("cameras: the camera was added by an RTSP URL, without ONVIF")
	// ErrNoSubstream is a camera with one media profile only.
	ErrNoSubstream = errors.New("cameras: the camera has no substream profile")
	// ErrProfileLocked is a camera that refuses the substream profile.
	ErrProfileLocked = errors.New("cameras: the camera refuses to change the substream's encoder")
)

// LockedError is a login not tried: 3 failed logins to the camera (or to
// its host, before it is added) block further ones for 60 s (§8.2). It is
// an ErrAuth too.
type LockedError struct{ RetryAfter time.Duration }

func (e *LockedError) Error() string {
	return fmt.Sprintf("cameras: login paused after 3 refusals, retry after %s", e.RetryAfter.Round(time.Second))
}

// Is makes a LockedError an ErrAuth.
func (e *LockedError) Is(target error) bool { return target == ErrAuth }

// ProfileLockedError is ErrProfileLocked with the vendor guide that sets
// the substream by hand.
type ProfileLockedError struct{ GuideID string }

func (e *ProfileLockedError) Error() string { return ErrProfileLocked.Error() + " (guide " + e.GuideID + ")" }

// Is makes a ProfileLockedError an ErrProfileLocked.
func (e *ProfileLockedError) Is(target error) bool { return target == ErrProfileLocked }

// classify is err, an error of the onvif or streamprobe package, as one of
// this package's errors, which wraps it; nil for nil.
func classify(err error) error {
	var locked *LockedError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &locked), errors.Is(err, ErrNotFound), errors.Is(err, ErrProfileLocked):
		return err
	case errors.Is(err, onvif.ErrAuth), errors.Is(err, onvif.ErrAuthPaused), errors.Is(err, streamprobe.ErrAuth):
		return fmt.Errorf("%w: %w", ErrAuth, err)
	case errors.Is(err, onvif.ErrNotOnvif):
		return fmt.Errorf("%w: %w", ErrOnvifDisabled, err)
	case errors.Is(err, streamprobe.ErrSessionLimit):
		return fmt.Errorf("%w: %w", ErrSessionLimit, err)
	}
	return fmt.Errorf("%w: %w", ErrUnreachable, err)
}

// isAuth reports whether err is a refused login (not a paused one).
func isAuth(err error) bool {
	var locked *LockedError
	return errors.Is(err, ErrAuth) && !errors.As(err, &locked)
}
