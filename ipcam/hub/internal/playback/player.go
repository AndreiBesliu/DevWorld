package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// The player's limits (§8.5 step 5, the plan's Global Constraints).
const (
	// MaxPerSession and MaxOpen bound the open playbacks of a session and
	// of the hub.
	MaxPerSession = 4
	MaxOpen       = 8
	// idleAfter closes a playback that had no call for that long.
	idleAfter = 2 * time.Minute
	// window is how much a playlist covers from its first segment: the
	// client opens another playback where an ended one stops.
	window = time.Hour
	// profile is the recorded stream (§8.4 step 1).
	profile = "main"
	// openPrefix and segPrefix start the URIs of the open segment and of a
	// closed one.
	openPrefix = "open/"
	segPrefix  = "seg/"
)

// The player's errors.
var (
	ErrPlaybackNotFound = errors.New("playback: no such playback or URI")
	ErrNothingRecorded  = errors.New("playback: nothing recorded from that time")
	ErrTooMany          = errors.New("playback: too many open playbacks")
	ErrSegmentGone      = errors.New("playback: the segment is no longer on the disk")
)

// Deps are what a Player reads.
type Deps struct {
	Catalog *catalog.DB
	RecDir  string // <data>/rec
	Now     func() time.Time
	Log     *slog.Logger
}

// Player serves the open playbacks (§8.5 steps 2-5): their playlists,
// built from the catalog and the open segment, and their byte ranges,
// read only from files their playlists named.
type Player struct {
	d  Deps
	mu sync.Mutex
	pb map[string]*playbackState
}

// playbackState is an open playback.
type playbackState struct {
	id, session, cam string
	fromMs, toMs     int64 // the playlist's window
	lastUse          time.Time
	// files are the files the playlists named, by URI: a closed segment's
	// path, or the open one's final path (its .part until it completes).
	files map[string]string
}

// NewPlayer returns a player.
func NewPlayer(d Deps) *Player {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	return &Player{d: d, pb: map[string]*playbackState{}}
}

// Opened is what Open returns.
type Opened struct {
	ID, Playlist   string
	StartOffset    time.Duration
	FromMs, ToMs   int64 // the playlist's window
	SegmentStartMs int64
}

