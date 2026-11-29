package audit

import (
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

func openDB(t *testing.T) *catalog.DB {
	t.Helper()
	db, err := catalog.Open(t.Context(), filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// appendN appends n events, seq 1..n.
func appendN(t *testing.T, db *catalog.DB, n int) {
	t.Helper()
	for i := range n {
		e := Event{AtMs: 1764400000000 + int64(i), DeviceID: "local", Action: "settings.update", Target: fmt.Sprintf("hub-%d", i)}
		if i%2 == 0 {
			e.Details = wrapperspb.String(fmt.Sprintf("details %d", i))
		}
		if err := Append(t.Context(), db, e); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
}

func exec(t *testing.T, db *catalog.DB, query string) {
	t.Helper()
	err := db.WithTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query)
		return err
	})
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func verify(t *testing.T, db *catalog.DB) int64 {
	t.Helper()
	bad, err := Verify(t.Context(), db)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return bad
}

func TestAudit_ChainVerifies(t *testing.T) {
	db := openDB(t)
	if bad := verify(t, db); bad != 0 {
		t.Fatalf("an empty log: Verify = %d; want 0", bad)
	}
	appendN(t, db, 100)
	if bad := verify(t, db); bad != 0 {
		t.Fatalf("Verify = %d; want 0", bad)
	}
	rows, err := List(t.Context(), db, 0, 500)
	if err != nil || len(rows) != 100 {
		t.Fatalf("List: %d rows, %v; want 100", len(rows), err)
	}
	for i, r := range rows {
		if r.Seq != int64(i+1) || r.Target != fmt.Sprintf("hub-%d", i) {
			t.Fatalf("row %d = seq %d target %q", i, r.Seq, r.Target)
		}
	}
	page, err := List(t.Context(), db, 95, 3)
	if err != nil || len(page) != 3 || page[0].Seq != 96 || page[2].Seq != 98 {
		t.Fatalf("List after 95, limit 3: %+v, %v; want seq 96..98", page, err)
	}
}

func TestAudit_EditedRowDetected(t *testing.T) {
	db := openDB(t)
	appendN(t, db, 100)
	exec(t, db, "UPDATE audit_log SET target = 'x' WHERE seq = 40")
	if bad := verify(t, db); bad != 40 {
		t.Fatalf("Verify = %d; want 40", bad)
	}
}

func TestAudit_DeletedRowDetected(t *testing.T) {
	db := openDB(t)
	appendN(t, db, 100)
	exec(t, db, "DELETE FROM audit_log WHERE seq = 40")
	if bad := verify(t, db); bad != 41 {
		t.Fatalf("Verify = %d; want 41", bad)
	}
}

func TestAudit_TruncatedTailDetected(t *testing.T) {
	db := openDB(t)
	appendN(t, db, 100)
	exec(t, db, "DELETE FROM audit_log WHERE seq >= 91")
	if bad := verify(t, db); bad != 91 {
		t.Fatalf("Verify = %d; want 91", bad)
	}
}

// TestAudit_HeadRemovedDetected: deleting the head as well as the rows does
// not hide the cut, and a forged head is reported.
func TestAudit_HeadRemovedDetected(t *testing.T) {
	db := openDB(t)
	appendN(t, db, 10)
	exec(t, db, "DELETE FROM settings WHERE key = 'audit.head'")
	if bad := verify(t, db); bad != 1 {
		t.Fatalf("rows without a head: Verify = %d; want 1", bad)
	}
}

// TestAudit_HashVector pins the hash formula: the constant was computed once,
// independently of this code, from the formula in the F1-01 plan.
func TestAudit_HashVector(t *testing.T) {
	e := Event{AtMs: 1764400000000, DeviceID: "local", Action: "settings.update", Target: "hub"}
	h := rowHash(1, e.AtMs, e.DeviceID, e.Action, e.Target, nil, make([]byte, 32))
	const want = "ef9c283f757b65921e023586082672820ebe62713a5d4dcd7ab7d767001fc94d"
	if got := hex.EncodeToString(h); got != want {
		t.Fatalf("hash = %s; want %s", got, want)
	}
	// The first stored row has that hash.
	db := openDB(t)
	if err := Append(t.Context(), db, e); err != nil {
		t.Fatal(err)
	}
	var got []byte
	err := db.WithTx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), "SELECT hash FROM audit_log WHERE seq = 1").Scan(&got)
	})
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got) != want {
		t.Fatalf("stored hash = %x; want %s", got, want)
	}
}

// TestAudit_TypeEditsDetected: values of another type, which SQLite accepts
// in any column, and a malformed head are reported as broken rows, never
// as an error that would stop the hub.
func TestAudit_TypeEditsDetected(t *testing.T) {
	for query, want := range map[string]int64{
		"UPDATE audit_log SET ts_ms = 'x' WHERE seq = 5":             5,
		"UPDATE audit_log SET ts_ms = 1.5 WHERE seq = 6":             6,
		"UPDATE audit_log SET target = 7 WHERE seq = 3":              3,
		"UPDATE settings SET value = x'00' WHERE key = 'audit.head'": 10,
		"UPDATE audit_log SET details = 'text' WHERE seq = 2":        2,
	} {
		t.Run(query, func(t *testing.T) {
			db := openDB(t)
			appendN(t, db, 10)
			exec(t, db, query)
			if bad := verify(t, db); bad != want {
				t.Fatalf("Verify = %d; want %d", bad, want)
			}
		})
	}
}
