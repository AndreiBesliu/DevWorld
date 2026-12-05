package cameras

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/streamprobe"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
)

// defaultAnalyzeFor is how long the probe watches each stream.
const defaultAnalyzeFor = 5 * time.Second

// addAnalyzeFor is how long Add watches an RTSP URL's stream, its login.
const addAnalyzeFor = 2 * time.Second

// Deps are what a Service needs. Catalog, Config and Sealer are required.
type Deps struct {
	Catalog *catalog.DB
	Config  *config.Store
	Sealer  crypto.Sealer
	// Now is the hub's clock; time.Now by default.
	Now func() time.Time
	// Log gets the service's events, with camera ids only; discarded by
	// default.
	Log *slog.Logger
	// ONVIF are the ONVIF clients' options; their Clock is Now by default.
	ONVIF onvif.Options
	// AnalyzeFor is how long the probe watches each stream; 5 s by
	// default.
	AnalyzeFor time.Duration
	// Analyze analyses a stream; streamprobe.Analyze by default.
	Analyze func(ctx context.Context, rawURL, user, pass string, d time.Duration) (streamprobe.Report, error)
	// OnHealth, when set, is told each camera's new health, and nil when
	// the camera is removed.
	OnHealth func(cameraID string, h *hubv1.CameraHealth)
	// OnStreamsChanged, when set, is called after a change that may change
	// StreamSources: a camera added, updated, probed or removed.
	OnStreamsChanged func()
}

// Service adds, checks and changes the hub's cameras (F2, §8.2). A camera's
// password is sealed before it is stored, and never leaves the service in a
// response, a log or an error (HUB-03, FLW-07).
type Service struct {
	d    Deps
	lock *lockout

	mu      sync.Mutex
	health  map[string]*hubv1.CameraHealth
	busy    map[string]*sync.Mutex
	heads   map[string]*ptzHead
	headGen map[string]uint64 // bumped by forgetHead
}

// New is a Service of d.
func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.ONVIF.Clock == nil {
		d.ONVIF.Clock = d.Now
	}
	if d.AnalyzeFor <= 0 {
		d.AnalyzeFor = defaultAnalyzeFor
	}
	if d.Analyze == nil {
		d.Analyze = streamprobe.Analyze
	}
	return &Service{d: d, lock: newLockout(d.Now), health: map[string]*hubv1.CameraHealth{}, busy: map[string]*sync.Mutex{},
		heads: map[string]*ptzHead{}, headGen: map[string]uint64{}}
}

// hold serialises the long calls (probe, profile, update, snapshot) of one
// camera; the returned func releases it.
func (s *Service) hold(id string) func() {
	s.mu.Lock()
	m := s.busy[id]
	if m == nil {
		m = &sync.Mutex{}
		s.busy[id] = m
	}
	s.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// hostRE is a host name or an IPv4 address as the owner types it.
var hostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// invalid is a *config.InvalidError of one violation.
func invalid(v string) error { return &config.InvalidError{Violations: []string{v}} }

// xaddr is the device service XAddr of host and port.
func xaddr(host string, port int) string {
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/onvif/device_service"
}

// client is an ONVIF client of c with cr, whose refused logins count
// toward c's lockout.
func (s *Service) client(c camera, cr creds) *onvif.Client {
	opts := s.d.ONVIF
	key := keyOf(c)
	opts.OnRefusal = func() bool { return s.lock.refused(key) }
	return onvif.NewClient(onvif.CameraRef{ID: c.ID, XAddr: xaddr(c.Host, c.OnvifPort), User: cr.User, Pass: cr.Pass}, opts)
}

// hostKey is the lockout key of a host and port: one per camera, however
// the owner spells its name.
func hostKey(scheme, host string, port int) string {
	return scheme + ":" + net.JoinHostPort(strings.ToLower(strings.TrimSuffix(host, ".")), strconv.Itoa(port))
}

// keyOf is camera c's lockout key: its ONVIF host and port, or its RTSP
// URL's.
func keyOf(c camera) string {
	if c.Source == sourceONVIF {
		return hostKey("onvif", c.Host, c.OnvifPort)
	}
	u, err := url.Parse(c.RTSPURL)
	if err != nil {
		return hostKey("rtsp", c.Host, 554)
	}
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = 554
	}
	return hostKey("rtsp", u.Hostname(), port)
}

// analyze analyses rawURL's stream for d with cr; a refused login counts
// toward key's lockout.
func (s *Service) analyze(ctx context.Context, key, rawURL string, cr creds, d time.Duration) (streamprobe.Report, error) {
	rep, err := s.d.Analyze(ctx, withQuery(rawURL, cr.Query), cr.User, cr.Pass, d)
	if errors.Is(err, streamprobe.ErrAuth) {
		s.lock.refused(key)
	}
	return rep, err
}

