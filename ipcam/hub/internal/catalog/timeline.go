package catalog

import (
	"context"
	"database/sql"
	"fmt"
)

// TimelineSpan is a complete segment of a timeline, clipped to its range.
type TimelineSpan struct {
	ID, Path, Codec string
	StartMs, EndMs  int64 // clipped to the range
	SegStartMs      int64 // the segment's own start
	HasEvent        bool
}

// TimelineThumb is a thumbnail of a timeline.
type TimelineThumb struct {
	ID   string
	AtMs int64
}

// Timeline is what a camera's main stream has in a range (§8.5 step 1):
// its complete segments, its gaps (an open one ends at the range's end),
// its events and its thumbnails, each by start.
type Timeline struct {
	Spans  []TimelineSpan
	Gaps   []Gap
	Events []Event
	Thumbs []TimelineThumb
}

// timelineProfile is the recorded profile (§8.4 step 1).
const timelineProfile = "main"

// timelineLookbackMs is how far before a range the timeline looks for a
// segment that reaches into it, besides the last one that starts before.
const timelineLookbackMs = 3_600_000

// Timeline returns cam's timeline in [fromMs, toMs). Spans and gaps that
// start before fromMs or end after toMs are clipped, not dropped; a
// segment being evicted is already a 'deleted' gap. Each query reads a
// bounded range of an index (HUB-20).
func (db *DB) Timeline(ctx context.Context, cam string, fromMs, toMs int64) (Timeline, error) {
	var tl Timeline
	if toMs <= fromMs {
		return tl, nil
	}
	// The lower bound on start_ms keeps the scan to the range: the stream's
	// last segment that starts by fromMs, or an hour before it, whichever
	// is earlier (a clock jump may overlap two segments).
	var prev sql.NullInt64
	if err := db.sql.QueryRowContext(ctx, "SELECT max(start_ms) FROM segments WHERE camera_id = ? AND profile = ? AND start_ms <= ?",
		cam, timelineProfile, fromMs).Scan(&prev); err != nil {
		return tl, fmt.Errorf("catalog: timeline segments: %w", err)
	}
	lower := fromMs - timelineLookbackMs
	if prev.Valid {
		lower = min(lower, prev.Int64)
	}
	rows, err := db.sql.QueryContext(ctx, `SELECT id, local_path, codec, start_ms, end_ms, has_event FROM segments
		WHERE camera_id = ? AND profile = ? AND start_ms >= ? AND start_ms < ? AND end_ms > ? AND local_state = ?
		ORDER BY start_ms`, cam, timelineProfile, lower, toMs, fromMs, StateComplete)
	if err != nil {
		return tl, fmt.Errorf("catalog: timeline segments: %w", err)
	}
	for rows.Next() {
		var s TimelineSpan
		if err := rows.Scan(&s.ID, &s.Path, &s.Codec, &s.SegStartMs, &s.EndMs, &s.HasEvent); err != nil {
			_ = rows.Close()
			return tl, fmt.Errorf("catalog: timeline segments: %w", err)
		}
		s.StartMs, s.EndMs = max(s.SegStartMs, fromMs), min(s.EndMs, toMs)
		tl.Spans = append(tl.Spans, s)
	}
	if err := closeRows(rows); err != nil {
		return tl, fmt.Errorf("catalog: timeline segments: %w", err)
	}
	// An open gap (end_ms 0) reaches the range's end.
	rows, err = db.sql.QueryContext(ctx, `SELECT start_ms, end_ms, reason FROM gaps
		WHERE camera_id = ? AND profile = ? AND (end_ms > ? OR end_ms = 0) AND start_ms < ?
		ORDER BY start_ms, id`, cam, timelineProfile, fromMs, toMs)
	if err != nil {
		return tl, fmt.Errorf("catalog: timeline gaps: %w", err)
	}
	for rows.Next() {
		g := Gap{Cam: cam, Profile: timelineProfile}
		var reason string
		if err := rows.Scan(&g.StartMs, &g.EndMs, &reason); err != nil {
			_ = rows.Close()
			return tl, fmt.Errorf("catalog: timeline gaps: %w", err)
		}
		if g.EndMs == 0 || g.EndMs > toMs {
			g.EndMs = toMs
		}
		g.StartMs, g.Reason = max(g.StartMs, fromMs), GapReason(reason)
		tl.Gaps = append(tl.Gaps, g)
	}
	if err := closeRows(rows); err != nil {
		return tl, fmt.Errorf("catalog: timeline gaps: %w", err)
	}
	rows, err = db.sql.QueryContext(ctx, `SELECT id, camera_id, source, kind, start_ms, coalesce(end_ms, 0), received_ms FROM events
		WHERE camera_id = ? AND (end_ms > ? OR end_ms IS NULL) AND start_ms < ?
		ORDER BY start_ms, rowid`, cam, fromMs, toMs)
	if err != nil {
		return tl, fmt.Errorf("catalog: timeline events: %w", err)
	}
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.Cam, &e.Source, &e.Kind, &e.StartMs, &e.EndMs, &e.ReceivedMs); err != nil {
			_ = rows.Close()
			return tl, fmt.Errorf("catalog: timeline events: %w", err)
		}
		tl.Events = append(tl.Events, e)
	}
	if err := closeRows(rows); err != nil {
		return tl, fmt.Errorf("catalog: timeline events: %w", err)
	}
	rows, err = db.sql.QueryContext(ctx, "SELECT id, at_ms FROM thumbnails WHERE camera_id = ? AND at_ms >= ? AND at_ms < ? ORDER BY at_ms",
		cam, fromMs, toMs)
	if err != nil {
		return tl, fmt.Errorf("catalog: timeline thumbnails: %w", err)
	}
	for rows.Next() {
		var t TimelineThumb
		if err := rows.Scan(&t.ID, &t.AtMs); err != nil {
			_ = rows.Close()
			return tl, fmt.Errorf("catalog: timeline thumbnails: %w", err)
		}
		tl.Thumbs = append(tl.Thumbs, t)
	}
	if err := closeRows(rows); err != nil {
		return tl, fmt.Errorf("catalog: timeline thumbnails: %w", err)
	}
	return tl, nil
}

