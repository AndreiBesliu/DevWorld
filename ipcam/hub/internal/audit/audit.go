// Package audit is the hub's append-only, hash-chained audit log (HUB-21,
// T13). Each row's hash covers its fields and the previous row's hash, and
// the catalog's settings key audit.head holds the newest row's sequence and
// hash, so Verify finds an edited row, a deleted row and a cut tail.
//
// The hash of a row is SHA-256 of
//
//	"ipcam-audit-v1" ‖ u64be(seq) ‖ i64be(ts_ms) ‖ lp(device_id) ‖ lp(action)
//	‖ lp(target) ‖ lp(details) ‖ prev_hash
//
// where lp(x) is u32be(len(x)) ‖ x, details is the deterministic protobuf
// encoding of Event.Details (empty when nil), and the first row's prev_hash
// is 32 zero bytes.
package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// LocalDevice is the DeviceID of actions of the hub itself, and in F1-01 of
// its loopback listener.
const LocalDevice = "local"

// headKey is the settings key that holds u64be(seq) ‖ hash of the newest row.
const headKey = "audit.head"

const domain = "ipcam-audit-v1"

// errBadHead is a head that is not u64be(seq) ‖ hash.
var errBadHead = errors.New("audit: malformed head")

// Event is an action to record. Details never holds a secret: it is stored
// as it is and shown to the hub's admins.
type Event struct {
	AtMs                     int64 // UTC milliseconds
	DeviceID, Action, Target string
	Details                  proto.Message
}

// Row is a stored event. Details is the deterministic protobuf encoding of
// the event's Details, empty when it had none.
type Row struct {
	Seq, AtMs                int64
	DeviceID, Action, Target string
	Details                  []byte
}

// AppendTx appends e on tx, as the next row after the head, and moves the
// head in the same transaction.
func AppendTx(ctx context.Context, tx *sql.Tx, e Event) error {
	if e.Action == "" {
		return errors.New("audit: an event without an action")
	}
	var details []byte
	if e.Details != nil {
		var err error
		if details, err = (proto.MarshalOptions{Deterministic: true}).Marshal(e.Details); err != nil {
			return fmt.Errorf("audit: encode the details of %s: %w", e.Action, err)
		}
	}
	if details == nil {
		details = []byte{}
	}
	seq, prev, err := head(ctx, tx)
	if err != nil {
		return err
	}
	seq++
	hash := rowHash(seq, e.AtMs, e.DeviceID, e.Action, e.Target, details, prev)
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO audit_log (seq, ts_ms, device_id, action, target, details, prev_hash, hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		seq, e.AtMs, e.DeviceID, e.Action, e.Target, details, prev, hash); err != nil {
		return fmt.Errorf("audit: append %s: %w", e.Action, err)
	}
	value := binary.BigEndian.AppendUint64(nil, uint64(seq)) //nolint:gosec // G115: seq ≥ 1
	value = append(value, hash...)
	if _, err := tx.ExecContext(ctx, "INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value",
		headKey, value); err != nil {
		return fmt.Errorf("audit: move the head: %w", err)
	}
	return nil
}

// Append appends e in a transaction of its own.
func Append(ctx context.Context, db *catalog.DB, e Event) error {
	return db.WithTx(ctx, func(tx *sql.Tx) error { return AppendTx(ctx, tx, e) })
}

// head returns the newest row's sequence and hash: 0 and 32 zero bytes for
// an empty log.
func head(ctx context.Context, tx *sql.Tx) (int64, []byte, error) {
	var value []byte
	switch err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", headKey).Scan(&value); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, make([]byte, sha256.Size), nil
	case err != nil:
		return 0, nil, fmt.Errorf("audit: read the head: %w", err)
	}
	if len(value) != 8+sha256.Size {
		return 0, nil, fmt.Errorf("%w: %d bytes; want %d", errBadHead, len(value), 8+sha256.Size)
	}
	return int64(binary.BigEndian.Uint64(value)), value[8:], nil //nolint:gosec // G115: written from an int64 seq ≥ 1
}

