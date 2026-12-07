package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/pion/webrtc/v4"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	rtcv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/rtc/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/playback"
)

// e2eBulk is a bulk channel the hub opened, and its bytes.
type e2eBulk struct {
	dc   *webrtc.DataChannel
	data []byte
}

// onBulk collects the bytes of the hub's bulk channels.
func (c *e2eClient) onBulk(dc *webrtc.DataChannel) {
	if !strings.HasPrefix(dc.Label(), "bulk/") {
		return
	}
	b := &e2eBulk{dc: dc}
	c.mu.Lock()
	c.bulks[dc.Label()] = b
	c.mu.Unlock()
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		c.mu.Lock()
		b.data = append(b.data, m.Data...)
		c.mu.Unlock()
	})
}

// start opens a call with one request message and returns its id.
func (c *e2eClient) start(t *testing.T, procedure string, req proto.Message) uint64 {
	t.Helper()
	c.nextID++
	id := c.nextID
	b, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*rtcv1.Frame{
		{CallId: id, Body: &rtcv1.Frame_Open{Open: &rtcv1.CallOpen{Procedure: procedure}}},
		{CallId: id, Body: &rtcv1.Frame_Message{Message: b}},
		{CallId: id, Body: &rtcv1.Frame_HalfClose{HalfClose: &rtcv1.HalfClose{}}},
	} {
		fb, err := proto.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.dc.Send(fb); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// wait waits for call id's close and returns its whole messages.
func (c *e2eClient) wait(t *testing.T, id uint64) ([][]byte, *commonv1.Status) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		fs := c.frames[id]
		c.mu.Unlock()
		var msgs [][]byte
		var cur []byte
		for _, f := range fs {
			if cl := f.GetClose(); cl != nil {
				return msgs, cl.GetStatus()
			}
			cur = append(cur, f.GetMessage()...)
			if !f.GetContinued() {
				msgs = append(msgs, cur)
				cur = nil
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("call %d did not close in 30 s", id)
	return nil, nil
}

// bulk waits for n bytes on call id's bulk channel and closes it, as the
// app does once it has them all.
func (c *e2eClient) bulk(t *testing.T, id uint64, n int64) []byte {
	t.Helper()
	label := "bulk/" + strconv.FormatUint(id, 10)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		b := c.bulks[label]
		var got []byte
		if b != nil && int64(len(b.data)) >= n {
			got = append([]byte(nil), b.data...)
		}
		c.mu.Unlock()
		if got != nil {
			_ = b.dc.Close()
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("%s: fewer than %d bytes", label, n)
	return nil
}

// readRange reads a range of a playback's URI on a bulk channel.
func (c *e2eClient) readRange(t *testing.T, pb, uri string, off, n int64) []byte {
	t.Helper()
	id := c.start(t, hubv1connect.PlaybackServiceReadRangeProcedure, &hubv1.ReadRangeRequest{PlaybackId: pb, Uri: uri, Offset: off, Length: n})
	msgs, st := c.wait(t, id)
	if st.GetCode() != 0 || len(msgs) != 1 {
		t.Fatalf("ReadRange %s %d@%d: %v", uri, n, off, st)
	}
	res := &hubv1.ReadRangeResponse{}
	if err := proto.Unmarshal(msgs[0], res); err != nil {
		t.Fatal(err)
	}
	if res.GetLength() == 0 {
		return nil
	}
	return c.bulk(t, id, res.GetLength())
}

// playbackHub is a recording hub with a paired viewer that said Hello.
type playbackHub struct {
	*recordingHub
	c *e2eClient
}

func startPlaybackHub(t *testing.T) *playbackHub {
	t.Helper()
	r := startRecordingHub(t)
	lan := newLanClient(r.ports.LAN)
	d := newDevice(t)
	if err := d.pair(t, lan, r.data); err != nil {
		t.Fatalf("PairDevice: %v", err)
	}
	c := d.connect(t, lan, 1)
	c.hello(t, d)
	return &playbackHub{recordingHub: r, c: c}
}

// segments are the camera's closed main segments, oldest first.
func (r *recordingHub) segments(t *testing.T) []catalog.Segment {
	t.Helper()
	cat := r.catalogOf(t)
	defer func() { _ = cat.Close() }()
	segs, err := cat.Segments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var out []catalog.Segment
	for _, s := range segs {
		if s.Cam == r.camID && s.Profile == "main" && s.State == catalog.StateComplete {
			out = append(out, s)
		}
	}
	return out
}

// fileOf reads the file a playlist URI names: a closed segment's by its
// id, the open one's by its start (its .part until it completes).
func (r *recordingHub) fileOf(t *testing.T, uri string) []byte {
	t.Helper()
	var paths []string
	if id, ok := strings.CutPrefix(uri, "seg/"); ok {
		for _, s := range r.segments(t) {
			if s.ID == id {
				paths = append(paths, filepath.Join(r.data, "rec", filepath.FromSlash(s.Path)))
			}
		}
	} else if us, ok := strings.CutPrefix(uri, "open/"); ok {
		n, err := strconv.ParseInt(us, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		at := time.UnixMicro(n).UTC()
		p := filepath.Join(r.data, "rec", r.camID, "main", at.Format(time.DateOnly), fmt.Sprintf("%s_%06d.mp4", at.Format("150405"), at.Nanosecond()/1000))
		paths = append(paths, p, p+".part")
	}
	for _, p := range paths {
		if b, err := os.ReadFile(p); err == nil { //nolint:gosec // G304: the test's data folder
			return b
		}
	}
	t.Fatalf("no file for %s", uri)
	return nil
}

var (
	mapLine  = regexp.MustCompile(`#EXT-X-MAP:URI="([^"]+)",BYTERANGE="(\d+)@0"`)
	partLine = regexp.MustCompile(`#EXT-X-BYTERANGE:(\d+)@(\d+)\n(\S+)\n`)
)

// firstPart is a playlist's first init and part: the URI and the ranges.
func firstPart(t *testing.T, playlist string) (uri string, initLen, partOff, partLen int64) {
	t.Helper()
	m, p := mapLine.FindStringSubmatch(playlist), partLine.FindStringSubmatch(playlist)
	if m == nil || p == nil {
		t.Fatalf("no part in %q", playlist)
	}
	initLen, _ = strconv.ParseInt(m[2], 10, 64)
	partLen, _ = strconv.ParseInt(p[1], 10, 64)
	partOff, _ = strconv.ParseInt(p[2], 10, 64)
	return m[1], initLen, partOff, partLen
}

func (h *playbackHub) open(t *testing.T, at time.Time) *hubv1.OpenPlaybackResponse {
	t.Helper()
	res := &hubv1.OpenPlaybackResponse{}
	if st := h.c.call(t, hubv1connect.PlaybackServiceOpenPlaybackProcedure,
		&hubv1.OpenPlaybackRequest{CameraId: h.camID, At: timestamppb.New(at)}, res); st.GetCode() != 0 {
		t.Fatalf("OpenPlayback at %v: %v", at, st)
	}
	return res
}

func (h *playbackHub) closePlayback(t *testing.T, id string) {
	t.Helper()
	if st := h.c.call(t, hubv1connect.PlaybackServiceClosePlaybackProcedure, &hubv1.ClosePlaybackRequest{PlaybackId: id}, nil); st.GetCode() != 0 {
		t.Fatalf("ClosePlayback: %v", st)
	}
}

// TestE2E_TimelineAfterRecording (F1-05 Task 9): once a camera recorded
// and then went offline, its timeline shows the spans, thumbnails and one
// camera_offline gap.
func TestE2E_TimelineAfterRecording(t *testing.T) {
	r := startRecordingHub(t)
	cat := hubv1connect.NewCatalogServiceClient(http.DefaultClient, "http://"+r.addr)
	timeline := func() *hubv1.GetTimelineResponse {
		now := time.Now()
		res, err := cat.GetTimeline(t.Context(), connect.NewRequest(&hubv1.GetTimelineRequest{CameraId: r.camID,
			Range: &commonv1.TimeRange{Start: timestamppb.New(now.Add(-10 * time.Minute)), End: timestamppb.New(now.Add(time.Minute))}}))
		if err != nil {
			t.Fatalf("GetTimeline: %v", err)
		}
		return res.Msg
	}
	waitFor(t, 60*time.Second, "two spans and a thumbnail", func() bool {
		tl := timeline()
		return len(tl.GetSpans()) >= 2 && len(tl.GetThumbnails()) >= 1
	})
	r.sim.Close()
	waitFor(t, 60*time.Second, "a camera_offline gap", func() bool {
		for _, g := range timeline().GetGaps() {
			if g.GetReason() == hubv1.GapReason_GAP_REASON_CAMERA_OFFLINE {
				return true
			}
		}
		return false
	})
	thumb, err := cat.GetThumbnail(t.Context(), connect.NewRequest(&hubv1.GetThumbnailRequest{CameraId: r.camID, At: timestamppb.Now()}))
	if err != nil || !bytes.HasPrefix(thumb.Msg.GetJpeg(), []byte{0xff, 0xd8}) {
		t.Fatalf("GetThumbnail: %v", err)
	}
}

// TestE2E_PlaybackSeek (F1-05 Review Focus 1): 20 random seeks, each an
// open, its init and first part read on bulk channels in at most 1.5 s;
// the bytes are the files' and parse as fMP4.
func TestE2E_PlaybackSeek(t *testing.T) {
	h := startPlaybackHub(t)
	waitFor(t, 90*time.Second, "six indexed segments", func() bool { return h.indexedSegments(t) >= 6 })
	segs := h.segments(t)
	from, to := segs[0].StartMs, segs[len(segs)-1].EndMs
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a test's seeks
	var worst time.Duration
	for i := range 20 {
		at := time.UnixMilli(from + rng.Int64N(to-from))
		start := time.Now()
		o := h.open(t, at)
		uri, initLen, partOff, partLen := firstPart(t, o.GetPlaylist())
		init := h.c.readRange(t, o.GetPlaybackId(), uri, 0, initLen)
		part := h.c.readRange(t, o.GetPlaybackId(), uri, partOff, partLen)
		took := time.Since(start)
		worst = max(worst, took)
		if took > 1500*time.Millisecond {
			t.Errorf("seek %d to %v: first frame after %v; want at most 1.5 s", i, at, took)
		}
		file := h.fileOf(t, uri)
		if !bytes.Equal(init, file[:initLen]) || !bytes.Equal(part, file[partOff:partOff+partLen]) {
			t.Fatalf("seek %d: the bytes differ from %s", i, uri)
		}
		in, err := playback.ReadInit(bytes.NewReader(file), int64(len(file)))
		if err != nil {
			t.Fatalf("seek %d: %v", i, err)
		}
		if in.Codec != "h264" {
			t.Fatalf("seek %d: codec %q", i, in.Codec)
		}
		h.closePlayback(t, o.GetPlaybackId())
	}
	t.Logf("slowest first frame: %v", worst.Round(time.Millisecond))
}

// TestE2E_PlaybackLiveEdge (F1-05 Task 9): a playback opened 5 s ago has no
// end, and its playlist grows while recording goes on.
func TestE2E_PlaybackLiveEdge(t *testing.T) {
	h := startPlaybackHub(t)
	waitFor(t, 60*time.Second, "an indexed segment", func() bool { return h.indexedSegments(t) >= 1 })
	o := h.open(t, time.Now().Add(-5*time.Second))
	before := strings.Count(o.GetPlaylist(), "#EXTINF")
	if strings.Contains(o.GetPlaylist(), "#EXT-X-ENDLIST") {
		t.Fatal("a playlist at the live edge has an end")
	}
	waitFor(t, 20*time.Second, "the playlist grows", func() bool {
		res := &hubv1.GetPlaylistResponse{}
		if st := h.c.call(t, hubv1connect.PlaybackServiceGetPlaylistProcedure, &hubv1.GetPlaylistRequest{PlaybackId: o.GetPlaybackId()}, res); st.GetCode() != 0 {
			t.Fatalf("GetPlaylist: %v", st)
		}
		return !res.GetEnded() && strings.Count(res.GetPlaylist(), "#EXTINF") > before
	})
}

// TestE2E_Export (F1-05 Review Focus 3): an interval across two segments
// is exported, downloaded on a bulk channel, and passes ffprobe.
func TestE2E_Export(t *testing.T) {
	h := startPlaybackHub(t)
	waitFor(t, 60*time.Second, "three indexed segments", func() bool { return h.indexedSegments(t) >= 3 })
	segs := h.segments(t)
	from := segs[0].EndMs - 1500
	to := segs[1].StartMs + 1500
	created := &hubv1.CreateExportResponse{}
	if st := h.c.call(t, hubv1connect.ExportServiceCreateExportProcedure, &hubv1.CreateExportRequest{CameraId: h.camID,
		Range: &hubv1.CreateExportRequest_Interval{Interval: &commonv1.TimeRange{
			Start: timestamppb.New(time.UnixMilli(from)), End: timestamppb.New(time.UnixMilli(to))}}}, created); st.GetCode() != 0 {
		t.Fatalf("CreateExport: %v\n%s", st, h.stderr.String())
	}
	msgs, st := h.c.wait(t, h.c.start(t, hubv1connect.ExportServiceWatchExportProcedure, &hubv1.WatchExportRequest{ExportId: created.GetExportId()}))
	if st.GetCode() != 0 || len(msgs) == 0 {
		t.Fatalf("WatchExport: %v", st)
	}
	last := &hubv1.WatchExportResponse{}
	if err := proto.Unmarshal(msgs[len(msgs)-1], last); err != nil {
		t.Fatal(err)
	}
	if last.GetState() != hubv1.ExportState_EXPORT_STATE_DONE {
		t.Fatalf("export %v", last)
	}
	id := h.c.start(t, hubv1connect.ExportServiceDownloadExportProcedure, &hubv1.DownloadExportRequest{ExportId: created.GetExportId()})
	b := h.c.bulk(t, id, int64(last.GetBytesWritten())) //nolint:gosec // G115: a small file
	if _, st := h.c.wait(t, id); st.GetCode() != 0 {
		t.Fatalf("DownloadExport: %v", st)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		if os.Getenv("IPCAM_REQUIRE_FFPROBE") == "1" {
			t.Fatal("ffprobe is required")
		}
		t.Skip("no ffprobe")
	}
	path := filepath.Join(t.TempDir(), last.GetFileName())
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-v", "error", "-show_entries", "stream=codec_type,codec_name,duration", "-of", "json", path}
	out, err := exec.CommandContext(t.Context(), ffprobe, args...).Output() //nolint:gosec // G204: the test's
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var probe struct {
		Streams []struct {
			Type     string `json:"codec_type"`
			Codec    string `json:"codec_name"`
			Duration string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		t.Fatal(err)
	}
	actual := last.GetActual()
	want := actual.GetEnd().AsTime().Sub(actual.GetStart().AsTime()).Seconds()
	for _, s := range probe.Streams {
		if s.Type != "video" {
			continue
		}
		d, err := strconv.ParseFloat(s.Duration, 64)
		if s.Codec != "h264" || err != nil || d < want-1 || d > want+1 {
			t.Fatalf("video %s, %q s; want h264, %.1f ±1 s", s.Codec, s.Duration, want)
		}
		return
	}
	t.Fatalf("no video stream: %s", out)
}
