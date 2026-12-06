package cameras

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/streamprobe"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/config"
)

// maxClockSkew is the clock offset over which a camera's clock is wrong
// (HUB-12): the camera_clock alert, and a DEGRADED camera.
const maxClockSkew = 2 * time.Second

// alertCameraClock is the alert of a camera whose clock is off.
const alertCameraClock = "camera_clock"

// The probe's reasons, machine-read; the app translates them.
const (
	reasonAuthFailed      = "auth_failed"
	reasonUnreachable     = "unreachable"
	reasonOnvifDisabled   = "onvif_disabled"
	reasonSessionLimit    = "session_limit"
	reasonNoMedia         = "no_media"
	reasonNoVideo         = "no_video"
	reasonClockSkew       = "clock_skew"
	reasonNoOnvif         = "no_onvif"
	reasonNoSubstream     = "no_substream"
	reasonNoEvents        = "no_events"
	reasonNoPullPoint     = "no_pullpoint"
	reasonNoPTZ           = "no_ptz"
	reasonNeedsMotion     = "needs_allow_motion"
	reasonPTZUnconfirmed  = "ptz_unconfirmed"
	reasonSecurityWarning = "security_warnings"
)

// prober is one run of Probe.
type prober struct {
	s     *Service
	c     camera
	cr    creds
	cl    *onvif.Client
	emit  func(*hubv1.ProbeCameraResponse) error
	token map[string]string // the ONVIF profile tokens, by profileMain and profileSub
}

// step sends one step with the camera as it is now.
func (p *prober) step(check hubv1.ProbeCheck, state hubv1.ProbeState, reason, guide string, params map[string]string) error {
	return p.emit(&hubv1.ProbeCameraResponse{Check: check, State: state, Reason: reason, Params: params, GuideId: guide,
		Camera: p.s.toProto(p.c)})
}

// save writes what the probe learned so far.
func (p *prober) save(ctx context.Context) error {
	if err := p.s.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error { return saveObserved(ctx, tx, p.c) }); err != nil {
		return err
	}
	p.s.streamsChanged()
	return nil
}

// Probe runs §8.2's checks on camera id, in order: auth, clock, streams,
// substream, events, PTZ and security, and gives emit each step as it ends,
// the auth step as soon as the login works (O9). The PTZ check moves the
// camera only with allowMotion. A failed login ends the probe with its
// error, after its step; the other checks report their problem in their
// step and the probe goes on.
func (s *Service) Probe(ctx context.Context, id string, allowMotion bool, emit func(*hubv1.ProbeCameraResponse) error) error {
	defer s.hold(id)()
	c, cr, err := s.load(ctx, id)
	if err != nil {
		return err
	}
	p := &prober{s: s, c: c, cr: cr, emit: emit, token: map[string]string{}}
	if c.Source == sourceRTSPURL {
		return p.rtspOnly(ctx)
	}
	p.cl = s.client(c, cr)
	if err := p.auth(ctx); err != nil {
		return err
	}
	for _, f := range []func(context.Context) error{p.clock, p.streams, p.events, func(ctx context.Context) error { return p.ptz(ctx, allowMotion) },
		p.security} {
		if err := f(ctx); err != nil {
			return err
		}
	}
	return nil
}

// failure is the reason and guide of a step that failed with err.
func (p *prober) failure(err error, topic Topic) (reason, guide string) {
	switch {
	case errors.Is(err, ErrAuth):
		return reasonAuthFailed, Guide(p.c.Vendor, TopicCreateUser)
	case errors.Is(err, ErrOnvifDisabled):
		return reasonOnvifDisabled, Guide(p.c.Vendor, TopicOnvifOff)
	case errors.Is(err, ErrSessionLimit):
		return reasonSessionLimit, ""
	case errors.Is(err, streamprobe.ErrNoMedia):
		return reasonNoMedia, Guide(p.c.Vendor, topic)
	case errors.Is(err, streamprobe.ErrNoVideo):
		return reasonNoVideo, ""
	}
	return reasonUnreachable, Guide(p.c.Vendor, topic)
}