// Open opens a playback of cam's main stream for session from at: its
// playlist starts at the segment that holds at, or at the next one when at
// falls in a gap.
func (p *Player) Open(ctx context.Context, session, cam string, at time.Time) (Opened, error) {
	p.mu.Lock()
	n, ns := len(p.pb), 0
	for _, pb := range p.pb {
		if pb.session == session {
			ns++
		}
	}
	p.mu.Unlock()
	if n >= MaxOpen || ns >= MaxPerSession {
		return Opened{}, ErrTooMany
	}
	atMs := at.UnixMilli()
	segs, err := p.segments(ctx, cam, atMs, atMs+window.Milliseconds(), map[string]string{})
	if err != nil {
		return Opened{}, err
	}
	if len(segs.list) == 0 {
		return Opened{}, ErrNothingRecorded
	}
	from := segs.list[0].StartMs
	pb := &playbackState{id: uuid.NewString(), session: session, cam: cam, fromMs: from, toMs: from + window.Milliseconds(),
		lastUse: p.d.Now(), files: map[string]string{}}
	playlist, _, err := p.build(ctx, pb)
	if err != nil {
		return Opened{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n, ns = len(p.pb), 0
	for _, o := range p.pb {
		if o.session == session {
			ns++
		}
	}
	if n >= MaxOpen || ns >= MaxPerSession {
		return Opened{}, ErrTooMany
	}
	p.pb[pb.id] = pb
	return Opened{ID: pb.id, Playlist: playlist, StartOffset: time.Duration(max(0, atMs-from)) * time.Millisecond,
		FromMs: pb.fromMs, ToMs: pb.toMs, SegmentStartMs: from}, nil
}

// get returns the playback id of session and marks it used.
func (p *Player) get(id, session string) (*playbackState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pb, ok := p.pb[id]
	if !ok || pb.session != session {
		return nil, ErrPlaybackNotFound
	}
	pb.lastUse = p.d.Now()
	return pb, nil
}

// Playlist returns the playback's playlist as it is now, and whether it
// ended (nothing more will be added).
func (p *Player) Playlist(ctx context.Context, id, session string) (string, bool, error) {
	pb, err := p.get(id, session)
	if err != nil {
		return "", false, err
	}
	return p.build(ctx, pb)
}

// build makes pb's playlist and adds its URIs to pb's files.
func (p *Player) build(ctx context.Context, pb *playbackState) (string, bool, error) {
	files := map[string]string{}
	segs, err := p.segments(ctx, pb.cam, pb.fromMs, pb.toMs, files)
	if err != nil {
		return "", false, err
	}
	ended := !segs.open && pb.toMs <= p.d.Now().UnixMilli()
	p.mu.Lock()
	for uri, f := range files {
		pb.files[uri] = f
	}
	p.mu.Unlock()
	return RenderPlaylist(segs.list, ended), ended, nil
}

// segmentList is a window's segments and whether the last is open.
type segmentList struct {
	list []PlaylistSegment
	open bool
}

// segments returns cam's segments that hold or follow fromMs and start
// before toMs: the closed ones from the catalog, then the open one, and
// adds their files to files.
func (p *Player) segments(ctx context.Context, cam string, fromMs, toMs int64, files map[string]string) (segmentList, error) {
	var out segmentList
	tl, err := p.d.Catalog.Timeline(ctx, cam, fromMs, toMs)
	if err != nil {
		return out, err
	}
	lastEnd := int64(0)
	for _, sp := range tl.Spans {
		s, path, err := p.closedSegment(ctx, sp)
		if errors.Is(err, fs.ErrNotExist) {
			continue // evicted meanwhile: a gap
		}
		if err != nil {
			p.d.Log.Warn("playback: a segment is unreadable", slog.String("segment_id", sp.ID), slog.String("error", err.Error()))
			continue
		}
		out.list = append(out.list, s)
		files[s.URI] = path
		lastEnd = sp.EndMs
	}
	s, final, err := p.openSegment(cam, p.d.Now())
	switch {
	case errors.Is(err, ErrNoOpenSegment):
	case err != nil:
		p.d.Log.Debug("playback: the open segment is unreadable", slog.String("camera_id", cam), slog.String("error", err.Error()))
	case s.StartMs < toMs && s.StartMs+s.DurationMs() > fromMs && s.StartMs >= lastEnd-gapToleranceMs:
		out.list = append(out.list, s)
		out.open = true
		files[s.URI] = final
	}
	return out, nil
}

// closedSegment is a complete segment's playlist segment, from its index,
// or from its file when it is not indexed yet; and its file's path.
func (p *Player) closedSegment(ctx context.Context, sp catalog.TimelineSpan) (PlaylistSegment, string, error) {
	return readClosed(ctx, p.d.Catalog, p.d.RecDir, sp)
}

// readClosed is closedSegment for the segments under recDir.
func readClosed(ctx context.Context, db *catalog.DB, recDir string, sp catalog.TimelineSpan) (PlaylistSegment, string, error) {
	abs, err := recPath(recDir, sp.Path)
	if err != nil {
		return PlaylistSegment{}, "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return PlaylistSegment{}, "", err
	}
	uri := segPrefix + sp.ID
	idx, err := db.GetSegmentIndex(ctx, sp.Path)
	if err == nil && len(idx.Parts) > 0 {
		s, err := SegmentFromIndex(uri, sp.SegStartMs, info.Size(), idx)
		return s, abs, err
	}
	f, err := openShared(abs)
	if err != nil {
		return PlaylistSegment{}, "", err
	}
	defer func() { _ = f.Close() }()
	s, err := SegmentFromFile(uri, sp.SegStartMs, f, info.Size())
	return s, abs, err
}

// recPath is a catalog path's file under recDir.
func recPath(recDir, rel string) (string, error) {
	local := filepath.FromSlash(rel)
	if !filepath.IsLocal(local) {
		return "", fmt.Errorf("playback: a segment path outside rec/: %w", fs.ErrInvalid)
	}
	return filepath.Join(recDir, local), nil
}

// openSegment is the playlist segment of cam's open segment: its whole
// parts. final is the path it will have once complete.
func (p *Player) openSegment(cam string, now time.Time) (PlaylistSegment, string, error) {
	if !filepath.IsLocal(cam) || strings.ContainsAny(cam, `/\`) {
		return PlaylistSegment{}, "", ErrNoOpenSegment
	}
	partPath, err := newestPart(filepath.Join(p.d.RecDir, cam, profile), now.UTC())
	if err != nil {
		return PlaylistSegment{}, "", err
	}
	if strings.HasSuffix(partPath, agePart) {
		return PlaylistSegment{}, "", errors.New("playback: an encrypted open segment") // Phase 1 records in clear
	}
	start, ok := nameStart(partPath)
	if !ok {
		return PlaylistSegment{}, "", fmt.Errorf("playback: an open segment's name: %w", fs.ErrInvalid)
	}
	f, err := openShared(partPath)
	if err != nil {
		return PlaylistSegment{}, "", stripPath(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return PlaylistSegment{}, "", stripPath(err)
	}
	uri := openPrefix + strconv.FormatInt(start.UnixMicro(), 10)
	s, err := SegmentFromFile(uri, start.UnixMilli(), f, info.Size())
	return s, strings.TrimSuffix(partPath, ".part"), err
}

// nameStart is the start of a segment file named <day>/<HHMMSS>_<µs>.mp4
// (.part), in UTC (MTX-4).
func nameStart(p string) (time.Time, bool) {
	day := filepath.Base(filepath.Dir(p))
	name := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(p), ".part"), ".mp4")
	hms, micros, ok := strings.Cut(name, "_")
	if !ok || len(hms) != 6 || len(micros) != 6 {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006-01-02 150405.000000", day+" "+hms+"."+micros, time.UTC)
	return t, err == nil
}

// ReadRange writes the bytes [off, off+n) of the file that the playback's
// playlist named uri to w, fewer at the file's end, and returns how many.
// A URI the playlists never named is not found: no URI is joined to a
// path.
func (p *Player) ReadRange(ctx context.Context, id, session, uri string, off, n int64, w io.Writer) (int64, error) {
	pb, err := p.get(id, session)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	file, ok := pb.files[uri]
	p.mu.Unlock()
	if !ok || path.Clean(uri) != uri {
		return 0, ErrPlaybackNotFound
	}
	f, err := openShared(file)
	if errors.Is(err, fs.ErrNotExist) && strings.HasPrefix(uri, openPrefix) {
		f, err = openShared(file + ".part") // not complete yet
	}
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrSegmentGone
	}
	if err != nil {
		return 0, stripPath(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, stripPath(err)
	}
	if off >= info.Size() {
		return 0, nil
	}
	n = min(n, info.Size()-off)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	written, err := io.Copy(w, io.NewSectionReader(f, off, n))
	if err != nil {
		return written, err
	}
	return written, nil
}

// Close closes a playback of session.
func (p *Player) Close(id, session string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	pb, ok := p.pb[id]
	if !ok || pb.session != session {
		return ErrPlaybackNotFound
	}
	delete(p.pb, id)
	return nil
}

// CloseSession closes the playbacks of a session that ended.
func (p *Player) CloseSession(session string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, pb := range p.pb {
		if pb.session == session {
			delete(p.pb, id)
		}
	}
}

// closeIdle closes the playbacks idle since before now - idleAfter.
func (p *Player) closeIdle(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, pb := range p.pb {
		if now.Sub(pb.lastUse) >= idleAfter {
			delete(p.pb, id)
		}
	}
}

// Run closes idle playbacks until ctx is done.
func (p *Player) Run(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.closeIdle(p.d.Now())
		}
	}
}

// OpenCount counts the open playbacks (tests, diagnostics).
func (p *Player) OpenCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pb)
}

// OpenSpan is the time cam's open segment covers with whole parts: ok is
// false when it has none, or its parts cannot be read yet.
func (p *Player) OpenSpan(cam string) (startMs, endMs int64, ok bool) {
	s, _, err := p.openSegment(cam, p.d.Now())
	if err != nil {
		return 0, 0, false
	}
	return s.StartMs, s.StartMs + s.DurationMs(), true
}
