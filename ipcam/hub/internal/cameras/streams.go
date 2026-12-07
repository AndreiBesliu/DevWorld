package cameras

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
)

// The live gateway's profile names (live.Profile).
const (
	StreamMain = profileMain
	StreamSub  = profileSub
)

// StreamSource is what the live gateway needs to play one stream of a
// camera: its URL without user info (with a credential query added back)
// and the login. It holds a password: it must never be logged or sent.
type StreamSource struct {
	CameraID, Profile string
	URL, User, Pass   string
}

// String keeps the login out of a %v.
func (s StreamSource) String() string {
	return "StreamSource(" + s.CameraID + "/" + s.Profile + ")"
}

// streamsChanged tells Deps.OnStreamsChanged.
func (s *Service) streamsChanged() {
	if s.d.OnStreamsChanged != nil {
		s.d.OnStreamsChanged()
	}
}

// StreamSources are the streams of every camera: the main stream and,
// when the camera has one, the substream. An ONVIF camera is asked for
// its stream URIs, whose host is replaced by the camera's (as the probe
// does); a camera that does not answer is left out and logged by id, so
// one camera never keeps the others from streaming.
func (s *Service) StreamSources(ctx context.Context) ([]StreamSource, error) {
	var cams []camera
	err := s.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		cams, err = listCameras(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	var out []StreamSource
	for _, listed := range cams {
		c, cr, err := s.load(ctx, listed.ID)
		if err != nil {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "camera streams unavailable", slog.String("camera_id", listed.ID), slog.String("err", "credentials"))
			continue
		}
		srcs, err := s.streamSources(ctx, c, cr)
		if err != nil {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "camera streams unavailable", slog.String("camera_id", c.ID),
				slog.String("reason", reasonOf(err)))
			continue
		}
		out = append(out, srcs...)
	}
	return out, nil
}

func (s *Service) streamSources(ctx context.Context, c camera, cr creds) ([]StreamSource, error) {
	if c.Source == sourceRTSPURL {
		if c.RTSPURL == "" {
			return nil, nil
		}
		return []StreamSource{{CameraID: c.ID, Profile: profileMain, URL: withQuery(c.RTSPURL, cr.Query), User: cr.User, Pass: cr.Pass}}, nil
	}
	cl := s.client(c, cr)
	var out []StreamSource
	for _, profile := range []string{profileMain, profileSub} {
		st, ok := c.Streams[profile]
		if !ok || st.Token == "" {
			continue
		}
		var uri string
		err := s.lock.login(keyOf(c), func() error {
			var err error
			uri, err = cl.StreamURI(ctx, st.Token)
			return err
		})
		if err != nil {
			return nil, classify(err)
		}
		clean, inURI, ok := splitRTSP(uri)
		if !ok {
			return nil, ErrUnreachable
		}
		use := cr
		if use.User == "" && use.Pass == "" {
			use.User, use.Pass = inURI.User, inURI.Pass
		}
		if use.Query == "" {
			use.Query = inURI.Query
		}
		out = append(out, StreamSource{CameraID: c.ID, Profile: profile, URL: withQuery(rebaseRTSP(clean, c.Host), use.Query),
			User: use.User, Pass: use.Pass})
	}
	return out, nil
}

// reasonOf names a classified error for a log line, which must not hold
// the wrapped error's text: it may name the camera's address.
func reasonOf(err error) string {
	switch {
	case errors.Is(err, ErrAuth):
		return "auth"
	case errors.Is(err, ErrOnvifDisabled):
		return "onvif_disabled"
	default:
		return "unreachable"
	}
}

// EventSources are the ONVIF cameras whose probe found events, each with
// its address and login for an events subscription (F1-04). A ref holds a
// password: it must never be logged or sent; its %v and %#v keep it out.
// A camera whose credentials cannot be opened is left out and logged by id.
func (s *Service) EventSources(ctx context.Context) ([]onvif.CameraRef, error) {
	var cams []camera
	err := s.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		cams, err = listCameras(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	var out []onvif.CameraRef
	for _, listed := range cams {
		if listed.Source != sourceONVIF || !listed.Caps.GetEvents() {
			continue
		}
		c, cr, err := s.load(ctx, listed.ID)
		if err != nil {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "camera events unavailable", slog.String("camera_id", listed.ID), slog.String("err", "credentials"))
			continue
		}
		out = append(out, onvif.CameraRef{ID: c.ID, XAddr: xaddr(c.Host, c.OnvifPort), User: cr.User, Pass: cr.Pass})
	}
	return out, nil
}