// auth logs in: the camera's device information, under its lockout.
func (p *prober) auth(ctx context.Context) error {
	var info onvif.DeviceInfo
	err := p.s.lock.login(keyOf(p.c), func() error {
		var err error
		info, err = p.cl.DeviceInfo(ctx)
		return err
	})
	if err != nil {
		var locked *LockedError
		params := map[string]string{}
		if errors.As(err, &locked) {
			params["retry_after_s"] = strconv.Itoa(int(math.Ceil(locked.RetryAfter.Seconds())))
		}
		if errors.Is(err, ErrUnreachable) || errors.Is(err, ErrOnvifDisabled) {
			p.s.setHealth(p.c.ID, hubv1.CameraHealthState_CAMERA_HEALTH_STATE_DOWN, "unreachable")
		}
		reason, guide := p.failure(err, TopicOnvifOff)
		if serr := p.step(hubv1.ProbeCheck_PROBE_CHECK_AUTH, hubv1.ProbeState_PROBE_STATE_FAILED, reason, guide, params); serr != nil {
			return serr
		}
		return err
	}
	if v := clean(info.Manufacturer); v != "" {
		p.c.Vendor = v
	}
	p.c.Model, p.c.Firmware = clean(info.Model), clean(info.Firmware)
	p.c.Caps.Onvif = true
	if err := p.save(ctx); err != nil {
		return err
	}
	return p.step(hubv1.ProbeCheck_PROBE_CHECK_AUTH, hubv1.ProbeState_PROBE_STATE_OK, "", "",
		map[string]string{"method": p.cl.AuthMethod()})
}

// clock measures the camera's clock offset; over 2 s it raises the
// camera_clock alert and the camera is DEGRADED, under it the alert clears.
func (p *prober) clock(ctx context.Context) error {
	if err := p.cl.SyncClock(ctx); err != nil {
		reason, guide := p.failure(classify(err), TopicNTP)
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_CLOCK, hubv1.ProbeState_PROBE_STATE_FAILED, reason, guide, nil)
	}
	off := p.cl.ClockOffset()
	p.c.TimeOffsetMs = off.Milliseconds()
	skewed := off.Abs() > maxClockSkew
	at := p.s.d.Now().UnixMilli()
	alertID, err := uuid.NewV7()
	if err != nil {
		return err
	}
	if err := p.s.d.Catalog.WithTx(ctx, func(tx *sql.Tx) error {
		if err := saveObserved(ctx, tx, p.c); err != nil {
			return err
		}
		if skewed {
			return raiseAlert(ctx, tx, alertID.String(), alertCameraClock, p.c.ID, at)
		}
		return clearAlerts(ctx, tx, alertCameraClock, p.c.ID, at)
	}); err != nil {
		return err
	}
	params := map[string]string{"clock_skew_ms": strconv.FormatInt(p.c.TimeOffsetMs, 10)}
	if skewed {
		p.s.setHealth(p.c.ID, hubv1.CameraHealthState_CAMERA_HEALTH_STATE_DEGRADED, "clock_skew_ms="+strconv.FormatInt(p.c.TimeOffsetMs, 10))
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_CLOCK, hubv1.ProbeState_PROBE_STATE_WARNING, reasonClockSkew,
			Guide(p.c.Vendor, TopicNTP), params)
	}
	p.s.setHealth(p.c.ID, hubv1.CameraHealthState_CAMERA_HEALTH_STATE_OK, "")
	return p.step(hubv1.ProbeCheck_PROBE_CHECK_CLOCK, hubv1.ProbeState_PROBE_STATE_OK, "", "", params)
}

