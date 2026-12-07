package rpc

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/playback"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/recorder"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/session"
)

// pbT0 is the fixtures' first segment's start.
const pbT0 = 1_796_140_800_000

// recordSegment writes cam's segment of parts 1-s parts (12 samples of
// payload bytes each) from ms under recDir, its row and its index, and
// returns its file's bytes and rel path.
func recordSegment(t *testing.T, db *catalog.DB, recDir, cam string, ms int64, parts, payload int) ([]byte, string) {
	t.Helper()
	var buf seekablebuffer.Buffer
	h264 := &codecs.H264{
		SPS: []byte{0x67, 0x42, 0xc0, 0x28, 0xd9, 0x00, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc9, 0x20},
		PPS: []byte{0x08, 0x06, 0x07, 0x08},
	}
	if err := (&fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: 90000, Codec: h264}}}).Marshal(&buf); err != nil {
		t.Fatal(err)
	}
	var bt uint64
	for p := range parts {
		v := &fmp4.PartTrack{ID: 1, BaseTime: bt}
		for s := range 12 {
			v.Samples = append(v.Samples, &fmp4.Sample{Duration: 7500, IsNonSyncSample: s != 0, Payload: bytes.Repeat([]byte{byte(p + s)}, payload)})
			bt += 7500
		}
		if err := (&fmp4.Part{SequenceNumber: uint32(p), Tracks: []*fmp4.PartTrack{v}}).Marshal(&buf); err != nil { //nolint:gosec // small
			t.Fatal(err)
		}
	}
	data := buf.Bytes()
	at := time.UnixMilli(ms).UTC()
	rel := fmt.Sprintf("%s/main/%s/%s_%06d.mp4", cam, at.Format(time.DateOnly), at.Format("150405"), at.Nanosecond()/1000)
	abs := filepath.Join(recDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.PutSegment(t.Context(), catalog.Segment{Cam: cam, Profile: "main", Path: rel, StartMs: ms, EndMs: ms + int64(parts)*1000,
		Bytes: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	idx, err := recorder.IndexSegment(abs)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetSegmentIndex(t.Context(), rel, idx); err != nil {
		t.Fatal(err)
	}
	return data, rel
}

// pbFixture is a hub served over HTTP with a player and a thumbnails'
// directory.
type pbFixture struct {
	db        *catalog.DB
	recDir    string
	thumbsDir string
	pb        hubv1connect.PlaybackServiceClient
	cat       hubv1connect.CatalogServiceClient
	now       time.Time
}

func newPBFixture(t *testing.T) *pbFixture {
	t.Helper()
	dir := t.TempDir()
	db, err := catalog.Open(t.Context(), filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := &pbFixture{db: db, recDir: filepath.Join(dir, "rec"), thumbsDir: filepath.Join(dir, "thumbs"), now: time.UnixMilli(pbT0 + 2*3_600_000).UTC()}
	now := func() time.Time { return f.now }
	p := playback.NewPlayer(playback.Deps{Catalog: db, RecDir: f.recDir, Now: now})
	srv := httptest.NewServer(New(Deps{HubID: testHubID, StartedAt: started, Catalog: db, Playback: p, ThumbsDir: f.thumbsDir, Now: now}))
	t.Cleanup(srv.Close)
	f.pb = hubv1connect.NewPlaybackServiceClient(srv.Client(), srv.URL)
	f.cat = hubv1connect.NewCatalogServiceClient(srv.Client(), srv.URL)
	return f
}

// wrongNotFound reports whether err is anything but not_found with reason.
func wrongNotFound(t *testing.T, err error, reason commonv1.ErrorReason) bool {
	t.Helper()
	code, info := reasonOf(t, err)
	return code != connect.CodeNotFound || info.GetReason() != reason
}

// TestPlayback_AuditedOpen: an open is audited as playback.open with the
// playlist's span; its playlist names the segment; a range is not served
// outside a session; a closed playback is not found; a time with nothing
// recorded is NOTHING_RECORDED.
func TestPlayback_AuditedOpen(t *testing.T) {
	f := newPBFixture(t)
	recordSegment(t, f.db, f.recDir, recCam, pbT0, 5, 200)
	open, err := f.pb.OpenPlayback(t.Context(), connect.NewRequest(&hubv1.OpenPlaybackRequest{CameraId: recCam, At: timestamppb.New(time.UnixMilli(pbT0 + 2000))}))
	if err != nil {
		t.Fatal(err)
	}
	if open.Msg.GetStartOffset().AsDuration() != 2*time.Second || !bytes.Contains([]byte(open.Msg.GetPlaylist()), []byte("#EXT-X-MAP")) {
		t.Fatalf("opened %v", open.Msg)
	}
	var target string
	var details []byte
	if err := f.db.WithTx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), "SELECT target, details FROM audit_log WHERE action = 'playback.open'").Scan(&target, &details)
	}); err != nil || target != recCam || len(details) == 0 {
		t.Fatalf("audit: %q %d bytes, %v", target, len(details), err)
	}
	id := open.Msg.GetPlaybackId()
	pl, err := f.pb.GetPlaylist(t.Context(), connect.NewRequest(&hubv1.GetPlaylistRequest{PlaybackId: id}))
	if err != nil || !pl.Msg.GetEnded() {
		t.Fatalf("playlist %v, %v", pl, err)
	}
	_, err = f.pb.ReadRange(t.Context(), connect.NewRequest(&hubv1.ReadRangeRequest{PlaybackId: id, Uri: firstURI(t, pl.Msg.GetPlaylist()), Offset: 0, Length: 100}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("a range outside a session: %v", err)
	}
	_, err = f.pb.ReadRange(t.Context(), connect.NewRequest(&hubv1.ReadRangeRequest{PlaybackId: id, Uri: "../../catalog.db", Length: 100}))
	if wrongNotFound(t, err, commonv1.ErrorReason_ERROR_REASON_PLAYBACK_NOT_FOUND) {
		t.Fatalf("a URI outside the playlist: %v", err)
	}
	if _, err := f.pb.ClosePlayback(t.Context(), connect.NewRequest(&hubv1.ClosePlaybackRequest{PlaybackId: id})); err != nil {
		t.Fatal(err)
	}
	_, err = f.pb.GetPlaylist(t.Context(), connect.NewRequest(&hubv1.GetPlaylistRequest{PlaybackId: id}))
	if wrongNotFound(t, err, commonv1.ErrorReason_ERROR_REASON_PLAYBACK_NOT_FOUND) {
		t.Fatalf("a closed playback: %v", err)
	}
	_, err = f.pb.OpenPlayback(t.Context(), connect.NewRequest(&hubv1.OpenPlaybackRequest{CameraId: recCam, At: timestamppb.New(time.UnixMilli(pbT0 + 10*3_600_000))}))
	if wrongNotFound(t, err, commonv1.ErrorReason_ERROR_REASON_NOTHING_RECORDED) {
		t.Fatalf("nothing recorded: %v", err)
	}
}

