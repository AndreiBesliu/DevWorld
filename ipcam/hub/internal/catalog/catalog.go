// Package catalog is the hub's SQLite catalog (§4.6), the part built so far:
// the recorded segments and the gaps between them (ruling G07), the reason
// of each lost tail that a .part's repair will write (T40), and the
// placements of segments on destinations with their upload sessions (P03),
// and from Phase 1 the hub's settings, their revisions, the audit log and
// the alerts.
// The files under rec/ are the source of truth (§4.1 (5)); ReconcileFiles
// makes the rows match them.
//
// It uses modernc.org/sqlite (pure Go) with journal_mode=WAL and
// synchronous=FULL on every connection, so a committed row survives a power
// cut, and forward-only migrations. Segment ids are UUIDv7 and times are in
// UTC milliseconds.
package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // the database/sql driver "sqlite"
)

// GapReason is why a stream has no recording for a while (§4.5).
type GapReason string

// The gap reasons. The gaps table's CHECK (migration 9) lists the same.
const (
	GapRestart       GapReason = "restart"        // a crash or a cut: the lost tail until recording resumed
	GapHubStopped    GapReason = "hub_stopped"    // the hub was stopped
	GapDiskFull      GapReason = "disk_full"      // §13.8
	GapCard          GapReason = "card"           // the SD card failed (T40)
	GapCameraOffline GapReason = "camera_offline" // the camera sent nothing
	// GapDeleted is recorded time whose segments retention or the cleanup
	// deleted (X1, migration 9).
	GapDeleted GapReason = "deleted"
)

func (r GapReason) valid() bool {
	switch r {
	case GapRestart, GapHubStopped, GapDiskFull, GapCard, GapCameraOffline, GapDeleted:
		return true
	}
	return false
}

// The states of a segment.
const (
	StateWriting  = "writing"
	StateComplete = "complete"
	StateLost     = "lost" // its file is gone
	// StateEvicted is a segment that retention or the cleanup deletes: its
	// file goes next, then its row (F1-04).
	StateEvicted = "evicted"
)

// Segment is a recorded segment. Path is relative to rec/, with "/".
type Segment struct {
	ID, Cam, Profile, Path string
	StartMs, EndMs, Bytes  int64
	Encrypted              bool
	State                  string // writing|complete|lost
	VerifiedAtMs           *int64 // when the background verification passed it
	// HasEvent: the segment overlaps a motion event with its pre-roll and
	// post-roll. MotionFallback: it was recorded while a motion camera's
	// events were lost or missing (FLW-16).
	HasEvent, MotionFallback bool
	// InRing: it was recorded while its camera was in motion mode, so the
	// motion ring may delete it (HUB-25); a segment recorded in continuous
	// mode keeps the continuous retention after a switch to motion.
	InRing bool
}

// Gap is a time without recording of one stream. EndMs is 0 while it is open.
type Gap struct {
	Cam, Profile   string
	StartMs, EndMs int64
	Reason         GapReason
}

// FileFact is what a segment file on disk says about itself. StartMs and
// EndMs may be 0 when only the size was read: they are needed for a file
// that has no row, or whose size changed.
type FileFact struct {
	Cam, Profile, Path    string
	StartMs, EndMs, Bytes int64
	Encrypted             bool
}

// ReconcileDiff lists, by path, where the rows and the files disagree: a
// file without a row (Added), a row whose file says something else
// (Updated), and a row whose file is gone (Lost).
type ReconcileDiff struct {
	Added, Updated, Lost []string
}

// Count is the number of disagreements.
func (d ReconcileDiff) Count() int { return len(d.Added) + len(d.Updated) + len(d.Lost) }

// Options are a catalog's settings, which OpenWith takes.
type Options struct {
	// OnSegmentComplete, when set, runs inside the transaction that makes a
	// segment row complete, or changes the bytes of a complete one:
	// PutSegment's, and ReconcileFiles' for each such row. It gets the row
	// as stored, with its id, and its error rolls the transaction back, the
	// row with it. ipcam-hub enqueues the row's placements there (S3, P03),
	// so the recorder's hook, its C1-R9 rewrite, its live repair and the
	// startup reconcile all enqueue in the row's transaction, and the
	// catalog imports no outbox.
	OnSegmentComplete func(ctx context.Context, tx *sql.Tx, s Segment) error
}

// DB is an open catalog.
type DB struct {
	sql  *sql.DB
	opts Options
}

