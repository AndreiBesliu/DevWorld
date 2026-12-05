package config

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

func openStore(t *testing.T, path string) (*Store, *catalog.DB) {
	t.Helper()
	db, err := catalog.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := Open(t.Context(), db, audit.Writer{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, db
}

func newStore(t *testing.T) (*Store, *catalog.DB) {
	t.Helper()
	return openStore(t, filepath.Join(t.TempDir(), "catalog.db"))
}

func settings(name, lang string) *hubv1.HubSettings {
	return &hubv1.HubSettings{DisplayName: name, Language: lang}
}

// counts returns the number of revision rows and of audit rows.
func counts(t *testing.T, db *catalog.DB) (revisions, audits int) {
	t.Helper()
	err := db.WithTx(t.Context(), func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(t.Context(), "SELECT count(*) FROM config_revisions").Scan(&revisions); err != nil {
			return err
		}
		return tx.QueryRowContext(t.Context(), "SELECT count(*) FROM audit_log").Scan(&audits)
	})
	if err != nil {
		t.Fatal(err)
	}
	return revisions, audits
}

func TestStore_DefaultsBeforeWrite(t *testing.T) {
	s, _ := newStore(t)
	got, rev, err := s.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if rev != 0 || !proto.Equal(got, settings("Hub", "ro")) {
		t.Fatalf("Settings = %v, revision %d; want Hub, ro, 0", got, rev)
	}
}

func TestStore_UpdateIncrementsRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.db")
	s, db := openStore(t, path)
	for i, want := range []*hubv1.HubSettings{settings("Acasă", "ro"), settings("Home", "en")} {
		rev, err := s.UpdateSettings(t.Context(), audit.LocalDevice, uint64(i), want)
		if err != nil || rev != uint64(i+1) {
			t.Fatalf("UpdateSettings %d: revision %d, %v; want %d", i, rev, err, i+1)
		}
		got, gotRev, err := s.Settings(t.Context())
		if err != nil || gotRev != rev || !proto.Equal(got, want) {
			t.Fatalf("Settings = %v, %d, %v; want %v, %d", got, gotRev, err, want, rev)
		}
	}
	_ = db.Close()

	s, db = openStore(t, path)
	got, rev, err := s.Settings(t.Context())
	if err != nil || rev != 2 || !proto.Equal(got, settings("Home", "en")) {
		t.Fatalf("after a new Open: %v, %d, %v; want Home, en, 2", got, rev, err)
	}
	if revs, audits := counts(t, db); revs != 2 || audits != 2 {
		t.Fatalf("%d revisions, %d audit rows; want 2 and 2", revs, audits)
	}
	rows, err := audit.List(t.Context(), db, 0, 10)
	if err != nil || len(rows) != 2 || rows[0].Action != "settings.update" || rows[0].Target != "hub" || rows[0].DeviceID != audit.LocalDevice {
		t.Fatalf("audit rows = %+v, %v", rows, err)
	}
	if bad, err := audit.Verify(t.Context(), db); bad != 0 || err != nil {
		t.Fatalf("Verify = %d, %v", bad, err)
	}
}

// TestStore_ConflictLeavesFirstWrite: two clients both read revision 0; the
// second write is refused and the stored settings are the first client's
// (CTR-17).
func TestStore_ConflictLeavesFirstWrite(t *testing.T) {
	s, db := newStore(t)
	first, second := settings("Primul", "ro"), settings("Al doilea", "en")
	if _, err := s.UpdateSettings(t.Context(), "dev-a", 0, first); err != nil {
		t.Fatal(err)
	}
	rev, err := s.UpdateSettings(t.Context(), "dev-b", 0, second)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("the second UpdateSettings = %d, %v; want ErrConflict", rev, err)
	}
	got, gotRev, err := s.Settings(t.Context())
	if err != nil || gotRev != 1 || !proto.Equal(got, first) {
		t.Fatalf("Settings = %v, %d, %v; want the first write at 1", got, gotRev, err)
	}
	if revs, audits := counts(t, db); revs != 1 || audits != 1 {
		t.Fatalf("%d revisions, %d audit rows; want 1 and 1", revs, audits)
	}
}