// credentialKeys are the query keys by which some cameras (Foscam, some
// Uniview) take their login in the RTSP URL.
var credentialKeys = map[string]bool{"user": true, "username": true, "usr": true, "pass": true, "password": true, "pwd": true,
	"passwd": true}

// splitRTSP is raw, an rtsp:// URL, without its user info and without the
// query's credential keys, and those credentials. It refuses another
// scheme, a URL without a host, and a fragment.
func splitRTSP(raw string) (clean string, cr creds, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "rtsp" && u.Scheme != "rtsps") || u.Hostname() == "" || u.Fragment != "" || u.Opaque != "" {
		return "", creds{}, false
	}
	if u.User != nil {
		cr.User = u.User.Username()
		cr.Pass, _ = u.User.Password()
		u.User = nil
	}
	if u.RawQuery != "" {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return "", creds{}, false
		}
		secret := url.Values{}
		for k, v := range q {
			if credentialKeys[strings.ToLower(k)] {
				secret[k] = v
				delete(q, k)
			}
		}
		if len(secret) > 0 {
			cr.Query = secret.Encode()
			u.RawQuery = q.Encode()
		}
	}
	return u.String(), cr, true
}

// withQuery is rawURL with the credential query q added back.
func withQuery(rawURL, q string) string {
	if q == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if u.RawQuery == "" {
		u.RawQuery = q
	} else {
		u.RawQuery += "&" + q
	}
	return u.String()
}

// rtspPath is the path and query of an rtsp URL without user info.
func rtspPath(clean string) string {
	u, err := url.Parse(clean)
	if err != nil {
		return ""
	}
	return u.RequestURI()
}

// Add logs in to the camera once, then stores it with its sealed
// credentials, at revision expected. The login's refusal counts toward the
// host's lockout.
func (s *Service) Add(ctx context.Context, actor string, req *hubv1.AddCameraRequest) (*hubv1.Camera, uint64, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return nil, 0, err
	}
	c := camera{ID: id.String(), Name: req.GetName(), Caps: &hubv1.CameraCapabilities{}, CreatedMs: s.d.Now().UnixMilli(),
		Streams: map[string]stream{}}
	cr := creds{User: req.GetUsername(), Pass: req.GetPassword()}
	switch {
	case req.GetOnvif() != nil:
		host, port := strings.TrimSpace(req.GetOnvif().GetHost()), int(req.GetOnvif().GetPort())
		if port == 0 {
			port = 80
		}
		if !hostRE.MatchString(host) || port > 65535 {
			return nil, 0, invalid("onvif.host: host")
		}
		c.Host, c.OnvifPort, c.Source = host, port, sourceONVIF
		cl := s.client(c, cr)
		var info onvif.DeviceInfo
		if err := s.lock.login(keyOf(c), func() error {
			var err error
			info, err = cl.DeviceInfo(ctx)
			return err
		}); err != nil {
			return nil, 0, err
		}
		c.Vendor, c.Model, c.Firmware = clean(info.Manufacturer), clean(info.Model), clean(info.Firmware)
		c.Caps.Onvif = true
		c.TimeOffsetMs = cl.ClockOffset().Milliseconds()
		if profiles, err := cl.Profiles(ctx); err == nil {
			for i, p := range profiles[:min(len(profiles), 2)] {
				c.Streams[[]string{profileMain, profileSub}[i]] = stream{Token: p.Token}
			}
		}
	case req.GetRtspUrl() != "":
		cleanURL, inURL, ok := splitRTSP(req.GetRtspUrl())
		if !ok {
			return nil, 0, invalid("rtsp_url: url")
		}
		if inURL.User != "" || inURL.Pass != "" {
			cr.User, cr.Pass = inURL.User, inURL.Pass
		}
		cr.Query = inURL.Query
		u, _ := url.Parse(cleanURL)
		c.Host, c.Source, c.RTSPURL = u.Hostname(), sourceRTSPURL, cleanURL
		var rep streamprobe.Report
		if err := s.lock.login(keyOf(c), func() error {
			var err error
			rep, err = s.analyze(ctx, keyOf(c), cleanURL, cr, addAnalyzeFor)
			if errors.Is(err, streamprobe.ErrNoMedia) || errors.Is(err, streamprobe.ErrNoVideo) {
				return nil // the login worked; the probe reports the stream
			}
			return err
		}); err != nil {
			return nil, 0, err
		}
		if rep.Frames > 0 {
			c.Streams[profileMain] = streamFromReport(rep, "")
		}
	default:
		return nil, 0, invalid("target: required")
	}
	var sealed []byte
	if !cr.empty() {
		c.SecretID = "camera/" + c.ID
		if sealed, err = s.seal(ctx, c.SecretID, cr); err != nil {
			return nil, 0, err
		}
	}
	rev, err := s.d.Config.Apply(ctx, actor, req.GetExpectedConfigRevision(), "camera.add", c.ID, func(tx *sql.Tx) (proto.Message, error) {
		return s.toProto(c), insertCamera(ctx, tx, c, sealed, s.d.Sealer.Backend())
	})
	if err != nil {
		return nil, 0, err
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "camera added", slog.String("camera_id", c.ID), slog.String("source", c.Source))
	s.streamsChanged()
	return s.toProto(c), rev, nil
}