// migrations are applied in order, each once; PRAGMA user_version counts
// those applied. They only ever go forward.
var migrations = []string{
	`CREATE TABLE segments (
		id             TEXT PRIMARY KEY,
		camera_id      TEXT NOT NULL,
		profile        TEXT NOT NULL,
		local_path     TEXT NOT NULL UNIQUE,
		start_ms       INTEGER NOT NULL,
		end_ms         INTEGER NOT NULL,
		bytes          INTEGER NOT NULL,
		encrypted      INTEGER NOT NULL,
		local_state    TEXT NOT NULL CHECK (local_state IN ('writing', 'complete', 'lost')),
		verified_at_ms INTEGER
	);
	CREATE INDEX segments_stream ON segments (camera_id, profile, start_ms);
	CREATE TABLE gaps (
		id        INTEGER PRIMARY KEY,
		camera_id TEXT NOT NULL,
		profile   TEXT NOT NULL,
		start_ms  INTEGER NOT NULL,
		end_ms    INTEGER NOT NULL,
		reason    TEXT NOT NULL
	);
	CREATE INDEX gaps_stream ON gaps (camera_id, profile, start_ms);`,
	// 2: SQLite checks the gap reason itself. A table's constraints cannot be
	// altered, so gaps is rebuilt with its rows.
	`CREATE TABLE gaps_v2 (
		id        INTEGER PRIMARY KEY,
		camera_id TEXT NOT NULL,
		profile   TEXT NOT NULL,
		start_ms  INTEGER NOT NULL,
		end_ms    INTEGER NOT NULL,
		reason    TEXT NOT NULL CHECK (reason IN ('restart', 'hub_stopped', 'disk_full', 'card', 'camera_offline'))
	);
	INSERT INTO gaps_v2 (id, camera_id, profile, start_ms, end_ms, reason)
		SELECT id, camera_id, profile, start_ms, end_ms, reason FROM gaps;
	DROP TABLE gaps;
	ALTER TABLE gaps_v2 RENAME TO gaps;
	CREATE INDEX gaps_stream ON gaps (camera_id, profile, start_ms);`,
	// 3: the reason of the tail gap of a .part that MediaMTX could not write
	// (T40), until the file's repair writes that gap.
	`CREATE TABLE tail_reasons (
		local_path TEXT PRIMARY KEY,
		reason     TEXT NOT NULL CHECK (reason IN ('restart', 'hub_stopped', 'disk_full', 'card', 'camera_offline'))
	);`,
	// c2's upload tables, after c1's migrations (§4.6 L552, L557; P03): the
	// placements of segments on destinations, their upload sessions, the
	// sealed secrets and the destinations' remote folder IDs. A catalog that
	// holds them is refused by a hub without this migration.
	`CREATE TABLE placements (
		id TEXT PRIMARY KEY,
		object_kind TEXT NOT NULL CHECK (object_kind IN ('segment')),
		object_id TEXT NOT NULL, destination_id TEXT NOT NULL,
		class TEXT NOT NULL CHECK (class IN ('EVENT_CLIP','THUMBNAIL','CONTINUOUS','EXPORT')),
		rule_ids TEXT NOT NULL DEFAULT '', encrypt INTEGER NOT NULL, retain_until_ms INTEGER NOT NULL DEFAULT 0,
		state TEXT NOT NULL CHECK (state IN ('pending','uploading','verified','failed','deleted')),
		remote_ref TEXT NOT NULL DEFAULT '', remote_hash TEXT NOT NULL DEFAULT '',
		bytes INTEGER NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, next_attempt_at_ms INTEGER NOT NULL DEFAULT 0,
		UNIQUE (object_id, destination_id));
	CREATE INDEX placements_queue ON placements (state, next_attempt_at_ms);
	CREATE TABLE upload_sessions (placement_id TEXT PRIMARY KEY REFERENCES placements(id), state_json BLOB NOT NULL, offset INTEGER NOT NULL);
	CREATE TABLE secrets (id TEXT PRIMARY KEY, kind TEXT NOT NULL CHECK (kind IN ('camera','oauth','s3','webdav','sftp','smb')), sealed_blob BLOB NOT NULL, sealer TEXT NOT NULL);
	CREATE TABLE remote_folders (destination_id TEXT NOT NULL, path TEXT NOT NULL, remote_id TEXT NOT NULL, PRIMARY KEY (destination_id, path));`,
	// 5: Phase 1's hub state (§4.6): the settings, their revisions, the
	// hash-chained audit log (HUB-21, T13) and the alerts.
	`CREATE TABLE settings (key TEXT PRIMARY KEY, value BLOB NOT NULL);
	CREATE TABLE config_revisions (revision INTEGER PRIMARY KEY, at_ms INTEGER NOT NULL, actor TEXT NOT NULL, diff BLOB NOT NULL);
	CREATE TABLE audit_log (
		seq       INTEGER PRIMARY KEY,
		ts_ms     INTEGER NOT NULL,
		device_id TEXT NOT NULL,
		action    TEXT NOT NULL,
		target    TEXT NOT NULL,
		details   BLOB NOT NULL,
		prev_hash BLOB NOT NULL CHECK (length(prev_hash) = 32),
		hash      BLOB NOT NULL CHECK (length(hash) = 32)
	);
	CREATE TABLE alerts (
		id         TEXT PRIMARY KEY,
		kind       TEXT NOT NULL,
		camera_id  TEXT,
		raised_ms  INTEGER NOT NULL,
		cleared_ms INTEGER,
		acked_ms   INTEGER
	);`,
	// 6: the cameras (F1-02, §4.6) and what the analysis found of their
	// streams. A camera's password is a sealed row of secrets; a camera
	// without credentials has no secret_id. rtsp_path never holds user info.
	// The catalog does not turn on SQLite's foreign keys: the cameras code
	// deletes a camera's streams and secret with it, in one transaction.
	`CREATE TABLE cameras (
		id                TEXT PRIMARY KEY,
		name              TEXT NOT NULL,
		vendor            TEXT NOT NULL DEFAULT '',
		model             TEXT NOT NULL DEFAULT '',
		firmware          TEXT NOT NULL DEFAULT '',
		host              TEXT NOT NULL,
		onvif_port        INTEGER NOT NULL DEFAULT 0,
		source            TEXT NOT NULL CHECK (source IN ('onvif', 'rtsp_url')),
		rtsp_path         TEXT NOT NULL DEFAULT '',
		mode              TEXT NOT NULL DEFAULT 'continuous' CHECK (mode IN ('continuous', 'events', 'off')),
		recording_enabled INTEGER NOT NULL DEFAULT 1,
		audio_enabled     INTEGER NOT NULL DEFAULT 0,
		min_power_loss    INTEGER NOT NULL DEFAULT 1,
		time_offset_ms    INTEGER NOT NULL DEFAULT 0,
		caps              BLOB NOT NULL DEFAULT x'',
		secret_id         TEXT REFERENCES secrets(id),
		created_ms        INTEGER NOT NULL
	);
	CREATE TABLE camera_streams (
		camera_id    TEXT NOT NULL REFERENCES cameras(id),
		profile      TEXT NOT NULL CHECK (profile IN ('main', 'sub')),
		codec        TEXT NOT NULL DEFAULT '',
		width        INTEGER NOT NULL DEFAULT 0,
		height       INTEGER NOT NULL DEFAULT 0,
		fps          REAL NOT NULL DEFAULT 0,
		gop          INTEGER NOT NULL DEFAULT 0,
		bitrate_kbps INTEGER NOT NULL DEFAULT 0,
		b_frames     INTEGER NOT NULL DEFAULT 0,
		smart_codec  INTEGER NOT NULL DEFAULT 0,
		onvif_token  TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (camera_id, profile)
	);`,
	// 7: the hub's trust list (F1-03, §10.5, §11.3): the devices whose key
	// (DK, ECDSA P-256 SPKI) may open a session. In the MVP there is one
	// grant, the owner's (O8.8); pinned_via says how the device pinned HIK.
	`CREATE TABLE trusted_devices (
		device_id   TEXT PRIMARY KEY,
		dk_spki     BLOB NOT NULL UNIQUE,
		name        TEXT NOT NULL,
		role        TEXT NOT NULL CHECK (role IN ('owner')),
		pinned_via  TEXT NOT NULL CHECK (pinned_via IN ('qr', 'ticket_file')),
		added_at_ms INTEGER NOT NULL
	);`,
	// 8: recording (F1-04, §4.5, §4.6, §8.4). segments gains the index the
	// hook writes (codec, SHA-256, part_index: packed varint deltas of each
	// part's offset, duration and keyframe flag), the motion marks, and the
	// state 'evicted' (deleted by retention or cleanup); a table's
	// constraints cannot be altered, so it is rebuilt with its rows. events
	// holds the cameras' motion events. Each camera has its pre-roll and
	// post-roll (T22).
	`CREATE TABLE segments_v8 (
		id              TEXT PRIMARY KEY,
		camera_id       TEXT NOT NULL,
		profile         TEXT NOT NULL,
		local_path      TEXT NOT NULL UNIQUE,
		start_ms        INTEGER NOT NULL,
		end_ms          INTEGER NOT NULL,
		bytes           INTEGER NOT NULL,
		encrypted       INTEGER NOT NULL,
		local_state     TEXT NOT NULL CHECK (local_state IN ('writing', 'complete', 'lost', 'evicted')),
		verified_at_ms  INTEGER,
		codec           TEXT NOT NULL DEFAULT '',
		sha256          BLOB,
		has_event       INTEGER NOT NULL DEFAULT 0,
		motion_fallback INTEGER NOT NULL DEFAULT 0,
		in_ring         INTEGER NOT NULL DEFAULT 0,
		part_index      BLOB
	);
	INSERT INTO segments_v8 (id, camera_id, profile, local_path, start_ms, end_ms, bytes, encrypted, local_state, verified_at_ms)
		SELECT id, camera_id, profile, local_path, start_ms, end_ms, bytes, encrypted, local_state, verified_at_ms FROM segments;
	DROP TABLE segments;
	ALTER TABLE segments_v8 RENAME TO segments;
	CREATE INDEX segments_stream ON segments (camera_id, profile, start_ms);
	CREATE TABLE events (
		id          TEXT PRIMARY KEY,
		camera_id   TEXT NOT NULL,
		source      TEXT NOT NULL CHECK (source IN ('onvif', 'manual')),
		kind        TEXT NOT NULL,
		start_ms    INTEGER NOT NULL,
		end_ms      INTEGER,
		received_ms INTEGER NOT NULL
	);
	CREATE INDEX events_camera ON events (camera_id, start_ms);
	ALTER TABLE cameras ADD COLUMN pre_roll_s INTEGER NOT NULL DEFAULT 10;
	ALTER TABLE cameras ADD COLUMN post_roll_s INTEGER NOT NULL DEFAULT 20;`,
	// 9 (F1-05): the gap reason 'deleted' (recorded, then evicted, X1), so
	// gaps is rebuilt with its rows; the thumbnails (T18) and the exports
	// (§8.5 step 6); the index for the timeline's lower bound (HUB-20).
	`CREATE TABLE gaps_v9 (
		id        INTEGER PRIMARY KEY,
		camera_id TEXT NOT NULL,
		profile   TEXT NOT NULL,
		start_ms  INTEGER NOT NULL,
		end_ms    INTEGER NOT NULL,
		reason    TEXT NOT NULL CHECK (reason IN ('restart', 'hub_stopped', 'disk_full', 'card', 'camera_offline', 'deleted'))
	);
	INSERT INTO gaps_v9 (id, camera_id, profile, start_ms, end_ms, reason)
		SELECT id, camera_id, profile, start_ms, end_ms, reason FROM gaps;
	DROP TABLE gaps;
	ALTER TABLE gaps_v9 RENAME TO gaps;
	CREATE INDEX gaps_stream ON gaps (camera_id, profile, start_ms);
	CREATE INDEX gaps_stream_end ON gaps (camera_id, profile, end_ms);
	CREATE INDEX segments_stream_end ON segments (camera_id, profile, end_ms);
	CREATE INDEX events_camera_end ON events (camera_id, end_ms);
	CREATE TABLE thumbnails (
		id        TEXT PRIMARY KEY,
		camera_id TEXT NOT NULL,
		at_ms     INTEGER NOT NULL,
		path      TEXT NOT NULL UNIQUE,
		bytes     INTEGER NOT NULL
	);
	CREATE INDEX thumbnails_camera ON thumbnails (camera_id, at_ms);
	CREATE TABLE exports (
		id          TEXT PRIMARY KEY,
		camera_id   TEXT NOT NULL,
		from_ms     INTEGER NOT NULL,
		to_ms       INTEGER NOT NULL,
		path        TEXT NOT NULL,
		bytes       INTEGER NOT NULL DEFAULT 0,
		sha256      BLOB,
		state       TEXT NOT NULL CHECK (state IN ('queued', 'running', 'done', 'failed')),
		created_ms  INTEGER NOT NULL,
		finished_ms INTEGER,
		device_id   TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX exports_finished ON exports (state, finished_ms);`,
}

