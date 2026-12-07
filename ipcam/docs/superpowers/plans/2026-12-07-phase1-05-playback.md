# F1-05: Redarea — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

> **Stare:** aprobat de proprietar pe 2026-12-07 („Da, doar tu”: execuție nativă, apoi o revizie a întregii ramuri), cu cele trei alegeri propuse. Al cincilea plan din lista Fazei 1 aprobată (`2026-11-29-phase1-roadmap.md`), după F1-04.

**Pe scurt (pentru proprietar).** După acest plan, hub-ul poate reda ce a înregistrat. Ce face:
- pentru fiecare cameră dă **timeline-ul** unei zile: unde există înregistrare, unde sunt goluri (cu motivul lor: camera căzută, disc plin, hub oprit…), unde a fost mișcare, plus miniaturi;
- **redă** de la orice moment ales pe timeline, la viteza 1× sau 2×. Un salt pe timeline arată primul cadru în cel mult 1,5 s. Merge și pe segmentul care se înregistrează chiar acum, aproape de „live”;
- face **miniaturi**: o poză de la cameră la începutul fiecărui segment de 5 minute și la începutul fiecărei mișcări;
- **exportă un clip MP4** pentru intervalul ales (sau pentru o mișcare din listă), care se deschide în orice player, apoi îl trimite la telefon sau PC;
- scrie în jurnalul de audit fiecare redare și fiecare export (și, rămas din F1-03, fiecare conectare respinsă).

Nici acum nu se vede nimic în aplicație: ecranele (timeline, player, export) vin în F1-06. Totul se verifică automat în CI, cu camere simulate, MediaMTX-ul din spike și un client WebRTC de test scris în Go, pe Linux și pe Windows.

**Trei alegeri de făcut acum (propunerea mea e cea de mai jos).**
- **Clipurile de eveniment nu se mai salvează ca fișiere separate în Faza 1.** Un clip de mișcare e un export la cerere al intervalului [început − pre-roll, sfârșit + post-roll], aliniat la keyframe. Segmentele întregi rămân oricum pe disc (F1-04). Fișierele de clip separate contează doar pentru urcarea în cloud, deci vin în Faza 3.
- **Miniaturile vin doar de la camerele care dau snapshot ONVIF.** Rezerva cu ffmpeg (T18) cere livrarea ffmpeg (build LGPL) odată cu hub-ul. Asta ține de împachetare, deci vine în F1-08. Până atunci, o cameră fără snapshot are timeline fără miniaturi.
- **Un export rămâne pe hub 24 de ore**, ca să-l poți descărca și pe alt dispozitiv. Apoi se șterge singur. Un export are cel mult 4 GiB (aproximativ 2 ore la 4 Mbps), limita formatului MP4 simplu pe care îl scriem. Un interval mai lung se refuză cu un mesaj clar.