// seal is cr sealed under label.
func (s *Service) seal(ctx context.Context, label string, cr creds) ([]byte, error) {
	plain, err := cr.marshal()
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return s.d.Sealer.Seal(ctx, label, plain)
}

// load reads camera id and its credentials.
func (s *Service) load(ctx context.Context, id string) (camera, creds, error) {
	var c camera
	var blob []byte
	err := s.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		if c, err = loadCamera(ctx, tx, id); err != nil {
			return err
		}
		if c.SecretID != "" {
			blob, err = readSecret(ctx, tx, c.SecretID)
		}
		return err
	})
	if err != nil {
		return camera{}, creds{}, err
	}
	if blob == nil {
		return c, creds{}, nil
	}
	plain, err := s.d.Sealer.Unseal(ctx, c.SecretID, blob)
	if err != nil {
		return camera{}, creds{}, fmt.Errorf("cameras: open the credentials of %s: %w", c.ID, err)
	}
	defer clear(plain)
	cr, err := unmarshalCreds(plain)
	return c, cr, err
}

// List is every camera.
func (s *Service) List(ctx context.Context) ([]*hubv1.Camera, error) {
	var cams []camera
	err := s.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		cams, err = listCameras(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]*hubv1.Camera, 0, len(cams))
	for _, c := range cams {
		out = append(out, s.toProto(c))
	}
	return out, nil
}

// Get is camera id; ErrNotFound when there is none.
func (s *Service) Get(ctx context.Context, id string) (*hubv1.Camera, error) {
	var c camera
	err := s.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		c, err = loadCamera(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.toProto(c), nil
}

// Update renames camera id and, with both username and password, changes
// its credentials after one login with them, at revision expected.
func (s *Service) Update(ctx context.Context, actor string, req *hubv1.UpdateCameraRequest) (*hubv1.Camera, uint64, error) {
	if req.Username != nil != (req.Password != nil) {
		return nil, 0, invalid("username: password and username go together")
	}
	id := req.GetCameraId()
	defer s.hold(id)()
	c, old, err := s.load(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	var sealed []byte
	if req.Username != nil {
		// A URL's credential query stays: the owner changes the account.
		cr := creds{User: req.GetUsername(), Pass: req.GetPassword(), Query: old.Query}
		if err := s.lock.login(keyOf(c), func() error { return s.tryLogin(ctx, c, cr) }); err != nil {
			return nil, 0, err
		}
		if !cr.empty() {
			if c.SecretID == "" {
				c.SecretID = "camera/" + c.ID
			}
			if sealed, err = s.seal(ctx, c.SecretID, cr); err != nil {
				return nil, 0, err
			}
		}
	}
	if req.Name != nil {
		c.Name = req.GetName()
	}
	rev, err := s.d.Config.Apply(ctx, actor, req.GetExpectedConfigRevision(), "camera.update", id, func(tx *sql.Tx) (proto.Message, error) {
		if _, err := tx.ExecContext(ctx, "UPDATE cameras SET name = ? WHERE id = ?", c.Name, id); err != nil {
			return nil, err
		}
		switch {
		case sealed != nil:
			if err := putSecret(ctx, tx, c.SecretID, sealed, s.d.Sealer.Backend()); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE cameras SET secret_id = ? WHERE id = ?", c.SecretID, id); err != nil {
				return nil, err
			}
		case req.Username != nil && c.SecretID != "":
			// New empty credentials: the camera takes no login.
			if _, err := tx.ExecContext(ctx, "UPDATE cameras SET secret_id = NULL WHERE id = ?", id); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM secrets WHERE id = ?", c.SecretID); err != nil {
				return nil, err
			}
			c.SecretID = ""
		}
		return s.toProto(c), nil
	})
	if err != nil {
		return nil, 0, err
	}
	s.forgetHead(id)
	s.streamsChanged()
	return s.toProto(c), rev, nil
}