// Open opens the catalog at path, creating it if needed, and migrates it.
// It refuses a catalog whose schema is newer than this code. It is OpenWith
// with zero Options: a catalog that calls no callback.
func Open(ctx context.Context, path string) (*DB, error) {
	return OpenWith(ctx, path, Options{})
}

// OpenWith is Open with opts.
func OpenWith(ctx context.Context, path string, opts Options) (*DB, error) {
	// The pragmas run on every connection the pool opens.
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(10000)&_txlock=immediate"
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("catalog: open %s: %w", path, err)
	}
	db := &DB{sql: sdb, opts: opts}
	if err := db.migrate(ctx); err != nil {
		_ = sdb.Close()
		return nil, fmt.Errorf("catalog: %s: %w", path, err)
	}
	return db, nil
}

// OpenReadOnly opens the catalog at path read-only (diag scan-secrets, P45):
// SQLite's mode=ro with the busy timeout, no journal_mode pragma and no
// migration, so it never takes the write lock, and never waits behind the
// hub's (Open's migration would: its DSN begins every transaction
// immediate). It refuses a missing catalog, which it never creates, and one
// whose schema version is not this hub's. While the hub runs, a read-only
// open of its WAL catalog creates no file; on a closed one SQLite creates
// the -wal and -shm files it needs, which on Linux, run as root, it gives to
// the database file's owner (os_unix.c robustFchown), and leaves them.
func OpenReadOnly(ctx context.Context, path string) (*DB, error) {
	return openExisting(ctx, path, "ro")
}

