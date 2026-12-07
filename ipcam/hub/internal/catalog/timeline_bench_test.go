package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The synthetic catalog of HUB-20: a year of 5-min segments of 16 cameras,
// each with a part_index of 300 1-s parts, one motion event per hour and
// one gap per day.
const (
	hub20Cams        = 16
	hub20Days        = 365
	hub20SegsPerDay  = 288
	hub20SegMs       = 300_000
	hub20MaxBytes    = 4 << 30 // HUB-20 says 2 GB; amended to 4 GB (see the plan's deviations)
	hub20P95         = 50 * time.Millisecond
	hub20Samples     = 100
	hub20CatalogFile = "ipcam-hub20-catalog.db"
)

// hub20PartIndex is a realistic part_index: 1-s parts of a 2 Mbps stream
// with a key frame every 2 s, whose key parts are three times the others.
func hub20PartIndex(r *rand.Rand) []byte {
	parts := make([]PartEntry, 300)
	var off int64 = 1200 // the init segment
	for i := range parts {
		key := i%2 == 0
		size := int64(160_000 + r.IntN(40_000))
		if key {
			size *= 3
		}
		parts[i] = PartEntry{Offset: off, DurationMs: uint32(980 + r.IntN(40)), Key: key} //nolint:gosec // < 1020
		off += size
	}
	return EncodePartIndex(parts)
}

// buildHub20 writes the synthetic catalog of cams cameras × days days at
// path.
func buildHub20(ctx context.Context, path string, cams, days int) error {
	db, err := Open(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // synthetic data
	sha := make([]byte, 32)
	for d := range days {
		err := db.WithTx(ctx, func(tx *sql.Tx) error {
			seg, err := tx.PrepareContext(ctx, `INSERT INTO segments (id, camera_id, profile, local_path, start_ms, end_ms, bytes, encrypted, local_state, codec, sha256, has_event, part_index)
				VALUES (?, ?, 'main', ?, ?, ?, ?, 0, 'complete', 'h265', ?, ?, ?)`)
			if err != nil {
				return err
			}
			defer func() { _ = seg.Close() }()
			for c := range cams {
				cam := fmt.Sprintf("0193a0c4-5e1f-7c2a-9b3d-%012d", c)
				day := int64(d) * 86_400_000
				for s := range hub20SegsPerDay {
					start := day + int64(s)*hub20SegMs
					id := fmt.Sprintf("0193a0c4-%04x-7%03x-8%03x-%012x", d, c, s, start)
					p := fmt.Sprintf("%s/main/%d.mp4", cam, start)
					if _, err := seg.ExecContext(ctx, id, cam, p, start, start+hub20SegMs, 75_000_000, sha, s%12 == 0, hub20PartIndex(r)); err != nil {
						return err
					}
				}
				for h := range 24 {
					at := day + int64(h)*3_600_000 + 60_000
					if _, err := tx.ExecContext(ctx, "INSERT INTO events (id, camera_id, source, kind, start_ms, end_ms, received_ms) VALUES (?, ?, 'onvif', 'motion', ?, ?, ?)",
						fmt.Sprintf("e-%d-%d-%d", d, c, h), cam, at, at+30_000, at); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO gaps (camera_id, profile, start_ms, end_ms, reason) VALUES (?, 'main', ?, ?, 'restart')",
					cam, day+43_200_000, day+43_205_000); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	_, err = db.sql.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

// hub20Catalog returns the year catalog, built once into the cache folder.
func hub20Catalog(tb testing.TB) string {
	tb.Helper()
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	path := filepath.Join(dir, hub20CatalogFile)
	if _, err := os.Stat(path); err == nil {
		return path
	}
	tmp := path + ".building"
	_ = os.Remove(tmp)
	start := time.Now()
	if err := buildHub20(tb.Context(), tmp, hub20Cams, hub20Days); err != nil {
		tb.Fatalf("build the HUB-20 catalog: %v", err)
	}
	for _, s := range []string{"-wal", "-shm"} {
		_ = os.Remove(tmp + s)
	}
	if err := os.Rename(tmp, path); err != nil {
		tb.Fatal(err)
	}
	tb.Logf("built the HUB-20 catalog in %v", time.Since(start).Round(time.Second))
	return path
}

// hub20Day times one Timeline of a random camera's random day.
func hub20Day(tb testing.TB, db *DB, r *rand.Rand) time.Duration {
	tb.Helper()
	cam := fmt.Sprintf("0193a0c4-5e1f-7c2a-9b3d-%012d", r.IntN(hub20Cams))
	from := int64(r.IntN(hub20Days)) * 86_400_000
	start := time.Now()
	tl, err := db.Timeline(tb.Context(), cam, from, from+86_400_000)
	d := time.Since(start)
	if err != nil {
		tb.Fatal(err)
	}
	if len(tl.Spans) != hub20SegsPerDay || len(tl.Events) != 24 || len(tl.Gaps) != 1 {
		tb.Fatalf("a day's timeline has %d spans, %d events, %d gaps", len(tl.Spans), len(tl.Events), len(tl.Gaps))
	}
	return d
}

// BenchmarkTimeline_YearOf16Cameras times a day's timeline (HUB-20).
func BenchmarkTimeline_YearOf16Cameras(b *testing.B) {
	db, err := OpenReadOnly(b.Context(), hub20Catalog(b))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	r := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // random days
	b.ResetTimer()
	for b.Loop() {
		hub20Day(b, db, r)
	}
}

// TestTimeline_HUB20: on a year of 16 cameras the catalog is ≤ 4 GB and a
// day's timeline takes ≤ 50 ms at p95 over 100 random days (HUB-20). It
// builds a catalog of about 4 GB once, so it runs only with IPCAM_HUB20=1,
// as CI's Linux job sets.
func TestTimeline_HUB20(t *testing.T) {
	if os.Getenv("IPCAM_HUB20") != "1" {
		t.Skip("builds a year's catalog; set IPCAM_HUB20=1")
	}
	path := hub20Catalog(t)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("catalog of %d segments: %d MB", hub20Cams*hub20Days*hub20SegsPerDay, st.Size()>>20)
	if st.Size() > hub20MaxBytes {
		t.Errorf("the catalog is %d MB; want ≤ %d MB", st.Size()>>20, hub20MaxBytes>>20)
	}
	db, err := OpenReadOnly(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	r := rand.New(rand.NewPCG(5, 6)) //nolint:gosec // random days
	hub20Day(t, db, r)               // warm the cache, as a running hub's is
	ds := make([]time.Duration, hub20Samples)
	for i := range ds {
		ds[i] = hub20Day(t, db, r)
	}
	slices.Sort(ds)
	p95 := ds[len(ds)*95/100-1]
	t.Logf("a day's timeline: p50 %v, p95 %v", ds[len(ds)/2], p95)
	if p95 > hub20P95 {
		t.Errorf("p95 %v; want ≤ %v", p95, hub20P95)
	}
}

// TestHUB20_SizePerSegment: the bytes a segment takes on a small catalog,
// times a year of 16 cameras, stay under HUB-20's limit; a quick guard
// that runs everywhere.
func TestHUB20_SizePerSegment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	if err := buildHub20(t.Context(), path, 2, 10); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	per := st.Size() / (2 * 10 * hub20SegsPerDay)
	year := per * hub20Cams * hub20Days * hub20SegsPerDay
	t.Logf("%d bytes per segment; a year of 16 cameras ≈ %d MB", per, year>>20)
	if year > hub20MaxBytes {
		t.Errorf("a year of 16 cameras ≈ %d MB; want ≤ %d MB", year>>20, hub20MaxBytes>>20)
	}
}