var byteRange = regexp.MustCompile(`#EXT-X-BYTERANGE:(\d+)@(\d+)\n(\S+)\n`)

// firstURI is the URI of a playlist's first part.
func firstURI(t *testing.T, playlist string) string {
	t.Helper()
	m := byteRange.FindStringSubmatch(playlist)
	if m == nil {
		t.Fatalf("no part in %q", playlist)
	}
	return m[3]
}

// TestCatalog_GetThumbnailNearest: the thumbnail nearest to a time, within
// 5 minutes, with its JPEG; none further.
func TestCatalog_GetThumbnailNearest(t *testing.T) {
	f := newPBFixture(t)
	jpeg := map[string][]byte{}
	for i, at := range []int64{pbT0, pbT0 + 60_000, pbT0 + 600_000} {
		id := fmt.Sprintf("th%d", i)
		rel := recCam + "/" + id + ".jpg"
		jpeg[id] = append([]byte{0xff, 0xd8, 0xff}, byte(i))
		abs := filepath.Join(f.thumbsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, jpeg[id], 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.db.PutThumbnail(t.Context(), catalog.Thumbnail{ID: id, Cam: recCam, Path: rel, AtMs: at, Bytes: 4}); err != nil {
			t.Fatal(err)
		}
	}
	for at, want := range map[int64]string{pbT0 - 10_000: "th0", pbT0 + 40_000: "th1", pbT0 + 400_000: "th2", pbT0 + 850_000: "th2"} {
		resp, err := f.cat.GetThumbnail(t.Context(), connect.NewRequest(&hubv1.GetThumbnailRequest{CameraId: recCam, At: timestamppb.New(time.UnixMilli(at))}))
		if err != nil {
			t.Fatalf("at %d: %v", at, err)
		}
		if resp.Msg.GetId() != want || !bytes.Equal(resp.Msg.GetJpeg(), jpeg[want]) {
			t.Errorf("at %d: %s; want %s", at, resp.Msg.GetId(), want)
		}
	}
	_, err := f.cat.GetThumbnail(t.Context(), connect.NewRequest(&hubv1.GetThumbnailRequest{CameraId: recCam, At: timestamppb.New(time.UnixMilli(pbT0 + 901_000))}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("no thumbnail within 5 minutes: %v", err)
	}
}

// TestCatalog_Timeline: spans, gaps with their reasons, events and
// thumbnails of a range; a range of more than 7 days is refused; events
// page newest first.
func TestCatalog_Timeline(t *testing.T) {
	f := newPBFixture(t)
	recordSegment(t, f.db, f.recDir, recCam, pbT0, 5, 50)
	recordSegment(t, f.db, f.recDir, recCam, pbT0+65_000, 5, 50)
	if err := f.db.PutGap(t.Context(), catalog.Gap{Cam: recCam, Profile: "main", StartMs: pbT0 + 5000, EndMs: pbT0 + 65_000, Reason: catalog.GapCameraOffline}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := f.db.StartMotion(t.Context(), recCam, pbT0+int64(i)*20_000, pbT0, 0, fmt.Sprintf("ev%d", i)); err != nil {
			t.Fatal(err)
		}
		if err := f.db.EndMotion(t.Context(), recCam, pbT0+int64(i)*20_000+1000); err != nil {
			t.Fatal(err)
		}
	}
	rng := &commonv1.TimeRange{Start: timestamppb.New(time.UnixMilli(pbT0 - 1000)), End: timestamppb.New(time.UnixMilli(pbT0 + 3_600_000))}
	tl, err := f.cat.GetTimeline(t.Context(), connect.NewRequest(&hubv1.GetTimelineRequest{CameraId: recCam, Range: rng}))
	if err != nil {
		t.Fatal(err)
	}
	m := tl.Msg
	if len(m.GetSpans()) != 2 || m.GetSpans()[0].GetCodec() != "h264" || m.GetSpans()[1].GetRange().GetStart().AsTime().UnixMilli() != pbT0+65_000 {
		t.Fatalf("spans %v", m.GetSpans())
	}
	if len(m.GetGaps()) != 1 || m.GetGaps()[0].GetReason() != hubv1.GapReason_GAP_REASON_CAMERA_OFFLINE {
		t.Fatalf("gaps %v", m.GetGaps())
	}
	if len(m.GetEvents()) != 3 {
		t.Fatalf("events %v", m.GetEvents())
	}
	long := &commonv1.TimeRange{Start: rng.GetStart(), End: timestamppb.New(time.UnixMilli(pbT0 + 8*24*3_600_000))}
	if _, err := f.cat.GetTimeline(t.Context(), connect.NewRequest(&hubv1.GetTimelineRequest{CameraId: recCam, Range: long})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("8 days: %v", err)
	}
	var ids []string
	tok := ""
	for range 4 {
		resp, err := f.cat.ListEvents(t.Context(), connect.NewRequest(&hubv1.ListEventsRequest{Range: rng, Page: &commonv1.PageRequest{PageSize: 2, PageToken: tok}}))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range resp.Msg.GetEvents() {
			ids = append(ids, e.GetId())
		}
		if tok = resp.Msg.GetPage().GetNextPageToken(); tok == "" {
			break
		}
	}
	if fmt.Sprint(ids) != "[ev2 ev1 ev0]" {
		t.Fatalf("events %v", ids)
	}
}

// TestCatalog_PermissionDenied: the catalog and playback need PLAYBACK,
// which a viewer's grant lacks.
func TestCatalog_PermissionDenied(t *testing.T) {
	viewer := session.Grant{Permissions: []commonv1.Permission{commonv1.Permission_PERMISSION_LIVE_VIEW}}
	for _, proc := range []string{
		hubv1connect.CatalogServiceGetTimelineProcedure, hubv1connect.CatalogServiceListEventsProcedure, hubv1connect.CatalogServiceGetThumbnailProcedure,
		hubv1connect.PlaybackServiceOpenPlaybackProcedure, hubv1connect.PlaybackServiceGetPlaylistProcedure,
		hubv1connect.PlaybackServiceReadRangeProcedure, hubv1connect.PlaybackServiceClosePlaybackProcedure,
	} {
		p, ok := RequiredPermission(proc)
		if !ok || p != commonv1.Permission_PERMISSION_PLAYBACK || viewer.Has(p) {
			t.Errorf("%s needs %v (%v)", proc, p, ok)
		}
	}
}

// TestPlayback_ReadRangeOnBulk: over a session, a range's bytes come on
// the call's bulk channel and are the file's; the reply's length counts
// them; another call is answered while a range is sent.
func TestPlayback_ReadRangeOnBulk(t *testing.T) {
	recDir := filepath.Join(t.TempDir(), "rec")
	h := newRTCHub(t, rtcOptions{deps: func(d *Deps) {
		d.Playback = playback.NewPlayer(playback.Deps{Catalog: d.Catalog, RecDir: recDir})
	}})
	data, _ := recordSegment(t, h.db, recDir, recCam, pbT0, 6, 100<<10) // about 7 MiB
	c := dialHub(t, h, 1)
	c.hello(t, h)
	open := &hubv1.OpenPlaybackResponse{}
	if st := c.call(t, hubv1connect.PlaybackServiceOpenPlaybackProcedure,
		&hubv1.OpenPlaybackRequest{CameraId: recCam, At: timestamppb.New(time.UnixMilli(pbT0))}, open); st.GetCode() != 0 {
		t.Fatalf("open: %v", st)
	}
	uri := firstURI(t, open.GetPlaylist())
	length := int64(len(data))
	id := c.start(t, hubv1connect.PlaybackServiceReadRangeProcedure,
		&hubv1.ReadRangeRequest{PlaybackId: open.GetPlaybackId(), Uri: uri, Offset: 0, Length: length})
	info := &hubv1.GetHubInfoResponse{}
	if st := c.call(t, hubv1connect.HubServiceGetHubInfoProcedure, &hubv1.GetHubInfoRequest{}, info); st.GetCode() != 0 {
		t.Fatalf("GetHubInfo during a range: %v", st)
	}
	got := c.bulk(t, id, len(data))
	msgs, st := c.wait(t, id)
	if st.GetCode() != 0 || len(msgs) != 1 {
		t.Fatalf("range: %v, %d messages", st, len(msgs))
	}
	res := &hubv1.ReadRangeResponse{}
	if err := proto.Unmarshal(msgs[0], res); err != nil || res.GetLength() != length {
		t.Fatalf("reply %v, %v; want %d", res, err, length)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("bulk bytes differ: %d of %d", len(got), len(data))
	}
	// A range past the file's end sends nothing.
	var short hubv1.ReadRangeResponse
	if st := c.call(t, hubv1connect.PlaybackServiceReadRangeProcedure,
		&hubv1.ReadRangeRequest{PlaybackId: open.GetPlaybackId(), Uri: uri, Offset: length, Length: 10}, &short); st.GetCode() != 0 || short.GetLength() != 0 {
		t.Fatalf("past the end: %v, %d", st, short.GetLength())
	}
}