// TestStore_InvalidNotApplied: an invalid config is refused whole, and
// nothing is written (HUB-22).
func TestStore_InvalidNotApplied(t *testing.T) {
	s, db := newStore(t)
	if _, err := s.UpdateSettings(t.Context(), "dev-a", 0, settings("Hub", "en")); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]*hubv1.HubSettings{
		"65 runes":     settings(strings.Repeat("ă", 65), "ro"),
		"empty":        settings("", "ro"),
		"control char": settings("a\x00b", "ro"),
		"language fr":  settings("Hub", "fr"),
		"nil":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.UpdateSettings(t.Context(), "dev-a", 1, bad)
			var invalid *InvalidError
			if !errors.As(err, &invalid) || len(invalid.Violations) == 0 {
				t.Fatalf("UpdateSettings = %v; want an InvalidError with violations", err)
			}
			got, rev, err := s.Settings(t.Context())
			if err != nil || rev != 1 || !proto.Equal(got, settings("Hub", "en")) {
				t.Fatalf("Settings = %v, %d, %v; want the stored ones at 1", got, rev, err)
			}
			if revs, audits := counts(t, db); revs != 1 || audits != 1 {
				t.Fatalf("%d revisions, %d audit rows; want 1 and 1", revs, audits)
			}
		})
	}
	// 64 runes is allowed.
	if _, err := s.UpdateSettings(t.Context(), "dev-a", 1, settings(strings.Repeat("ă", 64), "ro")); err != nil {
		t.Fatalf("64 runes: %v", err)
	}
}

// TestStore_UnknownFieldsDropped: a field this hub does not define is not
// stored with the settings.
func TestStore_UnknownFieldsDropped(t *testing.T) {
	s, _ := newStore(t)
	next := settings("Hub", "ro")
	next.ProtoReflect().SetUnknown(protowire.AppendString(protowire.AppendTag(nil, 99, protowire.BytesType), "unchecked"))
	if _, err := s.UpdateSettings(t.Context(), "dev-a", 0, next); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.Settings(t.Context())
	if err != nil || len(got.ProtoReflect().GetUnknown()) != 0 {
		t.Fatalf("stored unknown fields %x, %v; want none", got.ProtoReflect().GetUnknown(), err)
	}
	if len(next.ProtoReflect().GetUnknown()) == 0 {
		t.Fatal("UpdateSettings changed the caller's message")
	}
}

// TestConfigApply_ConflictAndRollback: Apply writes the change, a revision
// and an audit event together; a stale revision or a failed change writes
// none of them.
func TestConfigApply_ConflictAndRollback(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	write := func(tx *sql.Tx, v string) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO settings (key, value) VALUES (?, ?)", v, []byte(v))
		return err
	}
	rev, err := s.Apply(ctx, audit.LocalDevice, 0, "test.add", "a", func(tx *sql.Tx) (proto.Message, error) {
		return settings("a", "ro"), write(tx, "a")
	})
	if err != nil || rev != 1 {
		t.Fatalf("Apply: %d, %v; want 1", rev, err)
	}
	if got, err := s.Revision(ctx); err != nil || got != 1 {
		t.Fatalf("Revision = %d, %v; want 1", got, err)
	}
	ran := false
	if _, err := s.Apply(ctx, audit.LocalDevice, 0, "test.add", "b", func(*sql.Tx) (proto.Message, error) {
		ran = true
		return nil, nil
	}); !errors.Is(err, ErrConflict) || ran {
		t.Fatalf("Apply on a stale revision: %v, ran %v; want ErrConflict before the change", err, ran)
	}
	boom := errors.New("boom")
	if _, err := s.Apply(ctx, audit.LocalDevice, 1, "test.add", "c", func(tx *sql.Tx) (proto.Message, error) {
		if err := write(tx, "c"); err != nil {
			return nil, err
		}
		return nil, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("Apply with a failing change: %v; want boom", err)
	}
	if revs, audits := counts(t, db); revs != 1 || audits != 1 {
		t.Fatalf("rows = %d revisions, %d audits; want 1, 1", revs, audits)
	}
	var n int
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT count(*) FROM settings WHERE key = 'c'").Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("the failed change's row: %d, %v; want rolled back", n, err)
	}
	// A change without a diff stores an empty one.
	if rev, err := s.Apply(ctx, audit.LocalDevice, 1, "test.none", "d", func(*sql.Tx) (proto.Message, error) { return nil, nil }); err != nil || rev != 2 {
		t.Fatalf("Apply without a diff: %d, %v; want 2", rev, err)
	}
}