type closer interface {
	Close() error
	Err() error
}

func closeRows(r closer) error {
	if err := r.Err(); err != nil {
		_ = r.Close()
		return err
	}
	return r.Close()
}

// EventsBetween lists the motion events of cam (every camera when cam is
// "") that overlap [fromMs, toMs), newest first, from the offset-th, at
// most limit.
func (db *DB) EventsBetween(ctx context.Context, cam string, fromMs, toMs int64, offset, limit int) ([]Event, error) {
	q := `SELECT id, camera_id, source, kind, start_ms, coalesce(end_ms, 0), received_ms FROM events
		WHERE (end_ms > ? OR end_ms IS NULL) AND start_ms < ?`
	args := []any{fromMs, toMs}
	if cam != "" {
		q += " AND camera_id = ?"
		args = append(args, cam)
	}
	q += " ORDER BY start_ms DESC, rowid DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)
	rows, err := db.sql.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: events: %w", err)
	}
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.Cam, &e.Source, &e.Kind, &e.StartMs, &e.EndMs, &e.ReceivedMs); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("catalog: events: %w", err)
		}
		out = append(out, e)
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("catalog: events: %w", err)
	}
	return out, nil
}

// EventByID returns the event id; sql.ErrNoRows wrapped when there is none.
func (db *DB) EventByID(ctx context.Context, id string) (Event, error) {
	var e Event
	err := db.sql.QueryRowContext(ctx, "SELECT id, camera_id, source, kind, start_ms, coalesce(end_ms, 0), received_ms FROM events WHERE id = ?", id).
		Scan(&e.ID, &e.Cam, &e.Source, &e.Kind, &e.StartMs, &e.EndMs, &e.ReceivedMs)
	if err != nil {
		return Event{}, fmt.Errorf("catalog: event %s: %w", id, err)
	}
	return e, nil
}