// OpenExisting opens the catalog at path read-write as Open does, but only
// when it exists with this hub's schema version: it creates nothing and
// migrates nothing, so it never takes the write lock to open, and writes
// only what its caller writes, in short transactions. diag visibility uses
// it beside a running hub: it stores a rotated refresh token (SwapSecret)
// and its probe file's remote IDs (PutFolder).
func OpenExisting(ctx context.Context, path string) (*DB, error) {
	return openExisting(ctx, path, "rw")
}

// openExisting opens the existing catalog at path in SQLite's mode (ro or
// rw, which never creates the file) through a file: URI, so that a space, a
// '?' or a '#' in the path stays a file name.
func openExisting(ctx context.Context, path, mode string) (*DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("catalog: open %s: %w", path, err)
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	if !strings.HasPrefix(uri.Path, "/") {
		uri.Path = "/" + uri.Path // a Windows path: file:///C:/…
	}
	query := "mode=" + mode + "&_pragma=busy_timeout(10000)"
	if mode == "rw" {
		query += "&_pragma=synchronous(FULL)&_txlock=immediate"
	}
	sdb, err := sql.Open("sqlite", uri.String()+"?"+query)
	if err != nil {
		return nil, fmt.Errorf("catalog: open %s: %w", path, err)
	}
	var version int
	if err := sdb.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		_ = sdb.Close()
		return nil, fmt.Errorf("catalog: %s: %w", path, err)
	}
	if version != len(migrations) {
		_ = sdb.Close()
		return nil, fmt.Errorf("catalog: %s: the catalog's schema version %d is not this hub's %d", path, version, len(migrations))
	}
	return &DB{sql: sdb}, nil
}