// rowHash is the hash of a row (the package comment).
func rowHash(seq, atMs int64, deviceID, action, target string, details, prev []byte) []byte {
	h := sha256.New()
	h.Write([]byte(domain))
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(seq)) //nolint:gosec // G115: seq ≥ 1
	h.Write(n[:])
	binary.BigEndian.PutUint64(n[:], uint64(atMs)) //nolint:gosec // G115: i64be is the two's complement bits
	h.Write(n[:])
	for _, field := range [][]byte{[]byte(deviceID), []byte(action), []byte(target), details} {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(field))) //nolint:gosec // G115: a field is far below 4 GiB
		h.Write(l[:])
		h.Write(field)
	}
	h.Write(prev)
	return h.Sum(nil)
}

// Verify walks the whole log and returns the sequence of the first row that
// is not what the chain says: a row whose fields were edited, the row after
// a deleted one, or the first missing row of a cut tail. It returns 0 when
// the chain is intact. err is for a catalog that cannot be read.
func Verify(ctx context.Context, db *catalog.DB) (firstBad int64, err error) {
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		// A malformed head is a broken chain, not an unreadable catalog: it
		// matches no row, so the newest row is reported.
		headSeq, headHash, err := head(ctx, tx)
		headBad := errors.Is(err, errBadHead)
		if err != nil && !headBad {
			return err
		}
		// SQLite stores any type in any column: a ts_ms edited to text or a
		// real is reported as that row, not as a scan error.
		rows, err := tx.QueryContext(ctx, `SELECT seq, typeof(ts_ms) = 'integer', CAST(ts_ms AS INTEGER),
			CAST(device_id AS TEXT), CAST(action AS TEXT), CAST(target AS TEXT), CAST(details AS BLOB), prev_hash, hash
			FROM audit_log ORDER BY seq`)
		if err != nil {
			return fmt.Errorf("audit: read the log: %w", err)
		}
		defer func() { _ = rows.Close() }()
		lastSeq, lastHash := int64(0), make([]byte, sha256.Size)
		for rows.Next() {
			var r Row
			var prev, hash []byte
			var intTime bool
			if err := rows.Scan(&r.Seq, &intTime, &r.AtMs, &r.DeviceID, &r.Action, &r.Target, &r.Details, &prev, &hash); err != nil {
				return fmt.Errorf("audit: read the log: %w", err)
			}
			want := rowHash(r.Seq, r.AtMs, r.DeviceID, r.Action, r.Target, r.Details, lastHash)
			if !intTime || r.Seq != lastSeq+1 || !bytes.Equal(prev, lastHash) || !bytes.Equal(hash, want) {
				firstBad = r.Seq
				return nil
			}
			lastSeq, lastHash = r.Seq, hash
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("audit: read the log: %w", err)
		}
		switch {
		case headBad:
			firstBad = max(lastSeq, 1)
		case headSeq > lastSeq: // the newest rows were cut
			firstBad = lastSeq + 1
		case headSeq < lastSeq: // rows after the head, or the head was removed
			firstBad = headSeq + 1
		case !bytes.Equal(headHash, lastHash):
			firstBad = lastSeq
		}
		return nil
	})
	return firstBad, err
}

// List returns up to limit rows after afterSeq, oldest first.
func List(ctx context.Context, db *catalog.DB, afterSeq int64, limit int) ([]Row, error) {
	var out []Row
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT seq, ts_ms, device_id, action, target, details FROM audit_log WHERE seq > ? ORDER BY seq LIMIT ?", afterSeq, limit)
		if err != nil {
			return fmt.Errorf("audit: list: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r Row
			if err := rows.Scan(&r.Seq, &r.AtMs, &r.DeviceID, &r.Action, &r.Target, &r.Details); err != nil {
				return fmt.Errorf("audit: list: %w", err)
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// Writer appends events with AppendTx; it is the Auditor of package config.
type Writer struct{}

// AppendTx is the package's AppendTx.
func (Writer) AppendTx(ctx context.Context, tx *sql.Tx, e Event) error { return AppendTx(ctx, tx, e) }