// analyze is the report of profile token's stream. The URI's host is
// replaced by the camera's, as the snapshot's is (onvif.Client.Rebase): a
// camera behind NAT or with a new IP names an address the hub cannot
// reach, and the login must go to no host the owner did not type.
func (p *prober) analyze(ctx context.Context, token string) (streamprobe.Report, error) {
	uri, err := p.cl.StreamURI(ctx, token)
	if err != nil {
		return streamprobe.Report{}, classify(err)
	}
	cleanURL, inURI, ok := splitRTSP(uri)
	if !ok {
		return streamprobe.Report{}, fmt.Errorf("%w: %w", ErrUnreachable, streamprobe.ErrBadURL)
	}
	cleanURL = rebaseRTSP(cleanURL, p.c.Host)
	cr := p.cr
	if cr.User == "" && cr.Pass == "" {
		cr.User, cr.Pass = inURI.User, inURI.Pass
	}
	if cr.Query == "" {
		cr.Query = inURI.Query
	}
	rep, err := p.s.analyze(ctx, keyOf(p.c), cleanURL, cr, p.s.d.AnalyzeFor)
	if errors.Is(err, streamprobe.ErrNoMedia) || errors.Is(err, streamprobe.ErrNoVideo) {
		return rep, fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	return rep, classify(err)
}

// rebaseRTSP is rawURL on host, with its own port (554 when it has none).
func rebaseRTSP(rawURL, host string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	port := u.Port()
	if port == "" {
		port = "554"
	}
	u.Host = net.JoinHostPort(host, port)
	return u.String()
}

// problems is the problems as a step's reason (the first, lower case) and
// params.
func problems(ps []streamprobe.Problem, rep streamprobe.Report) (string, map[string]string) {
	names := make([]string, len(ps))
	for i, pr := range ps {
		names[i] = strings.ToLower(string(pr))
	}
	params := map[string]string{"problems": strings.Join(names, ","), "codec": rep.Codec,
		"gop_frames": strconv.Itoa(rep.GOPFrames), "fps": strconv.FormatFloat(rep.FPS, 'f', -1, 64),
		"width": strconv.Itoa(rep.Width), "height": strconv.Itoa(rep.Height)}
	if len(names) == 0 {
		return "", params
	}
	return names[0], params
}

// streams analyses the main stream and the substream, then gives the
// streams step and the substream step.
func (p *prober) streams(ctx context.Context) error {
	profiles, err := p.cl.Profiles(ctx)
	if err == nil && len(profiles) == 0 {
		err = fmt.Errorf("%w: no media profile", ErrUnreachable)
	}
	if err != nil {
		reason, guide := p.failure(classify(err), TopicRTSPOff)
		if serr := p.step(hubv1.ProbeCheck_PROBE_CHECK_STREAMS, hubv1.ProbeState_PROBE_STATE_FAILED, reason, guide, nil); serr != nil {
			return serr
		}
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_SUBSTREAM, hubv1.ProbeState_PROBE_STATE_SKIPPED, reason, "", nil)
	}
	for i, pr := range profiles[:min(len(profiles), 2)] {
		p.token[[]string{profileMain, profileSub}[i]] = pr.Token
	}
	if _, ok := p.token[profileSub]; !ok {
		delete(p.c.Streams, profileSub) // the camera has no substream now
	}
	if _, err := p.cl.SnapshotURI(ctx, p.token[profileMain]); err == nil {
		p.c.Caps.Snapshot = true
	}
	mainRep, mainErr := p.analyze(ctx, p.token[profileMain])
	if mainErr == nil {
		p.c.Streams[profileMain] = streamFromReport(mainRep, p.token[profileMain])
	}
	var subRep streamprobe.Report
	var subErr error
	if tok, ok := p.token[profileSub]; ok {
		if subRep, subErr = p.analyze(ctx, tok); subErr == nil {
			p.c.Streams[profileSub] = streamFromReport(subRep, tok)
		}
	}
	if err := p.save(ctx); err != nil {
		return err
	}
	switch {
	case mainErr != nil:
		reason, guide := p.failure(mainErr, TopicRTSPOff)
		if err := p.step(hubv1.ProbeCheck_PROBE_CHECK_STREAMS, hubv1.ProbeState_PROBE_STATE_FAILED, reason, guide, nil); err != nil {
			return err
		}
	default:
		ws := streamprobe.MainStreamWarnings(mainRep)
		reason, params := problems(ws, mainRep)
		state := hubv1.ProbeState_PROBE_STATE_OK
		if len(ws) > 0 {
			state = hubv1.ProbeState_PROBE_STATE_WARNING
		}
		if err := p.step(hubv1.ProbeCheck_PROBE_CHECK_STREAMS, state, reason, "", params); err != nil {
			return err
		}
	}
	_, hasSub := p.token[profileSub]
	switch {
	case !hasSub:
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_SUBSTREAM, hubv1.ProbeState_PROBE_STATE_WARNING, reasonNoSubstream,
			Guide(p.c.Vendor, TopicSubstreamManual), nil)
	case subErr != nil:
		reason, guide := p.failure(subErr, TopicRTSPOff)
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_SUBSTREAM, hubv1.ProbeState_PROBE_STATE_FAILED, reason, guide, nil)
	}
	ok, ps := streamprobe.SubstreamVerdict(subRep)
	reason, params := problems(ps, subRep)
	if ok {
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_SUBSTREAM, hubv1.ProbeState_PROBE_STATE_OK, "", "", params)
	}
	// The app offers ApplyStreamProfile (FLW-08), or the guide.
	return p.step(hubv1.ProbeCheck_PROBE_CHECK_SUBSTREAM, hubv1.ProbeState_PROBE_STATE_WARNING, reason,
		Guide(p.c.Vendor, TopicSubstreamManual), params)
}