func (db *DB) migrate(ctx context.Context) error {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return fmt.Errorf("the catalog's schema version %d is newer than this hub's %d", version, len(migrations))
	}
	for i := version; i < len(migrations); i++ {
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations))); err != nil {
		return err
	}
	return tx.Commit()
}

// Close closes the catalog.
func (db *DB) Close() error { return db.sql.Close() }

// WithTx runs fn in a transaction of the catalog and commits it when fn
// returns nil. Otherwise it rolls the transaction back and returns fn's
// error as it is.
func (db *DB) WithTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("catalog: begin a transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("catalog: commit a transaction: %w", err)
	}
	return nil
}

// PutSegment writes s, by its path, in a transaction of its own: a new path
// gets a row with a new UUIDv7 id (or s.ID when it is set), a known path is
// updated and keeps its id. A row whose bytes or state change is no longer
// verified. When the row's new state is complete and it was not complete
// before, or its bytes changed, Options.OnSegmentComplete runs in that
// transaction with the row as stored, its id the row's own, whatever s.ID
// says.
func (db *DB) PutSegment(ctx context.Context, s Segment) error {
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		var wasState string
		var wasBytes int64
		err := tx.QueryRowContext(ctx, "SELECT local_state, bytes FROM segments WHERE local_path = ?", s.Path).Scan(&wasState, &wasBytes)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("catalog: put segment %s: %w", s.Path, err)
		}
		id, state, err := upsertSegment(ctx, tx, s)
		if err != nil || state != StateComplete || (wasState == StateComplete && wasBytes == s.Bytes) {
			return err
		}
		return db.completed(ctx, tx, id)
	})
}

// PutSegmentTx is PutSegment on the caller's transaction tx, so that the row
// and what the caller writes with it, such as its placements, commit
// together (S3). It runs no callback: it is a function of no catalog.
func PutSegmentTx(ctx context.Context, tx *sql.Tx, s Segment) error {
	_, _, err := upsertSegment(ctx, tx, s)
	return err
}

