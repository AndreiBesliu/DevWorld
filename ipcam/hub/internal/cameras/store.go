package cameras

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"google.golang.org/protobuf/proto"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/streamprobe"
)

// The cameras' sources, as the catalog stores them.
const (
	sourceONVIF   = "onvif"
	sourceRTSPURL = "rtsp_url"
)

// The streams' profiles, as the catalog stores them.
const (
	profileMain = "main"
	profileSub  = "sub"
)

// secretKind is the kind of the cameras' rows of the secrets table.
const secretKind = "camera"

// camera is a camera as the catalog holds it. It never holds a password:
// the credentials are the sealed row secretID of the secrets table.
type camera struct {
	ID, Name, Vendor, Model, Firmware, Host string
	OnvifPort                               int
	Source                                  string
	// RTSPURL is, for a camera added by an RTSP URL, that URL without its
	// user info (the rtsp_path column); "" for an ONVIF camera, whose
	// stream URIs are asked of it each time.
	RTSPURL      string
	TimeOffsetMs int64
	Caps         *hubv1.CameraCapabilities
	SecretID     string // "" for a camera without credentials
	CreatedMs    int64
	Streams      map[string]stream // by profileMain and profileSub
}

// stream is what the analysis of a camera's stream found, and the ONVIF
// profile token it came from.
type stream struct {
	Codec              string
	Width, Height      int
	FPS                float64
	GOP, BitrateKbps   int
	BFrames, Smart     bool
	Token              string
	keyframes          bool // from a report: a key frame was seen; never stored
}

// streamFromReport is r as a stream of the profile token.
func streamFromReport(r streamprobe.Report, token string) stream {
	return stream{Codec: r.Codec, Width: r.Width, Height: r.Height, FPS: r.FPS, GOP: r.GOPFrames, BitrateKbps: r.BitrateKbps,
		BFrames: r.BFrames, Smart: r.VariableGOP, Token: token, keyframes: r.Keyframes > 0}
}

// report is s as a report for the verdicts: a stored stream had key frames
// when it has a GOP.
func (s stream) report() streamprobe.Report {
	kf := 0
	if s.keyframes || s.GOP > 0 {
		kf = 1
	}
	return streamprobe.Report{Codec: s.Codec, Width: s.Width, Height: s.Height, FPS: s.FPS, GOPFrames: s.GOP,
		BitrateKbps: s.BitrateKbps, BFrames: s.BFrames, VariableGOP: s.Smart, Keyframes: kf}
}

// info is s as the contract's StreamInfo of profile.
func (s stream) info(profile string) *hubv1.StreamInfo {
	p := hubv1.StreamProfile_STREAM_PROFILE_MAIN
	if profile == profileSub {
		p = hubv1.StreamProfile_STREAM_PROFILE_SUB
	}
	ok, _ := streamprobe.SubstreamVerdict(s.report())
	return &hubv1.StreamInfo{Profile: p, Codec: strings.ToLower(s.Codec), Width: clampU32(s.Width), Height: clampU32(s.Height), Fps: s.FPS,
		GopFrames: clampU32(s.GOP), BFrames: s.BFrames, BitrateKbps: clampU32(s.BitrateKbps), SmartCodec: s.Smart, SubstreamOk: ok}
}

// clampU32 is v within uint32.
func clampU32(v int) uint32 {
	return uint32(min(max(int64(v), 0), math.MaxUint32)) //nolint:gosec // G115: clamped
}

// scanner is a *sql.Row or *sql.Rows.
type scanner interface{ Scan(dest ...any) error }

// cameraColumns are the columns that scanCamera reads, in its order.
const cameraColumns = "id, name, vendor, model, firmware, host, onvif_port, source, rtsp_path, time_offset_ms, caps, coalesce(secret_id, ''), created_ms"

func scanCamera(r scanner) (camera, error) {
	var c camera
	var caps []byte
	if err := r.Scan(&c.ID, &c.Name, &c.Vendor, &c.Model, &c.Firmware, &c.Host, &c.OnvifPort, &c.Source, &c.RTSPURL,
		&c.TimeOffsetMs, &caps, &c.SecretID, &c.CreatedMs); err != nil {
		return camera{}, err
	}
	c.Caps = &hubv1.CameraCapabilities{}
	if err := proto.Unmarshal(caps, c.Caps); err != nil {
		return camera{}, fmt.Errorf("cameras: decode the capabilities of %s: %w", c.ID, err)
	}
	return c, nil
}