// events checks that the camera has an events service with PullPoint.
// F1-04 subscribes for real.
func (p *prober) events(ctx context.Context) error {
	svc, err := p.cl.Services(ctx)
	var state hubv1.ProbeState
	var reason string
	switch {
	case err != nil:
		state, reason = hubv1.ProbeState_PROBE_STATE_FAILED, reasonUnreachable
	case svc.Events == "":
		state, reason = hubv1.ProbeState_PROBE_STATE_WARNING, reasonNoEvents
	case !svc.PullPoint:
		state, reason = hubv1.ProbeState_PROBE_STATE_WARNING, reasonNoPullPoint
	default:
		state = hubv1.ProbeState_PROBE_STATE_OK
		p.c.Caps.Events = true
	}
	if err := p.save(ctx); err != nil {
		return err
	}
	return p.step(hubv1.ProbeCheck_PROBE_CHECK_EVENTS, state, reason, "", nil)
}

// axesParams are a's axes as "pan,tilt,zoom".
func axesParams(a Axes) string {
	var out []string
	for _, x := range []struct {
		on   bool
		name string
	}{{a.Pan, "pan"}, {a.Tilt, "tilt"}, {a.Zoom, "zoom"}} {
		if x.on {
			out = append(out, x.name)
		}
	}
	return strings.Join(out, ",")
}

// ptz probes the PTZ head of the main profile; the capabilities list only
// the axes a move confirmed (FLW-09).
func (p *prober) ptz(ctx context.Context, allowMotion bool) error {
	token := p.token[profileMain]
	if token == "" {
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_PTZ, hubv1.ProbeState_PROBE_STATE_SKIPPED, reasonNoPTZ, "", nil)
	}
	caps, err := ProbePTZ(ctx, p.cl, token, allowMotion)
	if err != nil {
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_PTZ, hubv1.ProbeState_PROBE_STATE_FAILED, reasonUnreachable, "", nil)
	}
	conf := caps.Confirmed
	p.c.Caps.Ptz = &hubv1.PtzCapabilities{Pan: conf.Pan, Tilt: conf.Tilt, Zoom: conf.Zoom, Presets: conf.any() && caps.MaxPresets > 0}
	if err := p.save(ctx); err != nil {
		return err
	}
	p.s.forgetHead(p.c.ID) // after the save: a head loaded since has the new caps
	params := map[string]string{"announced": axesParams(caps.Announced), "confirmed": axesParams(conf)}
	switch {
	case !caps.Announced.any():
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_PTZ, hubv1.ProbeState_PROBE_STATE_OK, reasonNoPTZ, "", params)
	case caps.NeedsPermission:
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_PTZ, hubv1.ProbeState_PROBE_STATE_SKIPPED, reasonNeedsMotion, "", params)
	case caps.Announced != conf:
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_PTZ, hubv1.ProbeState_PROBE_STATE_WARNING, reasonPTZUnconfirmed, "", params)
	}
	return p.step(hubv1.ProbeCheck_PROBE_CHECK_PTZ, hubv1.ProbeState_PROBE_STATE_OK, "", "", params)
}