**Goal:** Serve playback of the local recordings (§8.5, F5): `CatalogService` (timeline, events, thumbnails), `PlaybackService` (HLS fMP4 playlists built from the catalog, byte ranges over the data channel's bulk channels, CTR-12), `ExportService` (MP4 with `moov` first, written in one pass), thumbnails from the cameras' ONVIF snapshots (T18), and the audit of playback, exports and refused sessions (P5).

**Architecture:**
- **Source.** Phase 1 has one location, the hub's disk, in clear (F1-04). `playback` reads `rec/` directly. There is no playback cache: the LRU cache of §8.5 step 3 is for remote and encrypted copies, which come in Phase 3, with `storage` and `crypto`.
- **Playlists.** `playback` builds an HLS (RFC 8216, version 7) fMP4 playlist from the catalog's `segments` rows and their `part_index` (F1-04). Each segment gets an `EXT-X-MAP` with the byte range of its `ftyp`+`moov`, and one `EXTINF` with `EXT-X-BYTERANGE` per 1 s part. A new segment starts with `EXT-X-DISCONTINUITY` and its own map. A gap is `EXT-X-GAP` (RFC 8216bis), with a discontinuity after it. URIs are logical (`seg/<segment_id>`), and the client reads them through `ReadRange`. The segment being written is included up to its last durable part, read with the existing `ReadOpen`. Near the live edge the playlist is `EVENT` and the client asks for it again.
- **Bulk channels.** The session (F1-03) gains the hub-opened `bulk/<call_id>` channels of §7.6: at most 4 at once, reliable and ordered, with backpressure at 1 MiB / 256 KiB. Closing the channel marks the end of the data, and `CallClose.bulk_bytes` gives the count. The code is ported from the MI9 spike (`tools/spikes/recording/mi9/bulk.go`), including its close grace after the last byte.
- **Export.** `playback` walks the parts' `moof`/`trun` boxes to collect the sample table, then writes the file with mediacommon's `pmp4.Presentation`. That writer puts `ftyp` and `moov` first and pulls each sample's payload while it writes `mdat`, so the file is written in one pass with no temporary file (§8.5 step 6). The start is aligned to the keyframe at or before the requested time. Files go to `exports/<export_id>.mp4`. The export starts only if the disk has 1.1 × the estimated size free.
- **Thumbnails.** `recording` (F1-04) asks `cameras.Service.Snapshot` (ONVIF `GetSnapshotUri`, T18) when a segment starts and when a motion event starts. The JPEG goes to `thumbs/<camera_id>/<yyyy-mm-dd>/<thumb_id>.jpg`, with a `thumbnails` row. Retention and the emergency cleanup delete the thumbnails of the time they delete.
- **Access.** The three services are served over the session's `rpc` channel and the loopback debug listener. `GetTimeline`, `ListEvents` and `GetThumbnail` need `PLAYBACK`, as do `OpenPlayback`, `GetPlaylist`, `ReadRange` and `ClosePlayback`; the export calls need `EXPORT`.

**Tech Stack:** Go 1.27.4; mediacommon v2 (`fmp4`, `pmp4`, already in the hub); Pion v4 (as pinned by the MediaMTX fork); connect-go; protovalidate; modernc.org/sqlite. No new dependency.

**Spec:** `ipcam/docs/superpowers/specs/2026-10-17-ipcam-design.md`: §4.3 (`playback`, `catalog`), §4.5 (thumbnails), §4.6 (`segments.part_index`, `thumbnails`, `exports`), §4.9 (`thumbs/`, `exports/`, `tmp/`), §7.6 (bulk channels, CTR-09, CTR-12), §7.8 (`CatalogService`, `PlaybackService`, `ExportService`, permissions), §8.5 (F5, steps 1, 2, 5, 6; X1, X4), §13.3 (audit), and HUB-20, FLW-17, FLW-19, P5, T18.

## Global Constraints

**Scope**
- Only `ipcam/` and `.github/workflows/ipcam-*.yml` change, as in F1-01…F1-04.
- Phase 1a costs nothing: no domain, no cloud, no paid service.
- Code, identifiers, comments and commit messages are in English.
- CI builds and tests on Linux and Windows, and builds for arm64 and armv7. No new Go dependency (a new hub dependency changes the MediaMTX fork's `go.mod`).

**Playback**
- Only the hub's disk is a source in Phase 1. Multi-location (F5 step 3), the playback cache and decryption come in Phase 3. A playlist names a segment only while its row is `complete` or `writing`; an evicted segment is a gap with reason `deleted` in the timeline (X1).
- A seek's first frame comes in ≤ 1.5 s from the local disk (FLW-17), measured end to end by the Go test client over a real WebRTC session.
- Speeds are 1× and 2× (§8.5 step 5); the speed is the client's, the hub serves the same bytes.
- The hub never transcodes (X4). An H.265 recording is served as it is; the playlist's `CODECS` says `hvc1`/`hev1`, and the client decides.
- At most 4 open playbacks per session and 8 on the hub; the 5th or 9th gets `resource_exhausted`. An open playback ends at `ClosePlayback`, at the session's end, or after 2 min without a call.

**Timeline**
- `GetTimeline` for 24 h of one camera answers in ≤ 50 ms from a catalog of one year × 16 cameras, and that catalog is ≤ 4 GB (HUB-20, amended 2026-12-07). Benchmark in Task 2, run in CI with a limit.

**Export**
- The file passes `ffprobe` with no error, its duration is within ±1 s of the request (keyframe alignment), and `moov` comes before `mdat` (FLW-19).
- No temporary file holds video: the export is written once, straight to `exports/`. `tmp/` is emptied at start (§4.9).
- An export of more than 4 GiB is refused with `failed_precondition` and reason `EXPORT_TOO_LARGE` before anything is written. An export with less than 1.1 × its estimated size free is refused with `resource_exhausted` and reason `DISK_FULL`.
- Exports are deleted 24 h after they finish, and the emergency cleanup may delete them before (they go first, before any recording).

**Audit (P5)**
- `playback.open` (camera, from, to), `export.create` (camera, interval, bytes) and `session.refused` (the reason of a failed `Hello`, without keys or signatures) are written with the session's device, through `audit.Writer`.

**Secrets**
- No log line, audit detail or RPC response holds a camera address, user, password, RTSP URL or snapshot URL. A thumbnail is a JPEG and nothing else; its file name is its id.

## Review Focus

1. **Seek.** 20 seeks at random times over 30 min of recording, from a Go client over a real WebRTC session with bulk channels: every first frame ≤ 1.5 s; the bytes read through `ReadRange` equal the file's bytes (FLW-17, CTR-12). Test in Task 9.
2. **Playlist correctness.** Over random catalogs (segments, gaps, an open segment, evicted rows), every playlist parses, its byte ranges lie inside their files and land on `moof` boundaries, its durations sum to the parts' durations, and a gap is never presented as video. Property test in Task 4.
3. **Export.** An export across two segments and a gap passes `ffprobe`, has `moov` first, starts on a keyframe, and lasts the request ±1 s (FLW-19). Test in Task 7.
4. **Bulk channels.** The 5th concurrent bulk channel waits; a `Cancel` closes its channel and stops the read; backpressure holds the buffered amount under 1 MiB; the session's `rpc` channel stays responsive during a 4 Mbps read (CTR-09). Tests in Task 5.
5. **Timeline at scale.** HUB-20 on a synthetic catalog of one year × 16 cameras. Benchmark in Task 2.

---

## Files

| Path | Responsibility |
|---|---|
| `contract/proto/ipcam/hub/v1/catalog.proto` | `CatalogService` |
| `contract/proto/ipcam/hub/v1/playback.proto` | `PlaybackService` |
| `contract/proto/ipcam/hub/v1/export.proto` | `ExportService` |
| `hub/internal/catalog/catalog.go` | migration 9: `thumbnails`, `exports`, the timeline's index |
| `hub/internal/catalog/timeline.go` | the timeline query |
| `hub/internal/playback/fmp4.go` | the fMP4 walk (init, parts, samples), ported from MI9's reader |
| `hub/internal/playback/playlist.go` | HLS playlists from the catalog |
| `hub/internal/playback/player.go` | open playbacks, `ReadRange`, limits and idle timeout |
| `hub/internal/playback/export.go` | the MP4 export |
| `hub/internal/recording/thumbs.go` | snapshots at segment and event start; their retention |
| `hub/internal/rtcbridge/bulk.go` | hub-opened bulk channels, ported from MI9 |
| `hub/internal/session/session.go` | bulk channels on the session; `session.refused` audit |
| `hub/internal/rpc/catalog_service.go`, `playback_service.go`, `export_service.go` | the connect handlers |
| `hub/cmd/ipcam-hub/serve_playback.go` | wiring; component `playback` |
| `hub/cmd/ipcam-hub/playback_e2e_test.go` | the end-to-end tests |
| `.github/workflows/ipcam-hub.yml` | the new tests; `ffprobe` on the Linux job |

---

### Task 1: The contract

**Files:**
- Create: `contract/proto/ipcam/hub/v1/catalog.proto`, `playback.proto`, `export.proto`
- Modify: `hub/internal/rpc/permissions.go` (the new procedures' permissions)
- Test: the contract's Go and TS generation tests; `TestPermissions_EveryProcedureMapped`

**Interfaces:**
- Produces:
  - `CatalogService.GetTimeline(GetTimelineRequest{camera_id, from, to (≤ 7 days)}) → GetTimelineResponse{spans: [RecordedSpan{segment_id, from, to, codec, has_event}], gaps: [Gap{from, to, reason}], events: [Event{id, kind, from, to}], thumbnails: [ThumbnailRef{id, at}]}`. Gap reasons: `CAMERA_OFFLINE`, `HUB_STOPPED`, `RESTART`, `DISK_FULL`, `CARD`, `DELETED`, `NOT_RECORDED` (mode off or motion ring).
  - `CatalogService.ListEvents(ListEventsRequest{camera_id (optional), from, to, page_size, page_token}) → ListEventsResponse{events, next_page_token}`.
  - `CatalogService.GetThumbnail(GetThumbnailRequest{camera_id, at}) → GetThumbnailResponse{id, at, jpeg}`: the nearest thumbnail within 5 min, else `not_found`. A JPEG is at most 512 KiB, so it fits on the `rpc` channel (4 MiB).
  - `PlaybackService.OpenPlayback(OpenPlaybackRequest{camera_id, at, quality: MAIN}) → OpenPlaybackResponse{playback_id, playlist, start_offset}`: the playlist starts at the segment holding `at`; `start_offset` is where `at` falls in it.
  - `PlaybackService.GetPlaylist(GetPlaylistRequest{playback_id}) → GetPlaylistResponse{playlist, ended bool}`: the same playlist, extended with the parts written since (live edge).
  - `PlaybackService.ReadRange(ReadRangeRequest{playback_id, uri, offset, length (≤ 8 MiB)}) → ReadRangeResponse{length}`; the bytes go on `bulk/<call_id>`.
  - `PlaybackService.ClosePlayback(ClosePlaybackRequest{playback_id}) → ClosePlaybackResponse{}`.
  - `ExportService.CreateExport(CreateExportRequest{camera_id, oneof range {Interval{from, to}, event_id}, idempotency_key}) → CreateExportResponse{export_id, estimated_bytes}`.
  - `ExportService.WatchExport(WatchExportRequest{export_id}) → stream ExportProgress{state: RUNNING|DONE|FAILED, bytes_written, estimated_bytes, file_name, actual_from, actual_to, error}`.
  - `ExportService.DownloadExport(DownloadExportRequest{export_id, offset}) → DownloadExportResponse{length, sha256}`; the bytes go on `bulk/<call_id>`, from `offset` (a resumed download).
  - Error reasons: `PLAYBACK_NOT_FOUND`, `EXPORT_TOO_LARGE`, `DISK_FULL`, `NOTHING_RECORDED` (no recording in the range).
- [ ] **Step 1:** Write the protos with protovalidate rules; map each procedure's permission; run `tools/scripts/gen-contract.sh`; `buf lint` and `buf breaking` pass.
- [ ] **Step 2:** Commit `ipcam: add the catalog, playback and export services to the contract`.

### Task 2: Catalog migration 9 and the timeline

**Files:**
- Modify: `hub/internal/catalog/catalog.go` (migration 9)
- Create: `hub/internal/catalog/timeline.go`, `thumbnails.go`, `exports.go`, `timeline_bench_test.go`
- Test: `timeline_test.go`, `phase1_test.go`

**Interfaces:**
- Produces:
  - Migration 9: `thumbnails(id, camera_id, at_ms, path, bytes)` with index `(camera_id, at_ms)`; `exports(id, camera_id, from_ms, to_ms, path, bytes, sha256, state, created_ms, finished_ms, device_id)`; index `segments(camera_id, profile, end_ms)` for the timeline's lower bound.
  - `(*DB) Timeline(ctx, cam, fromMs, toMs) (Timeline, error)`: segments overlapping the interval (complete and writing), gaps, events, thumbnails; evicted segments come back as `deleted` gaps.
  - `(*DB) PutThumbnail`, `NearestThumbnail(cam, atMs, withinMs)`, `DeleteThumbnails(cam, fromMs, toMs) ([]string, error)` (returns the paths to remove).
  - `(*DB) PutExport`, `UpdateExport`, `Export(id)`, `ExpiredExports(nowMs)`.
- [ ] **Step 1: Failing tests.** `TestTimeline_SpansGapsEvents` (an open segment, a closed gap, an open gap, an evicted segment → `deleted`); `TestTimeline_Bounds` (segments that start before or end after the interval are clipped, not dropped); `TestMigration_Phase1Tables` (new columns and tables).
- [ ] **Step 2: The benchmark.** `BenchmarkTimeline_YearOf16Cameras` builds a synthetic catalog (16 cameras × 365 days × 288 segments with `part_index` blobs of 1.5 KB, one event per hour, one gap per day) once into a cached file, checks it is ≤ 2 GB, and measures `Timeline` for 24 h. `TestTimeline_HUB20` runs it with `-short` skipped and fails above 50 ms p95 over 100 random days. CI runs it on Linux only (the runner's disk is the limit).
- [ ] **Step 3–4:** implement, pass. **Step 5:** Commit `ipcam: add thumbnails, exports and the timeline to the catalog`.

### Task 3: Thumbnails

**Files:**
- Create: `hub/internal/recording/thumbs.go`
- Modify: `recording/manager.go` (`Deps.Snapshot func(ctx, cam) ([]byte, error)`, `Deps.ThumbsDir`), `recording/retention.go` and `disk.go` (delete the thumbnails of what they delete)
- Test: `recording/thumbs_test.go`

**Interfaces:**
- Consumes: `cameras.Service.Snapshot` (F1-02), the recorder's segment start (`FirstPart` and each `SegmentClosed`, whose end is the next segment's start), `onEvent` (F1-04).
- Produces: one thumbnail per segment start and per motion start, taken at most once per 30 s per camera; a snapshot that fails or takes more than 5 s is skipped with a debug line (no retry); JPEGs over 512 KiB are dropped. A thumbnail is written to `thumbs/…/<id>.jpg.tmp`, fsynced, renamed, then its row is written.
- [ ] **Step 1: Failing tests.** `TestThumbs_AtSegmentAndEventStart` (fake snapshot; a segment closes, an event starts → 2 rows and 2 files); `TestThumbs_RateLimited`; `TestThumbs_FailedSnapshotSkipped`; `TestRetention_DeletesThumbnails` (an evicted span's thumbnails go, files and rows); `TestThumbs_NoURLInLogs`.
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: take thumbnails at segment and event start`.

### Task 4: The fMP4 walk and the playlists

**Files:**
- Create: `hub/internal/playback/fmp4.go`, `playlist.go`
- Test: `fmp4_test.go`, `playlist_test.go`

**Interfaces:**
- Consumes: `box.go` (`ReadFMP4Box`), `readopen.go` (`ReadOpen`), `catalog.Timeline`, `catalog.SegmentIndex`.
- Produces:
  - `ReadInit(r io.ReaderAt, size) (Init{End int64, Codec string, Timescale uint32}, error)` and `EachPart(r, size, visit func(Part{Off, Size int64, Samples []Sample}) bool) error`, with the MI9 reader's bounds on `trun` counts (a corrupt file never allocates more than its size).
  - `Playlist(tl catalog.Timeline, idx func(path) (catalog.SegmentIndex, error), open func(path) (OpenRead, error), now time.Time) (string, error)`: the format in the Architecture section; codecs from the init; the target duration is 2 s (1 s parts, rounded up).
- [ ] **Step 1: Failing tests.** `TestPlaylist_Golden` (a fixed timeline → a golden `.m3u8` in `testdata/`); `TestPlaylist_GapAndDiscontinuity`; `TestPlaylist_OpenSegment` (only durable parts); `TestPlaylist_Property` (Review Focus 2: 10,000 random timelines over fixture segments; every range is inside its file and starts on a `moof`); `TestFMP4_CorruptBounded` (the MI9 corrupt fixtures); `TestPlaylist_H265Codec`.
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: build HLS playlists from the catalog`.

### Task 5: Bulk channels

**Files:**
- Create: `hub/internal/rtcbridge/bulk.go`
- Modify: `rtcbridge/bridge.go` (a handler can ask for the call's bulk writer; `CallClose.bulk_bytes`), `session/session.go` (the hub opens `bulk/<call_id>`; no client-opened channel other than `rpc` is kept)
- Test: `rtcbridge/bulk_test.go`, `session/bulk_test.go`

**Interfaces:**
- Produces: `rtcbridge.BulkFromContext(ctx) (io.WriteCloser, error)`: in a handler, opens the call's bulk channel, waits while 4 are open (`resource_exhausted` after 10 s), applies the 64 KiB message size and the 1 MiB / 256 KiB backpressure, and closes the channel after the last byte with MI9's close grace. A `Cancel` from the client cancels the handler's context and closes the channel. Over the debug listener (no session) the bytes are the HTTP response's body after the protobuf reply, behind the same interface, so the RPC tests run without WebRTC.
- [ ] **Step 1: Failing tests.** `TestBulk_FiveWaitsForFour`; `TestBulk_CancelClosesChannel`; `TestBulk_Backpressure` (the fake channel of MI9's tests); `TestBulk_BytesCountInClose`; `TestSession_RPCResponsiveDuringBulk` (a 4 Mbps read and a `GetHubInfo` every 100 ms, each ≤ 200 ms).
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add bulk channels to the session`.

### Task 6: CatalogService and PlaybackService

**Files:**
- Create: `hub/internal/playback/player.go`, `hub/internal/rpc/catalog_service.go`, `playback_service.go`
- Modify: `rpc/server.go` (`Deps.Catalog`, `Deps.Playback`)
- Test: `playback/player_test.go`, `rpc/catalog_service_test.go`, `rpc/playback_service_test.go`

**Interfaces:**
- Produces: `playback.Player` with `Open(ctx, device, cam, at)`, `Playlist(id)`, `ReadRange(ctx, id, uri, off, n, w io.Writer)`, `Close(id)`, the limits and the idle timeout of the Global Constraints; `ReadRange` reads only files named by that playback's playlist (a URI is resolved through the playlist, never joined to a path).
- [ ] **Step 1: Failing tests.** `TestPlayer_ReadRangeEqualsFile`; `TestPlayer_URIOutsidePlaylistRefused` (`../`, another camera's segment); `TestPlayer_Limits` (5th per session, 9th per hub); `TestPlayer_IdleClose`; `TestPlayer_EvictedWhileOpen` (a segment evicted after `Open` → `not_found` on its range, the next `GetPlaylist` shows the gap); `TestPlayback_AuditedOpen`; `TestCatalog_GetThumbnailNearest`; `TestCatalog_PermissionDenied`.
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add CatalogService and PlaybackService`.

### Task 7: The MP4 export and ExportService

**Files:**
- Create: `hub/internal/playback/export.go`, `hub/internal/rpc/export_service.go`
- Test: `playback/export_test.go`, `rpc/export_service_test.go`

**Interfaces:**
- Consumes: `fmp4.go`, `catalog.Timeline`, mediacommon `pmp4.Presentation`.
- Produces: `playback.Exporter` with `Create(ctx, device, cam, from, to) (id, estimate, error)` (runs in the background, one export at a time per hub, others queue), `Watch(id)`, `Open(id) (io.ReadSeekCloser, size, sha256)`; a loop that deletes exports 24 h after they finish; the emergency cleanup (F1-04) gets `ExpiredExports` plus the oldest exports as its first step. Across a gap or a codec change the export stops at the gap and reports `actual_to` (no stitching of different inits in Phase 1).
- [ ] **Step 1: Failing tests.** `TestExport_MoovFirstKeyframeStart`; `TestExport_DurationWithinOneSecond`; `TestExport_StopsAtGap`; `TestExport_TooLargeRefused`; `TestExport_DiskFullRefused`; `TestExport_DeletedAfter24h`; `TestExport_FFprobe` (skipped without `ffprobe` on the PATH; CI's Linux job installs it and sets `IPCAM_REQUIRE_FFPROBE=1`); `TestExport_EventRange` (an event id → [start − pre-roll, end + post-roll]); `TestExportService_DownloadResumes` (offset > 0, sha256 of the whole file).
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add the MP4 export`.

### Task 8: The refused-session audit

**Files:**
- Modify: `hub/internal/session/session.go` (F1-03 deferred it to this plan)
- Test: `session/session_test.go`

**Interfaces:**
- Produces: a `session.refused` audit row for each failed `Hello` (bad signature, revoked device, DTLS fingerprint mismatch, call before `Hello`), with the device id when known and the reason code; at most 10 rows a minute per remote address, the rest counted in one summary row.
- [ ] **Step 1: Failing tests.** `TestSession_RefusedHelloAudited` (the three CTR-10 cases); `TestSession_RefusedAuditRateLimited`.
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: audit refused sessions`.

### Task 9: Wire playback into serve, end to end

**Files:**
- Create: `hub/cmd/ipcam-hub/serve_playback.go`, `playback_e2e_test.go`
- Modify: `serve.go`, `serve_recording.go` (thumbnails' snapshot dependency; `tmp/` emptied at start), `.github/workflows/ipcam-hub.yml`, the plan's "Abateri" section

**Interfaces:**
- Produces: `serve` builds the player and the exporter and registers the three services on the session handler and the debug listener; component `playback` (OK; DEGRADED with the reason when an export failed in the last hour).
- [ ] **Step 1: Failing tests.**
  - `TestE2E_TimelineAfterRecording`: record 30 s with 2 s segments (F1-04's test flags), stop the simulator 15 s, start it again: `GetTimeline` shows the spans, one `camera_offline` gap and thumbnails.
  - `TestE2E_PlaybackSeek` (Review Focus 1): pair, connect a Go WebRTC client, `OpenPlayback`, 20 random seeks through `GetPlaylist` and `ReadRange` on bulk channels; each first frame (init + the first part's bytes parsed) ≤ 1.5 s; the bytes equal the files.
  - `TestE2E_PlaybackLiveEdge`: open at now − 5 s; `GetPlaylist` grows while recording continues.
  - `TestE2E_Export`: an interval across two segments → `DownloadExport` on a bulk channel → the file passes the `ffprobe` checks (Review Focus 3).
  - `TestSentinel_Recording` extended: thumbnails, exports and audit rows hold no camera credential.
- [ ] **Step 2–4:** fail, wire, pass on Linux; push and check Windows in CI.
- [ ] **Step 5:** CI: the new packages' tests are already in `PKGS`; add `TestE2E_Timeline*`, `TestE2E_Playback*`, `TestE2E_Export` (already matched by `TestE2E_`), install `ffprobe` on the Linux job (`apt-get install -y ffmpeg`) and set `IPCAM_REQUIRE_FFPROBE=1`; run `TestTimeline_HUB20` on Linux.
- [ ] **Step 6:** Record the deviations in "Abateri de la plan, în timpul execuției". Commit `ipcam: wire playback into serve`.

---

## Ce nu intră aici (și unde intră)

- Ecranele: timeline-ul, playerul (hls.js peste `ReadRange`) și exportul în aplicație: F1-06.
- Redarea din alte locații (NAS, cloud), cache-ul de redare, decriptarea și redarea fără hub (F6): Faza 3.
- Fișierele de clip de eveniment și urcarea lor: Faza 3 (aici clipul e un export la cerere).
- Miniaturile de rezervă cu ffmpeg (T18): F1-08, odată cu livrarea ffmpeg (build LGPL).
- Redarea pe iOS (APP-31, `hls-proxy`): Faza 0-bis și Faza 4.
- Planul B din CTR-12 (înregistrarea redată ca track WebRTC): doar dacă poarta G18 pică pe dispozitivele tale; CI-ul (jobul `mi9`) o trece.
- Exportul care trece peste un gol sau o schimbare de codec într-un singur fișier: mai târziu, dacă se cere; aici exportul se oprește la gol și spune unde.

## Abateri de la plan, în timpul execuției

- **Task 2, HUB-20 (mărimea catalogului).** Pe catalogul sintetic de un an × 16 camere, cu `part_index` real (300 de părți de 1 s pe segment, codat ca în F1-04), `catalog.db` are ≈ 3,7 GB, nu ≤ 2 GB. Doar `part_index` are ≈ 1,8 KB pe segment (3 octeți pentru mărimea fiecărei părți, care e peste 16 KiB la orice flux principal); chiar comprimat (≈ 0,9 KB) plus rândurile și indexurile (≈ 0,55 KB), tot depășește 2 GB. Andy a aprobat pe 2026-12-07 ca limita HUB-20 să devină ≤ 4 GB (≈ 0,002 % din video-ul aceluiași an). Testul verifică 4 GB.
- **Task 2, timpul.** Prima variantă a interogării citea toate segmentele camerei de la începutul anului (p95 ≈ 100 ms); acum caută de la ultimul segment care începe înainte de interval (sau cu o oră înainte), iar p95 e ≈ 5 ms.
- **Task 2, segmentul deschis.** Catalogul nu are rânduri `writing` (rândul se scrie la închiderea segmentului), deci `Timeline` întoarce doar segmentele închise; segmentul în curs îl adaugă redarea din fișierul `.part` (Task 4/6).
- **Task 2, CI.** `TestTimeline_HUB20` rulează doar cu `IPCAM_HUB20=1`, într-un pas separat al jobului Linux (fără `-race`, ≈ 3 min); `TestHUB20_SizePerSegment` estimează mărimea pe un catalog mic, la fiecare rulare.
- **Task 4, fără `CODECS`.** Un media playlist HLS nu poate purta `CODECS` (atributul e doar al master playlist-ului); clientul ia codecul din `EXT-X-MAP` (init-ul fMP4).
- **Task 4/6, parcurgerea fMP4.** `playback/fmp4.go` citește init-ul și părțile cu codul lui; `diag`/`mi9` au parcurgerea lor din spike. Le unim când se atinge din nou spike-ul.
- **Task 6, fereastra playlist-ului.** Un playlist acoperă o oră de la segmentul în care cade momentul cerut; după `EXT-X-ENDLIST` clientul deschide o redare nouă de unde s-a oprit cea veche.
- **Task 6, `ReadRange` doar pe canal bulk.** Pe listenerul de debug (HTTP, fără sesiune) `ReadRange` și `DownloadExport` răspund `failed_precondition`: varianta „corpul HTTP după răspuns” din contract nu e implementată (aplicațiile folosesc doar sesiunea).
- **Task 5/6, testul de răspuns în timpul unui bulk** (`TestSession_RPCResponsiveDuringBulk`) e în `rpc` (`TestPlayback_ReadRangeOnBulk`), cu un `ReadRange` real de ≈ 7 MiB și un `GetHubInfo` în timpul lui.
- **Task 7, limita de 4 GiB.** Un MP4 cu `moov` la început are offset-uri pe 32 de biți (`stco`, mediacommon), deci limita efectivă e 4 GiB minus 16 MiB pentru `moov`.
- **Task 7, segmentul deschis.** Exportul ia doar segmentele închise: ce e în segmentul în curs intră după ce acesta se închide; `actual` spune unde s-a oprit.
- **Task 7, init-ul MediaMTX.** MediaMTX scrie în `moov` o cutie `udta/mtxi` (timpul de start) pe care mediacommon nu o citește; exportul o scoate din copia init-ului înainte de parsare (`TestExport_MediaMTXInit`). Testul e2e cu MediaMTX real a prins-o.
- **Task 7, audio.** Pistele audio intră în export, aliniate la primul cadru video (eșantioanele de dinainte se lasă deoparte).
- **Task 8, testele.** `TestSession_RefusedHelloAudited` e în `rpc` (acolo e clientul care face `Hello`); `TestSession_RefusedAuditRateLimited` e în `session`. Adresa de la distanță e doar cheia limitării, nu se scrie nicăieri. Rândul de sumar are motivul `suppressed`.
- **Task 9, `tmp/`.** Era deja golit la pornire de `datadir.Ensure` (F1-01), nu a trebuit cod nou.
- **Task 9, `TestE2E_TimelineAfterRecording`.** Simulatorul nu poate porni din nou după `Close`, deci testul verifică golul `camera_offline` după oprire, fără a doua parte de înregistrare.
- **Task 9, CI.** Pachetul `playback` a fost adăugat în `PKGS` (lipsea).
- **Review, startul exportului.** O parte marcată „cu keyframe” poate începe cu cadre fără keyframe (MediaMTX taie părțile doar după durată); exportul sare cadrele video de dinaintea primului keyframe și mută `actual.from` după ele (`TestExport_KeyframeMidPart`). Un export poate deci începe puțin după momentul cerut.
- **Review, alte corecturi.** Auditul `export.create` se scrie înainte ca exportul să intre în coadă (un export neauditat nu rulează); planul de export se oprește cu `EXPORT_TOO_LARGE` cum depășește limita, fără să mai parcurgă restul intervalului; goroutine-ul de progres e așteptat la final; un canal bulk al unui apel eșuat sau anulat se închide imediat (slotul nu mai stă ocupat 10 s); limitatorul de refuzuri cheie IPv6 după /64 și scrie sumarul când se termină minutul, nu abia la următorul refuz.