// loadCamera reads camera id with its streams; ErrNotFound when there is
// none.
func loadCamera(ctx context.Context, tx *sql.Tx, id string) (camera, error) {
	c, err := scanCamera(tx.QueryRowContext(ctx, "SELECT "+cameraColumns+" FROM cameras WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return camera{}, ErrNotFound
	}
	if err != nil {
		return camera{}, fmt.Errorf("cameras: read a camera: %w", err)
	}
	if c.Streams, err = loadStreams(ctx, tx, id); err != nil {
		return camera{}, err
	}
	return c, nil
}

// listCameras reads every camera, oldest first, with its streams.
func listCameras(ctx context.Context, tx *sql.Tx) ([]camera, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+cameraColumns+" FROM cameras ORDER BY created_ms, id")
	if err != nil {
		return nil, fmt.Errorf("cameras: list the cameras: %w", err)
	}
	var out []camera
	for rows.Next() {
		c, err := scanCamera(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Streams, err = loadStreams(ctx, tx, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func loadStreams(ctx context.Context, tx *sql.Tx, id string) (map[string]stream, error) {
	rows, err := tx.QueryContext(ctx, `SELECT profile, codec, width, height, fps, gop, bitrate_kbps, b_frames, smart_codec, onvif_token
		FROM camera_streams WHERE camera_id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("cameras: read the streams: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]stream{}
	for rows.Next() {
		var p string
		var s stream
		if err := rows.Scan(&p, &s.Codec, &s.Width, &s.Height, &s.FPS, &s.GOP, &s.BitrateKbps, &s.BFrames, &s.Smart, &s.Token); err != nil {
			return nil, err
		}
		out[p] = s
	}
	return out, rows.Err()
}

// insertCamera writes the new camera c, its streams and its sealed
// credentials (when sealed is not nil) as secret row c.SecretID.
func insertCamera(ctx context.Context, tx *sql.Tx, c camera, sealed []byte, sealer string) error {
	if c.SecretID != "" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO secrets (id, kind, sealed_blob, sealer) VALUES (?, ?, ?, ?)",
			c.SecretID, secretKind, sealed, sealer); err != nil {
			return fmt.Errorf("cameras: store the credentials: %w", err)
		}
	}
	caps, err := proto.MarshalOptions{Deterministic: true}.Marshal(c.Caps)
	if err != nil {
		return err
	}
	var secret any
	if c.SecretID != "" {
		secret = c.SecretID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO cameras (id, name, vendor, model, firmware, host, onvif_port, source, rtsp_path,
		time_offset_ms, caps, secret_id, created_ms) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Name, c.Vendor, c.Model, c.Firmware, c.Host, c.OnvifPort, c.Source, c.RTSPURL, c.TimeOffsetMs, nonNil(caps), secret, c.CreatedMs); err != nil {
		return fmt.Errorf("cameras: store the camera: %w", err)
	}
	return putStreams(ctx, tx, c.ID, c.Streams)
}

// saveObserved writes what a probe learned of c: its vendor, model,
// firmware, clock offset, capabilities and streams. A camera removed
// meanwhile stays removed.
func saveObserved(ctx context.Context, tx *sql.Tx, c camera) error {
	caps, err := proto.MarshalOptions{Deterministic: true}.Marshal(c.Caps)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE cameras SET vendor = ?, model = ?, firmware = ?, time_offset_ms = ?, caps = ? WHERE id = ?",
		c.Vendor, c.Model, c.Firmware, c.TimeOffsetMs, nonNil(caps), c.ID)
	if err != nil {
		return fmt.Errorf("cameras: update the camera: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return ErrNotFound
	}
	for _, p := range []string{profileMain, profileSub} {
		if _, ok := c.Streams[p]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM camera_streams WHERE camera_id = ? AND profile = ?", c.ID, p); err != nil {
			return fmt.Errorf("cameras: delete a stream: %w", err)
		}
	}
	return putStreams(ctx, tx, c.ID, c.Streams)
}

// putStreams writes the camera's streams.
func putStreams(ctx context.Context, tx *sql.Tx, id string, streams map[string]stream) error {
	for p, s := range streams {
		if _, err := tx.ExecContext(ctx, `INSERT INTO camera_streams (camera_id, profile, codec, width, height, fps, gop, bitrate_kbps,
			b_frames, smart_codec, onvif_token) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (camera_id, profile) DO UPDATE SET codec = excluded.codec, width = excluded.width, height = excluded.height,
			fps = excluded.fps, gop = excluded.gop, bitrate_kbps = excluded.bitrate_kbps, b_frames = excluded.b_frames,
			smart_codec = excluded.smart_codec, onvif_token = excluded.onvif_token`,
			id, p, s.Codec, s.Width, s.Height, s.FPS, s.GOP, s.BitrateKbps, s.BFrames, s.Smart, s.Token); err != nil {
			return fmt.Errorf("cameras: store a stream: %w", err)
		}
	}
	return nil
}

// deleteCamera deletes camera id, its streams and its secret row.
func deleteCamera(ctx context.Context, tx *sql.Tx, c camera) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM camera_streams WHERE camera_id = ?", c.ID); err != nil {
		return fmt.Errorf("cameras: delete the streams: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM cameras WHERE id = ?", c.ID); err != nil {
		return fmt.Errorf("cameras: delete the camera: %w", err)
	}
	if c.SecretID != "" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM secrets WHERE id = ?", c.SecretID); err != nil {
			return fmt.Errorf("cameras: delete the credentials: %w", err)
		}
	}
	return nil
}

// putSecret writes the sealed credentials of row id.
func putSecret(ctx context.Context, tx *sql.Tx, id string, sealed []byte, sealer string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO secrets (id, kind, sealed_blob, sealer) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET sealed_blob = excluded.sealed_blob, sealer = excluded.sealer`,
		id, secretKind, sealed, sealer); err != nil {
		return fmt.Errorf("cameras: store the credentials: %w", err)
	}
	return nil
}

// readSecret reads the sealed credentials of row id.
func readSecret(ctx context.Context, tx *sql.Tx, id string) ([]byte, error) {
	var blob []byte
	if err := tx.QueryRowContext(ctx, "SELECT sealed_blob FROM secrets WHERE id = ?", id).Scan(&blob); err != nil {
		return nil, fmt.Errorf("cameras: read the credentials: %w", err)
	}
	return blob, nil
}

// creds are a camera's login. They are never logged, printed or stored
// unsealed.
type creds struct {
	User string `json:"u"`
	Pass string `json:"p"`
	// Query is the RTSP URL's credential query keys, encoded, for a camera
	// that takes its login there.
	Query string `json:"q,omitempty"`
}

// String hides the password.
func (c creds) String() string { return "creds([redacted])" }

// empty reports whether c holds no login.
func (c creds) empty() bool { return c.User == "" && c.Pass == "" && c.Query == "" }

// marshal is c as the plaintext that Seal seals; it never goes elsewhere.
func (c creds) marshal() ([]byte, error) { return json.Marshal(c) } //nolint:gosec // G117: sealed at once (seal)

func unmarshalCreds(b []byte) (creds, error) {
	var c creds
	if err := json.Unmarshal(b, &c); err != nil {
		return creds{}, errors.New("cameras: the credentials do not decode")
	}
	return c, nil
}

// raiseAlert opens an alert of kind for camera id, unless one is open.
func raiseAlert(ctx context.Context, tx *sql.Tx, alertID, kind, id string, atMs int64) error {
	var open int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM alerts WHERE kind = ? AND camera_id = ? AND cleared_ms IS NULL", kind, id).
		Scan(&open); err != nil {
		return err
	}
	if open > 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO alerts (id, kind, camera_id, raised_ms) VALUES (?, ?, ?, ?)", alertID, kind, id, atMs)
	return err
}

// clearAlerts clears camera id's open alerts of kind, or of every kind
// when kind is "".
func clearAlerts(ctx context.Context, tx *sql.Tx, kind, id string, atMs int64) error {
	_, err := tx.ExecContext(ctx, "UPDATE alerts SET cleared_ms = ? WHERE camera_id = ? AND (? = '' OR kind = ?) AND cleared_ms IS NULL",
		atMs, id, kind, kind)
	return err
}

// nonNil is b, or an empty slice for nil: the BLOB columns are NOT NULL.
func nonNil(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}