// security gives the security warnings, compared locally (Warnings).
func (p *prober) security(_ context.Context) error {
	var warned, unchecked []string
	for _, w := range Warnings(p.c.Vendor, p.cr.User, p.cr.Pass) {
		name := strings.ToLower(strings.TrimPrefix(w.GetKind().String(), "SECURITY_WARNING_KIND_"))
		if w.GetChecked() {
			warned = append(warned, name)
		} else {
			unchecked = append(unchecked, name)
		}
	}
	params := map[string]string{"warnings": strings.Join(warned, ","), "not_checked": strings.Join(unchecked, ",")}
	if len(warned) > 0 {
		return p.step(hubv1.ProbeCheck_PROBE_CHECK_SECURITY, hubv1.ProbeState_PROBE_STATE_WARNING, reasonSecurityWarning,
			Guide(p.c.Vendor, TopicCreateUser), params)
	}
	return p.step(hubv1.ProbeCheck_PROBE_CHECK_SECURITY, hubv1.ProbeState_PROBE_STATE_OK, "", "", params)
}

// rtspOnly probes a camera added by an RTSP URL: its stream is its login;
// the ONVIF checks are skipped.
func (p *prober) rtspOnly(ctx context.Context) error {
	var rep streamprobe.Report
	err := p.s.lock.login(keyOf(p.c), func() error {
		var err error
		rep, err = p.s.analyze(ctx, keyOf(p.c), p.c.RTSPURL, p.cr, p.s.d.AnalyzeFor)
		return err
	})
	noStream := errors.Is(err, streamprobe.ErrNoMedia) || errors.Is(err, streamprobe.ErrNoVideo)
	if err != nil && !noStream {
		// The login was refused, or nothing answered.
		if !errors.Is(err, ErrAuth) {
			p.s.setHealth(p.c.ID, hubv1.CameraHealthState_CAMERA_HEALTH_STATE_DOWN, "unreachable")
		}
		reason, guide := p.failure(err, TopicRTSPOff)
		if serr := p.step(hubv1.ProbeCheck_PROBE_CHECK_AUTH, hubv1.ProbeState_PROBE_STATE_FAILED, reason, guide, nil); serr != nil {
			return serr
		}
		return err
	}
	if err := p.step(hubv1.ProbeCheck_PROBE_CHECK_AUTH, hubv1.ProbeState_PROBE_STATE_OK, "", "", nil); err != nil {
		return err
	}
	p.s.setHealth(p.c.ID, hubv1.CameraHealthState_CAMERA_HEALTH_STATE_OK, "")
	if err := p.step(hubv1.ProbeCheck_PROBE_CHECK_CLOCK, hubv1.ProbeState_PROBE_STATE_SKIPPED, reasonNoOnvif, "", nil); err != nil {
		return err
	}
	if noStream {
		reason, guide := p.failure(err, TopicRTSPOff)
		if err := p.step(hubv1.ProbeCheck_PROBE_CHECK_STREAMS, hubv1.ProbeState_PROBE_STATE_FAILED, reason, guide, nil); err != nil {
			return err
		}
	} else {
		p.c.Streams[profileMain] = streamFromReport(rep, "")
		if err := p.save(ctx); err != nil {
			return err
		}
		ws := streamprobe.MainStreamWarnings(rep)
		reason, params := problems(ws, rep)
		state := hubv1.ProbeState_PROBE_STATE_OK
		if len(ws) > 0 {
			state = hubv1.ProbeState_PROBE_STATE_WARNING
		}
		if err := p.step(hubv1.ProbeCheck_PROBE_CHECK_STREAMS, state, reason, "", params); err != nil {
			return err
		}
	}
	for _, check := range []hubv1.ProbeCheck{hubv1.ProbeCheck_PROBE_CHECK_SUBSTREAM, hubv1.ProbeCheck_PROBE_CHECK_EVENTS,
		hubv1.ProbeCheck_PROBE_CHECK_PTZ} {
		if err := p.step(check, hubv1.ProbeState_PROBE_STATE_SKIPPED, reasonNoOnvif, "", nil); err != nil {
			return err
		}
	}
	return p.security(ctx)
}

// The T22 substream profile: H.264 Main, about 640×360, 12 fps, an IDR
// every second (GOP 12), about 512 kbps, no B-frames.
const (
	t22W, t22H    = 640, 360
	t22FPS        = 12
	t22BitrateKbs = 512
)