// upsertSegment writes s on tx as PutSegment says, and returns the id that
// the row keeps and the state that it takes.
func upsertSegment(ctx context.Context, tx *sql.Tx, s Segment) (id, state string, err error) {
	if s.State == "" {
		s.State = StateComplete
	}
	if s.ID == "" {
		uid, err := uuid.NewV7()
		if err != nil {
			return "", "", err
		}
		s.ID = uid.String()
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO segments (id, camera_id, profile, local_path, start_ms, end_ms, bytes, encrypted, local_state)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (local_path) DO UPDATE SET
			camera_id = excluded.camera_id, profile = excluded.profile,
			start_ms = excluded.start_ms, end_ms = excluded.end_ms,
			verified_at_ms = CASE WHEN segments.bytes = excluded.bytes AND segments.local_state = excluded.local_state
				THEN segments.verified_at_ms END,
			bytes = excluded.bytes, encrypted = excluded.encrypted, local_state = excluded.local_state
		RETURNING id`,
		s.ID, s.Cam, s.Profile, s.Path, s.StartMs, s.EndMs, s.Bytes, s.Encrypted, s.State).Scan(&id)
	if err != nil {
		return "", "", fmt.Errorf("catalog: put segment %s: %w", s.Path, err)
	}
	return id, s.State, nil
}

// completed runs Options.OnSegmentComplete, when set, on tx with the stored
// row of the segment id, which tx has just made complete or given new bytes.
func (db *DB) completed(ctx context.Context, tx *sql.Tx, id string) error {
	if db.opts.OnSegmentComplete == nil {
		return nil
	}
	s, err := scanSegment(tx.QueryRowContext(ctx, "SELECT "+segmentColumns+" FROM segments WHERE id = ?", id))
	if err != nil {
		return fmt.Errorf("catalog: read segment %s: %w", id, err)
	}
	if err := db.opts.OnSegmentComplete(ctx, tx, s); err != nil {
		return fmt.Errorf("catalog: segment %s complete: %w", s.Path, err)
	}
	return nil
}

// segmentColumns are the columns that scanSegment reads, in its order.
const segmentColumns = "id, camera_id, profile, local_path, start_ms, end_ms, bytes, encrypted, local_state, verified_at_ms, has_event, motion_fallback, in_ring"

// rowScanner is a row of a query: *sql.Row or *sql.Rows.
type rowScanner interface{ Scan(dest ...any) error }

func scanSegment(row rowScanner) (Segment, error) {
	var s Segment
	var verified sql.NullInt64
	if err := row.Scan(&s.ID, &s.Cam, &s.Profile, &s.Path, &s.StartMs, &s.EndMs, &s.Bytes, &s.Encrypted, &s.State, &verified, &s.HasEvent, &s.MotionFallback, &s.InRing); err != nil {
		return Segment{}, err
	}
	if verified.Valid {
		s.VerifiedAtMs = &verified.Int64
	}
	return s, nil
}

// Segments returns every segment, by path.
func (db *DB) Segments(ctx context.Context) ([]Segment, error) {
	rows, err := db.sql.QueryContext(ctx, "SELECT "+segmentColumns+" FROM segments ORDER BY local_path")
	if err != nil {
		return nil, fmt.Errorf("catalog: list segments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var segs []Segment
	for rows.Next() {
		s, err := scanSegment(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: list segments: %w", err)
		}
		segs = append(segs, s)
	}
	return segs, rows.Err()
}

// SegmentByID returns the segment whose id is id. An unknown id is an error
// that wraps sql.ErrNoRows.
func (db *DB) SegmentByID(ctx context.Context, id string) (Segment, error) {
	s, err := scanSegment(db.sql.QueryRowContext(ctx, "SELECT "+segmentColumns+" FROM segments WHERE id = ?", id))
	if err != nil {
		return Segment{}, fmt.Errorf("catalog: read segment %s: %w", id, err)
	}
	return s, nil
}

// MarkVerified records that the segment at path passed the verification at atMs.
func (db *DB) MarkVerified(ctx context.Context, path string, atMs int64) error {
	if _, err := db.sql.ExecContext(ctx, "UPDATE segments SET verified_at_ms = ? WHERE local_path = ?", atMs, path); err != nil {
		return fmt.Errorf("catalog: mark %s verified: %w", path, err)
	}
	return nil
}

// PutGap writes a gap.
func (db *DB) PutGap(ctx context.Context, g Gap) error {
	if !g.Reason.valid() {
		return fmt.Errorf("catalog: unknown gap reason %q", g.Reason)
	}
	if _, err := db.sql.ExecContext(ctx, "INSERT INTO gaps (camera_id, profile, start_ms, end_ms, reason) VALUES (?, ?, ?, ?, ?)",
		g.Cam, g.Profile, g.StartMs, g.EndMs, string(g.Reason)); err != nil {
		return fmt.Errorf("catalog: put gap: %w", err)
	}
	return nil
}

// FindGap returns the start of the stream's earliest gap of reason that
// starts in [fromMs, toMs], and whether there is one.
func (db *DB) FindGap(ctx context.Context, cam, profile string, reason GapReason, fromMs, toMs int64) (startMs int64, found bool, err error) {
	var start sql.NullInt64
	if err := db.sql.QueryRowContext(ctx, "SELECT min(start_ms) FROM gaps WHERE camera_id = ? AND profile = ? AND reason = ? AND start_ms BETWEEN ? AND ?",
		cam, profile, string(reason), fromMs, toMs).Scan(&start); err != nil {
		return 0, false, fmt.Errorf("catalog: look for a gap of %s/%s: %w", cam, profile, err)
	}
	return start.Int64, start.Valid, nil
}

// CloseGap ends every open gap of the stream at endMs, or at its start if
// that is later.
func (db *DB) CloseGap(ctx context.Context, cam, profile string, endMs int64) error {
	if _, err := db.sql.ExecContext(ctx, "UPDATE gaps SET end_ms = max(?, start_ms) WHERE camera_id = ? AND profile = ? AND end_ms = 0",
		endMs, cam, profile); err != nil {
		return fmt.Errorf("catalog: close the gaps of %s/%s: %w", cam, profile, err)
	}
	return nil
}

// MoveGapStart moves the start of the stream's gaps of reason that start
// at fromMs to toMs: reconcile's tail gap moves between the file's start and
// what the file keeps, and the background rewrite recovers more of a lost
// tail than its interim file kept (C1-R9). A gap of another reason, such as
// an SD card's (T40), stays where it is. A closed gap ends no earlier than
// its new start; an open gap stays open.
func (db *DB) MoveGapStart(ctx context.Context, cam, profile string, reason GapReason, fromMs, toMs int64) error {
	if _, err := db.sql.ExecContext(ctx,
		"UPDATE gaps SET start_ms = ?, end_ms = CASE WHEN end_ms = 0 THEN 0 ELSE max(end_ms, ?) END WHERE camera_id = ? AND profile = ? AND reason = ? AND start_ms = ?",
		toMs, toMs, cam, profile, string(reason), fromMs); err != nil {
		return fmt.Errorf("catalog: move a gap of %s/%s: %w", cam, profile, err)
	}
	return nil
}

// PutTailReason records reason for the tail gap of the .part at path,
// relative to rec/ with "/": the repair of the file writes that gap with it
// instead of restart, also after a start of the hub. A second call for the
// same path replaces the reason.
func (db *DB) PutTailReason(ctx context.Context, path string, reason GapReason) error {
	if !reason.valid() {
		return fmt.Errorf("catalog: unknown gap reason %q", reason)
	}
	if _, err := db.sql.ExecContext(ctx, "INSERT OR REPLACE INTO tail_reasons (local_path, reason) VALUES (?, ?)", path, string(reason)); err != nil {
		return fmt.Errorf("catalog: put the tail reason of %s: %w", path, err)
	}
	return nil
}

// TailReason returns the reason recorded for the tail gap of the .part at
// path, and whether there is one.
func (db *DB) TailReason(ctx context.Context, path string) (GapReason, bool, error) {
	var reason string
	switch err := db.sql.QueryRowContext(ctx, "SELECT reason FROM tail_reasons WHERE local_path = ?", path).Scan(&reason); {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("catalog: read the tail reason of %s: %w", path, err)
	}
	return GapReason(reason), true, nil
}

// DeleteTailReason forgets the reason of the .part at path, once its repair
// has written the gap and the file has gone.
func (db *DB) DeleteTailReason(ctx context.Context, path string) error {
	if _, err := db.sql.ExecContext(ctx, "DELETE FROM tail_reasons WHERE local_path = ?", path); err != nil {
		return fmt.Errorf("catalog: delete the tail reason of %s: %w", path, err)
	}
	return nil
}

// TailReasonPaths returns the paths of the .part files that have a tail
// reason, sorted.
func (db *DB) TailReasonPaths(ctx context.Context) ([]string, error) {
	rows, err := db.sql.QueryContext(ctx, "SELECT local_path FROM tail_reasons ORDER BY local_path")
	if err != nil {
		return nil, fmt.Errorf("catalog: list the tail reasons: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, fmt.Errorf("catalog: list the tail reasons: %w", err)
		}
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: list the tail reasons: %w", err)
	}
	return paths, nil
}

// Gaps returns every gap, by stream and start.
func (db *DB) Gaps(ctx context.Context) ([]Gap, error) {
	rows, err := db.sql.QueryContext(ctx, "SELECT camera_id, profile, start_ms, end_ms, reason FROM gaps ORDER BY camera_id, profile, start_ms, id")
	if err != nil {
		return nil, fmt.Errorf("catalog: list gaps: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var gaps []Gap
	for rows.Next() {
		var g Gap
		var reason string
		if err := rows.Scan(&g.Cam, &g.Profile, &g.StartMs, &g.EndMs, &reason); err != nil {
			return nil, fmt.Errorf("catalog: list gaps: %w", err)
		}
		g.Reason = GapReason(reason)
		gaps = append(gaps, g)
	}
	return gaps, rows.Err()
}

// DiffFiles compares the rows with files, the segment files on disk, and
// changes nothing.
func (db *DB) DiffFiles(ctx context.Context, files []FileFact) (ReconcileDiff, error) {
	segs, err := db.Segments(ctx)
	if err != nil {
		return ReconcileDiff{}, err
	}
	return Diff(segs, files), nil
}

// ReconcileFiles makes the rows match files, the segment files on disk: the
// files win (§4.1 (5)). A file without a row gets one, a row whose file says
// otherwise takes the file's facts, and a row without a file becomes lost.
// It returns what it changed, all in one transaction, in which
// Options.OnSegmentComplete runs for each Added row and each Updated row
// that was not complete or whose bytes changed (PutSegment's rule), with
// the row as stored.
func (db *DB) ReconcileFiles(ctx context.Context, files []FileFact) (ReconcileDiff, error) {
	segs, err := db.Segments(ctx)
	if err != nil {
		return ReconcileDiff{}, err
	}
	d := Diff(segs, files)
	if d.Count() == 0 {
		return d, nil
	}
	facts := map[string]FileFact{}
	for _, f := range files {
		facts[f.Path] = f
	}
	rows := map[string]Segment{}
	for _, s := range segs {
		rows[s.Path] = s
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return ReconcileDiff{}, fmt.Errorf("catalog: reconcile the files: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, path := range d.Added {
		f := facts[path]
		id, err := uuid.NewV7()
		if err != nil {
			return ReconcileDiff{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO segments (id, camera_id, profile, local_path, start_ms, end_ms, bytes, encrypted, local_state)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, id.String(), f.Cam, f.Profile, f.Path, f.StartMs, f.EndMs, f.Bytes, f.Encrypted, StateComplete); err != nil {
			return ReconcileDiff{}, fmt.Errorf("catalog: add %s: %w", path, err)
		}
		if err := db.completed(ctx, tx, id.String()); err != nil {
			return ReconcileDiff{}, err
		}
	}
	for _, path := range d.Updated {
		f, s := facts[path], rows[path]
		start, end := s.StartMs, s.EndMs
		if f.EndMs != 0 {
			start, end = f.StartMs, f.EndMs
		}
		if _, err := tx.ExecContext(ctx, `UPDATE segments SET start_ms = ?, end_ms = ?, bytes = ?, encrypted = ?, local_state = ?, verified_at_ms = NULL
			WHERE local_path = ?`, start, end, f.Bytes, f.Encrypted, StateComplete, path); err != nil {
			return ReconcileDiff{}, fmt.Errorf("catalog: update %s: %w", path, err)
		}
		// PutSegment's rule: the row turned complete, or its bytes changed.
		// Diff also lists a complete row whose times or encryption alone
		// changed, which keeps its placements.
		if s.State != StateComplete || s.Bytes != f.Bytes {
			if err := db.completed(ctx, tx, s.ID); err != nil {
				return ReconcileDiff{}, err
			}
		}
	}
	for _, path := range d.Lost {
		if _, err := tx.ExecContext(ctx, "UPDATE segments SET local_state = ? WHERE local_path = ?", StateLost, path); err != nil {
			return ReconcileDiff{}, fmt.Errorf("catalog: mark %s lost: %w", path, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return ReconcileDiff{}, fmt.Errorf("catalog: reconcile the files: %w", err)
	}
	return d, nil
}

// Diff compares segs, rows read from the catalog, with files, the segment
// files on disk. A fact without EndMs is compared by its size and
// encryption only.
func Diff(segs []Segment, files []FileFact) ReconcileDiff {
	rows := map[string]Segment{}
	for _, s := range segs {
		rows[s.Path] = s
	}
	var d ReconcileDiff
	seen := map[string]bool{}
	for _, f := range files {
		seen[f.Path] = true
		s, ok := rows[f.Path]
		switch {
		case !ok:
			d.Added = append(d.Added, f.Path)
		case s.State == StateEvicted:
			// Its file is being deleted: it stays evicted.
		case s.State != StateComplete || s.Bytes != f.Bytes || s.Encrypted != f.Encrypted ||
			(f.EndMs != 0 && (s.StartMs != f.StartMs || s.EndMs != f.EndMs)):
			d.Updated = append(d.Updated, f.Path)
		}
	}
	for _, s := range segs {
		if !seen[s.Path] && s.State != StateLost && s.State != StateEvicted {
			d.Lost = append(d.Lost, s.Path)
		}
	}
	slices.Sort(d.Added)
	slices.Sort(d.Updated)
	slices.Sort(d.Lost)
	return d
}