// tryLogin logs in to c once with cr.
func (s *Service) tryLogin(ctx context.Context, c camera, cr creds) error {
	if c.Source == sourceONVIF {
		_, err := s.client(c, cr).DeviceInfo(ctx)
		return err
	}
	_, err := s.analyze(ctx, keyOf(c), c.RTSPURL, cr, addAnalyzeFor)
	if errors.Is(err, streamprobe.ErrNoMedia) || errors.Is(err, streamprobe.ErrNoVideo) {
		return nil
	}
	return err
}

// Remove deletes camera id, its streams and its sealed credentials in one
// transaction, at revision expected, and clears its alerts.
func (s *Service) Remove(ctx context.Context, actor, id string, expected uint64) (uint64, error) {
	defer s.hold(id)()
	at := s.d.Now().UnixMilli()
	rev, err := s.d.Config.Apply(ctx, actor, expected, "camera.remove", id, func(tx *sql.Tx) (proto.Message, error) {
		c, err := loadCamera(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		if err := deleteCamera(ctx, tx, c); err != nil {
			return nil, err
		}
		if err := clearAlerts(ctx, tx, "", id, at); err != nil {
			return nil, err
		}
		return &hubv1.Camera{Id: id}, nil
	})
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	delete(s.health, id)
	s.mu.Unlock()
	s.forgetHead(id)
	s.mu.Lock()
	delete(s.busy, id)
	s.mu.Unlock()
	if s.d.OnHealth != nil {
		s.d.OnHealth(id, nil)
	}
	s.streamsChanged()
	return rev, nil
}

// Snapshot is the camera's JPEG snapshot (T18), of its main profile.
func (s *Service) Snapshot(ctx context.Context, id string) ([]byte, error) {
	defer s.hold(id)()
	c, cr, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.Source != sourceONVIF {
		return nil, ErrNoOnvif
	}
	cl := s.client(c, cr)
	token := c.Streams[profileMain].Token
	var jpeg []byte
	err = s.lock.login(keyOf(c), func() error {
		if token == "" {
			profiles, err := cl.Profiles(ctx)
			if err != nil {
				return err
			}
			if len(profiles) == 0 {
				return fmt.Errorf("%w: no media profile", onvif.ErrNotSupported)
			}
			token = profiles[0].Token
		}
		var err error
		jpeg, err = cl.Snapshot(ctx, token)
		return err
	})
	return jpeg, err
}

// SecurityWarnings are camera id's security warnings (§8.2 step 8),
// compared locally with its stored credentials.
func (s *Service) SecurityWarnings(ctx context.Context, id string) ([]*hubv1.SecurityWarning, error) {
	c, cr, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	return Warnings(c.Vendor, cr.User, cr.Pass), nil
}

// setHealth records camera id's health, and tells Deps.OnHealth.
func (s *Service) setHealth(id string, state hubv1.CameraHealthState, detail string) {
	s.mu.Lock()
	cur := s.health[id]
	if cur != nil && cur.GetState() == state && cur.GetDetail() == detail {
		s.mu.Unlock()
		return
	}
	since := timestamppb.New(s.d.Now())
	if cur != nil && cur.GetState() == state {
		since = cur.GetSince()
	}
	h := &hubv1.CameraHealth{State: state, Detail: detail, Since: since}
	s.health[id] = h
	s.mu.Unlock()
	if s.d.OnHealth != nil {
		s.d.OnHealth(id, proto.CloneOf(h))
	}
}

// toProto is c as the contract's Camera, with its health.
func (s *Service) toProto(c camera) *hubv1.Camera {
	src := hubv1.CameraSource_CAMERA_SOURCE_ONVIF
	if c.Source == sourceRTSPURL {
		src = hubv1.CameraSource_CAMERA_SOURCE_RTSP_URL
	}
	out := &hubv1.Camera{Id: c.ID, Name: c.Name, Vendor: c.Vendor, Model: c.Model, Firmware: c.Firmware, Host: c.Host,
		OnvifPort: clampU32(c.OnvifPort), Source: src, Caps: proto.CloneOf(c.Caps), TimeOffsetMs: c.TimeOffsetMs,
		HasCredentials: c.SecretID != ""}
	for _, p := range []string{profileMain, profileSub} {
		st, ok := c.Streams[p]
		if !ok || st.Codec == "" {
			continue
		}
		info := st.info(p)
		if p == profileMain && c.Source == sourceRTSPURL {
			info.RtspPath = rtspPath(c.RTSPURL)
		}
		out.Streams = append(out.Streams, info)
	}
	s.mu.Lock()
	if h := s.health[c.ID]; h != nil {
		out.Health = proto.CloneOf(h)
	}
	s.mu.Unlock()
	return out
}

// clean is a camera's text (vendor, model, firmware) as stored: printable,
// at most 64 characters.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 64 {
		s = string(r[:64])
	}
	return s
}
