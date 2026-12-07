package rpc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/playback"
)

// TestExportService_DownloadResumes: an export is audited, watched to its
// end and downloaded on bulk channels, whole and from an offset, with the
// whole file's SHA-256.
func TestExportService_DownloadResumes(t *testing.T) {
	dir := t.TempDir()
	recDir := filepath.Join(dir, "rec")
	var x *playback.Exporter
	h := newRTCHub(t, rtcOptions{deps: func(d *Deps) {
		x = playback.NewExporter(playback.ExportDeps{Catalog: d.Catalog, RecDir: recDir, Dir: filepath.Join(dir, "exports")})
		d.Export = x
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); x.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	recordSegment(t, h.db, recDir, recCam, pbT0, 5, 2000)
	recordSegment(t, h.db, recDir, recCam, pbT0+5000, 5, 2000)
	c := dialHub(t, h, 1)
	c.hello(t, h)
	created := &hubv1.CreateExportResponse{}
	rng := &commonv1.TimeRange{Start: timestamppb.New(time.UnixMilli(pbT0 + 1000)), End: timestamppb.New(time.UnixMilli(pbT0 + 9000))}
	if st := c.call(t, hubv1connect.ExportServiceCreateExportProcedure,
		&hubv1.CreateExportRequest{CameraId: recCam, Range: &hubv1.CreateExportRequest_Interval{Interval: rng}}, created); st.GetCode() != 0 {
		t.Fatalf("create: %v", st)
	}
	var n int
	if err := h.db.WithTx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), "SELECT count(*) FROM audit_log WHERE action = 'export.create' AND target = ?", recCam).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("%d audit rows, %v", n, err)
	}
	msgs, st := c.wait(t, c.start(t, hubv1connect.ExportServiceWatchExportProcedure, &hubv1.WatchExportRequest{ExportId: created.GetExportId()}))
	if st.GetCode() != 0 || len(msgs) == 0 {
		t.Fatalf("watch: %v, %d messages", st, len(msgs))
	}
	last := &hubv1.WatchExportResponse{}
	if err := proto.Unmarshal(msgs[len(msgs)-1], last); err != nil {
		t.Fatal(err)
	}
	if last.GetState() != hubv1.ExportState_EXPORT_STATE_DONE || last.GetExpires() == nil || last.GetActual().GetStart().AsTime().UnixMilli() != pbT0+1000 {
		t.Fatalf("last progress %v", last)
	}
	size := int(last.GetBytesWritten()) //nolint:gosec // G115: a small file
	download := func(off int64) ([]byte, *hubv1.DownloadExportResponse) {
		id := c.start(t, hubv1connect.ExportServiceDownloadExportProcedure, &hubv1.DownloadExportRequest{ExportId: created.GetExportId(), Offset: off})
		got := c.bulk(t, id, size-int(off))
		msgs, st := c.wait(t, id)
		if st.GetCode() != 0 || len(msgs) != 1 {
			t.Fatalf("download from %d: %v", off, st)
		}
		res := &hubv1.DownloadExportResponse{}
		if err := proto.Unmarshal(msgs[0], res); err != nil {
			t.Fatal(err)
		}
		return got, res
	}
	whole, res := download(0)
	sum := sha256.Sum256(whole)
	if len(whole) != size || res.GetLength() != int64(size) || !bytes.Equal(res.GetSha256(), sum[:]) {
		t.Fatalf("whole: %d bytes, reply %d", len(whole), res.GetLength())
	}
	tail, res := download(1000)
	if !bytes.Equal(tail, whole[1000:]) || res.GetLength() != int64(size-1000) || !bytes.Equal(res.GetSha256(), sum[:]) {
		t.Fatalf("from 1000: %d bytes, reply %d", len(tail), res.GetLength())
	}
}
