// Package config is the hub's revisioned configuration (CTR-17, HUB-22). In
// F1-01 it holds the hub's own settings. Every change names the revision it
// was made against: a stale one is refused and nothing changes, an invalid
// config is refused whole, and each accepted change writes a revision row
// and an audit event in the same transaction.
package config

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// settingsKey is the catalog settings key of HubSettings.
const settingsKey = "hub"

// ErrConflict is returned when the expected revision is not the current one.
var ErrConflict = errors.New("config: revision conflict")

// InvalidError is a config that failed validation. Violations name the
// field and the rule, such as "display_name: string.max_len"; they are for
// logs and tests, never for users (CTR-13).
type InvalidError struct{ Violations []string }

func (e *InvalidError) Error() string {
	return "config: invalid: " + strings.Join(e.Violations, "; ")
}

// Auditor appends an audit event on a transaction. audit.Writer is one.
type Auditor interface {
	AppendTx(ctx context.Context, tx *sql.Tx, e audit.Event) error
}

// Store reads and changes the hub's configuration.
type Store struct {
	db  *catalog.DB
	a   Auditor
	now func() time.Time
}

// Open returns the store over db. It reads the stored settings once, so a
// catalog whose settings cannot be decoded is reported at the start.
func Open(ctx context.Context, db *catalog.DB, a Auditor) (*Store, error) {
	s := &Store{db: db, a: a, now: time.Now}
	if _, _, err := s.Settings(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// defaults are the settings of a hub that has never stored any.
func defaults() *hubv1.HubSettings {
	return &hubv1.HubSettings{DisplayName: "Hub", Language: "ro"}
}

// Settings returns the hub's settings and the current revision, 0 before
// any write.
func (s *Store) Settings(ctx context.Context) (*hubv1.HubSettings, uint64, error) {
	var out *hubv1.HubSettings
	var rev uint64
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		if rev, err = revision(ctx, tx); err != nil {
			return err
		}
		var value []byte
		switch err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", settingsKey).Scan(&value); {
		case errors.Is(err, sql.ErrNoRows):
			out = defaults()
			return nil
		case err != nil:
			return fmt.Errorf("config: read the settings: %w", err)
		}
		out = &hubv1.HubSettings{}
		if err := proto.Unmarshal(value, out); err != nil {
			return fmt.Errorf("config: decode the settings: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, rev, nil
}

// UpdateSettings replaces the settings with next when expected is the
// current revision, and returns the new revision. actor is the device that
// asked, recorded in the revision and the audit event. It returns an
// *InvalidError for an invalid next and ErrConflict for a stale expected;
// in both cases nothing is written.
func (s *Store) UpdateSettings(ctx context.Context, actor string, expected uint64, next *hubv1.HubSettings) (uint64, error) {
	if next == nil {
		return 0, &InvalidError{Violations: []string{"settings: required"}}
	}
	// Fields this hub does not know are dropped, never stored: protovalidate
	// cannot check them, and a later hub that knows them must not load a
	// value that no hub validated (HUB-22).
	next = proto.CloneOf(next)
	next.ProtoReflect().SetUnknown(nil)
	if err := validate(next); err != nil {
		return 0, err
	}
	value, err := proto.MarshalOptions{Deterministic: true}.Marshal(next)
	if err != nil {
		return 0, fmt.Errorf("config: encode the settings: %w", err)
	}
	return s.Apply(ctx, actor, expected, "settings.update", settingsKey, func(tx *sql.Tx) (proto.Message, error) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value",
			settingsKey, value); err != nil {
			return nil, fmt.Errorf("config: write the settings: %w", err)
		}
		return next, nil
	})
}

// Apply makes one change of the configuration when expected is the current
// revision, and returns the new revision. In one transaction it checks the
// revision, runs change, writes the revision row with the diff that change
// returns, and appends the audit event of action on target by actor. When
// change fails, or the revision is stale (ErrConflict), nothing is written.
// The diff is stored and audited as it is: it must never hold a secret.
func (s *Store) Apply(ctx context.Context, actor string, expected uint64, action, target string,
	change func(tx *sql.Tx) (diff proto.Message, err error)) (uint64, error) {
	if expected >= math.MaxInt64 {
		return 0, ErrConflict // no revision is that high
	}
	atMs := s.now().UnixMilli()
	newRev := expected + 1
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		current, err := revision(ctx, tx)
		if err != nil {
			return err
		}
		if current != expected {
			return ErrConflict
		}
		diff, err := change(tx)
		if err != nil {
			return err
		}
		value, err := proto.MarshalOptions{Deterministic: true}.Marshal(diff)
		if err != nil {
			return fmt.Errorf("config: encode the diff of %s: %w", action, err)
		}
		if value == nil {
			value = []byte{} // the column is NOT NULL: no diff is an empty one
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO config_revisions (revision, at_ms, actor, diff) VALUES (?, ?, ?, ?)",
			int64(newRev), atMs, actor, value); err != nil { //nolint:gosec // G115: newRev ≤ MaxInt64, checked above
			return fmt.Errorf("config: write revision %d: %w", newRev, err)
		}
		return s.a.AppendTx(ctx, tx, audit.Event{AtMs: atMs, DeviceID: actor, Action: action, Target: target, Details: diff})
	})
	if err != nil {
		return 0, err
	}
	return newRev, nil
}

// Revision is the current revision, 0 before any write.
func (s *Store) Revision(ctx context.Context) (uint64, error) {
	var rev uint64
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		rev, err = revision(ctx, tx)
		return err
	})
	return rev, err
}

// revision is the newest revision, 0 when there is none.
func revision(ctx context.Context, tx *sql.Tx) (uint64, error) {
	var rev int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(revision), 0) FROM config_revisions").Scan(&rev); err != nil {
		return 0, fmt.Errorf("config: read the revision: %w", err)
	}
	return uint64(rev), nil //nolint:gosec // G115: revisions are ≥ 1
}

// validate checks m with its protovalidate rules.
func validate(m proto.Message) error {
	err := protovalidate.Validate(m)
	var ve *protovalidate.ValidationError
	if errors.As(err, &ve) {
		var out []string
		for _, v := range ve.Violations {
			out = append(out, protovalidate.FieldPathString(v.Proto.GetField())+": "+v.Proto.GetRuleId())
		}
		return &InvalidError{Violations: out}
	}
	if err != nil {
		return fmt.Errorf("config: validate: %w", err)
	}
	return nil
}