// ProposeSubstream is the T22 profile within the camera's options o, from
// the substream's encoder cur: the resolution nearest to 640×360, 12 fps
// and a GOP of the same frames (each clamped to o's range), about 512 kbps,
// and the Main profile (else Baseline, else the camera's first).
func ProposeSubstream(cur onvif.Encoder, o onvif.EncoderOptions) onvif.Encoder {
	e := cur
	e.Codec = "H264"
	clamp := func(v, lo, hi int) int {
		if lo == 0 && hi == 0 {
			return v
		}
		return min(max(v, lo), hi)
	}
	if len(o.Resolutions) > 0 {
		best := o.Resolutions[0]
		dist := func(r onvif.Resolution) int {
			return abs(r.W*r.H-t22W*t22H)*4 + abs(r.W-t22W) // area first, then width
		}
		for _, r := range o.Resolutions[1:] {
			if dist(r) < dist(best) {
				best = r
			}
		}
		e.W, e.H = best.W, best.H
	}
	e.FPS = clamp(t22FPS, o.FPSMin, o.FPSMax)
	e.GovLength = clamp(e.FPS, o.GovMin, o.GovMax)
	e.BitrateKbps = clamp(t22BitrateKbs, o.BitrateMin, o.BitrateMax)
	e.EncodingInterval = 1
	switch {
	case len(o.Profiles) == 0 || slices.Contains(o.Profiles, "Main"):
		e.Profile = "Main"
	case slices.Contains(o.Profiles, "Baseline"):
		e.Profile = "Baseline"
	default:
		e.Profile = o.Profiles[0]
	}
	return e
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// ApplyStreamProfile sets the T22 substream profile on camera id, only with
// consent (FLW-08), then analyses the substream again and stores what it
// found, at revision expected. A camera that refuses the change gives a
// *ProfileLockedError with the vendor guide.
func (s *Service) ApplyStreamProfile(ctx context.Context, actor, id string, consent bool, expected uint64) (*hubv1.StreamInfo, uint64, error) {
	if !consent {
		return nil, 0, invalid("consent: bool.const")
	}
	defer s.hold(id)()
	if cur, err := s.d.Config.Revision(ctx); err != nil {
		return nil, 0, err
	} else if cur != expected {
		return nil, 0, config.ErrConflict // nothing is sent to the camera
	}
	c, cr, err := s.load(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	if c.Source != sourceONVIF {
		return nil, 0, ErrNoOnvif
	}
	p := &prober{s: s, c: c, cr: cr, cl: s.client(c, cr), token: map[string]string{}}
	var sub onvif.Profile
	if err := s.lock.login(keyOf(c), func() error {
		profiles, err := p.cl.Profiles(ctx)
		if err != nil {
			return err
		}
		if len(profiles) < 2 {
			return ErrNoSubstream
		}
		sub = profiles[1]
		return nil
	}); err != nil {
		return nil, 0, err
	}
	locked := &ProfileLockedError{GuideID: Guide(c.Vendor, TopicSubstreamManual)}
	opts, err := p.cl.EncoderOptions(ctx, sub.Encoder.Token)
	if errors.Is(err, onvif.ErrFault) {
		return nil, 0, locked
	}
	if err != nil {
		return nil, 0, classify(err)
	}
	want := ProposeSubstream(sub.Encoder, opts)
	if err := p.cl.SetEncoder(ctx, want); errors.Is(err, onvif.ErrFault) {
		return nil, 0, locked
	} else if err != nil {
		return nil, 0, classify(err)
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "substream profile applied", slog.String("camera_id", id))
	rep, err := p.analyze(ctx, sub.Token)
	if err != nil {
		return nil, 0, err
	}
	st := streamFromReport(rep, sub.Token)
	info := st.info(profileSub)
	rev, err := s.d.Config.Apply(ctx, actor, expected, "camera.stream_profile", id, func(tx *sql.Tx) (proto.Message, error) {
		if _, err := loadCamera(ctx, tx, id); err != nil {
			return nil, err
		}
		return info, putStreams(ctx, tx, id, map[string]stream{profileSub: st})
	})
	if err != nil {
		return nil, 0, err
	}
	s.streamsChanged()
	return info, rev, nil
}
