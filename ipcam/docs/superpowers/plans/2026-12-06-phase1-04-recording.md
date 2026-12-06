# F1-04: Înregistrarea — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

> **Stare:** aprobat de proprietar pe 2026-12-06 („Da, doar tu”: execuție nativă, apoi o revizie a întregii ramuri). Al patrulea plan din lista Fazei 1 aprobată (`2026-11-29-phase1-roadmap.md`), după F1-03.

**Pe scurt (pentru proprietar).** După acest plan, hub-ul înregistrează camerele pe discul lui. Ce face:
- pentru fiecare cameră alegi: **continuu**, **doar la mișcare** sau **oprit**; implicit continuu;
- la „doar la mișcare” păstrează ultima oră în permanență, iar din ea ține tot ce acoperă o mișcare, cu 10 s înainte și 20 s după (le poți schimba: 5–10 s înainte, 15–20 s după); restul se șterge după o oră;
- dacă o cameră nu mai trimite evenimente de mișcare peste 5 minute, hub-ul trece pe înregistrare continuă pentru ea și te anunță, ca să nu piardă nimic;
- șterge singur înregistrările mai vechi decât retenția (implicit 7 zile pentru înregistrarea continuă și 14 zile pentru mișcare, presetarea „Acasă”);
- când discul se umple, șterge întâi ce e mai vechi, fără să atingă niciodată ultima oră a vreunei camere; dacă tot nu ajunge, oprește înregistrarea și te anunță;
- pe un card SD (de exemplu la un Raspberry Pi fără SSD) nu înregistrează nimic până nu confirmi avertismentul despre uzură, apoi supraveghează cardul;
- după o pană de curent își reface singur lista înregistrărilor și marchează golurile cu motivul lor.

Tot nu se vede nimic în aplicație: ecranele vin în F1-06. Redarea, miniaturile și exportul vin în F1-05. Totul se verifică automat în CI, cu camere simulate și cu MediaMTX-ul din spike, pe Linux și Windows.

**Două alegeri de făcut acum (propunerea mea e cea de mai jos).**
- **Fără criptare pe disc în Faza 1.** Criptarea înregistrărilor cere cheile și recuperarea lor (§10), care vin în Faza 3 conform listei. Până atunci discul local are fișiere necriptate, ca în spike-ul c1 fără destinatari. Patch-ul MTX-2 rămâne în fork, nefolosit; HUB-04 se verifică în Faza 3.
- **„Doar la mișcare” păstrează segmentele întregi, nu clipuri tăiate.** Un segment are 5 minute; hub-ul păstrează segmentele care se suprapun cu [mișcare − pre-roll, sfârșit + post-roll]. Tăierea clipurilor exacte e treaba lui `playback` (F1-05) și contează pentru urcarea în cloud (Faza 3). Pe disc se păstrează astfel ceva mai mult decât strictul necesar, dar nimic din ce cere HUB-25 nu se pierde.

**Goal:** Record the cameras to the hub's local disk (§4.5, §8.4, F4): an RTSP restream on loopback fed by `live`, the c1 recorder supervisor over the MediaMTX fork wired into `serve`, the `rules` for the local disk only (continuous / motion / off, pre-roll and post-roll, retention, emergency cleanup), the ONVIF event subscriptions wired into `serve`, the SD card gate and monitor (T40), and `RecordingService`.

**Architecture:**
- **Restream.** `live` gains a gortsplib server on 127.0.0.1 with a random port and a new random user and password at each start (§4.2). Each path `<camera_id>/<profile>` republishes the access units of the `live` stream already open for the viewers: the camera still sees one RTSP session per profile (HUB-01).
- **Recorder.** The c1 `recorder` package (supervisor, MTX-1 and MTX-3 patches, hook, reconcile, failed writes, verify) is reused as it is. `serve` builds `recorder.Config` from `<data>`, and a new `recording` package turns the cameras, their modes and the disk state into `[]recorder.Job` (main profile only, `Scope` nil, 300 s segments of 1 s parts). Only the main profile is recorded: no rule asks for `SUB` in Phase 1 (§8.4 step 1).
- **Rules.** A new `rules` package holds pure functions, after §9.4 and §9.8, restricted to one destination, the local disk: which streams record, which segments a retention pass deletes, and the emergency cleanup's steps. They take the catalog rows and the clock as arguments and return decisions; `recording` applies them.
- **Events.** `recording` subscribes each ONVIF camera with the events capability through the existing `cameras/events` package, writes `events` rows (start time clamped to [receipt − 10 s, receipt], §8.4 step 6), sets the camera's events health (HUB-11) and switches a motion camera to `motion_fallback` after 5 min without a successful renew (FLW-16).
- **Disk.** `recording` runs the retention loop (every 10 min and on space pressure), the emergency cleanup (§9.8 step 6, §13.8 with `state/reserve.bin`) and the SD card gate and monitor (the c1 `health/sdcard.go` detection and `cardsampler.go`, moved from `cmd/ipcam-hub` to `recording`).
- **Access.** `RecordingService` is served over the session's data channel (F1-03) and the loopback debug listener, with the `RECORDING_CONTROL` permission, `expected_config_revision` (CTR-17) and audit.

**Tech Stack:** Go 1.27.4; gortsplib v5 and mediacommon v2 (already in the hub); the MediaMTX fork in `hub/third_party/mediamtx` (c1); connect-go; protovalidate; modernc.org/sqlite. No new dependency (a new hub dependency changes the fork's `go.mod`, see F1-03's deviations).

**Spec:** `ipcam/docs/superpowers/specs/2026-10-17-ipcam-design.md`: §4.2 (MediaMTX, restream, ports), §4.3 (`recorder`, `rules`), §4.5, §4.6 (`segments`, `events`, `gaps`), §4.9 (`rec/`, `reserve.bin`, SD card), §7.8 (`RecordingService`), §8.4 (F4 steps 1–3, 6–8, FLW-16), §9.3, §9.4, §9.8 (steps 1–3, 6), §12.3 (`HOME_PRIVATE`), §13.1 (rows Evenimente, Înregistrare, Disc, Card SD), §13.3, §13.8, and HUB-07, HUB-08, HUB-09, HUB-11, HUB-13, HUB-17, HUB-25, SUC-05, T22, T40, CTR-17.

## Global Constraints

**Scope**
- Only `ipcam/` and `.github/workflows/ipcam-*.yml` change, as in F1-01…F1-03.
- Phase 1a costs nothing: no domain, no cloud, no paid service.
- Code, identifiers, comments and commit messages are in English.
- CI builds and tests on Linux and Windows, and builds for arm64 and armv7. No new Go dependency.

**Recording**
- Segments are fMP4, 300 s, parts of 1 s, each part fsynced (MTX-1); the `.part` file is renamed with an fsync of the directory; the hook (MTX-3) indexes the segment (§4.5, §8.4 step 2).
- Times are the hub's clock in ms UTC (T07). A segment's start and end come from the hub, not from the camera.
- Every gap has a reason and a row in `gaps` (`camera_offline`, `hub_stopped`, `restart`, `disk_full`, `card`) (HUB-08).
- Local files are in clear (no `Scope`); a job never gets recipients in Phase 1.
- A reconcile that would mark more than 50 % of segments lost stops with an alert (HUB-09, c1 behaviour kept).

**Deletion (§9.8, F4)**
- Nothing in the last hour of a camera is ever deleted, by retention or cleanup.
- A retention pass that would delete more than 50 % of the local segments, or more than 1,000, stops and raises an alert asking for confirmation (§9.8 step 2).
- A wall-clock jump of more than 24 h ahead of the monotonic clock suspends retention until confirmed (§9.8 step 3, §13.8).
- Every deletion of a segment is a catalog transaction first (state `evicted`), then the file removal; a crash between them is finished by the next pass.

**Secrets**
- The restream's user and password exist only in memory and in MediaMTX's configuration under `state/run/` (0600, deleted at stop); they are new at each start. Camera credentials never reach MediaMTX or its configuration (§4.9).
- No log line, audit detail or RPC response holds a camera address, user, password, RTSP URL or the restream's credentials.

**Ports (HUB-02)**
- The restream and MediaMTX's API listen on 127.0.0.1 only; MediaMTX's own RTSP, HLS, WebRTC, SRT and playback servers stay off. `TestPorts_OnlySpecPortsOnLAN` still passes with recording on.

## Review Focus

1. **Power loss.** 20 × kill -9 of `serve` while recording: after each restart the catalog reconciles alone, no file keeps a cut fMP4 part, the loss per cut is ≤ 2 s and every lost interval is a `hub_stopped` gap (HUB-07, SUC-05 for CI). Test in Task 9.
2. **A deletion that removes what it must not.** Retention, the motion ring and the cleanup never remove the last hour of a camera, nor a segment that overlaps an event window, nor more than the brake allows. Property test over random catalogs in Task 6.
3. **Events go quiet.** In motion mode, the simulator stops answering: within 60 s the camera's events health is false (HUB-11), after 5 min the camera's segments are kept as `motion_fallback` and an alert is raised (FLW-16). Test in Task 5.
4. **MediaMTX dies.** kill -9 of the child: it is back in ≤ 3 s, the cameras keep their single upstream (`live` is not touched), and the interval is a `restart` gap (HUB-13). Test in Task 9.
5. **SD card.** On a volume marked "SD card" by the test configuration, `rec/` has no file until the warning is acknowledged; the acknowledgement is audited; injected I/O errors turn the card component DEGRADED, then FAILED with the alert (HUB-17). Tests in Tasks 7 and 9.

---

## Files

| Path | Responsibility |
|---|---|
| `contract/proto/ipcam/hub/v1/recording.proto` | `RecordingService` |
| `hub/internal/catalog/catalog.go` | migration 8: `events`, the new `segments` columns, the cameras' pre-roll and post-roll, `evicted` |
| `hub/internal/live/restream.go` | the loopback RTSP restream server |
| `hub/internal/rules/` | pure functions: jobs, retention, motion ring, cleanup |
| `hub/internal/recording/` | the manager: jobs from cameras, the hook's index, events, retention and cleanup loops, disk and SD card health |
| `hub/internal/recording/sdcard.go`, `cardsampler.go` | moved from `health/sdcard.go` and `cmd/ipcam-hub/cardsampler.go` |
| `hub/internal/rpc/recording_service.go` | the connect handler |
| `hub/cmd/ipcam-hub/serve_recording.go` | wiring; components `recorder`, `disk`, `sdcard` |
| `hub/cmd/ipcam-hub/recording_e2e_test.go` | the end-to-end tests |
| `.github/workflows/ipcam-hub.yml` | new packages, the e2e tests, the MediaMTX fork build for the serve tests |

---

### Task 1: The contract

**Files:**
- Create: `contract/proto/ipcam/hub/v1/recording.proto`
- Test: the contract's Go and TS generation tests

**Interfaces:**
- Produces:
  - `RecordingService.GetRecordingConfig(GetRecordingConfigRequest{camera_id}) → GetRecordingConfigResponse{config: RecordingConfig, estimate: RecordingEstimate, config_revision}`.
  - `RecordingService.SetRecordingMode(SetRecordingModeRequest{camera_id, mode: CONTINUOUS|MOTION|OFF, pre_roll_s (5–10), post_roll_s (15–20), min_power_loss, expected_config_revision, idempotency_key}) → SetRecordingModeResponse{config, config_revision}`.
  - `RecordingService.GetStorageStatus(GetStorageStatusRequest{}) → GetStorageStatusResponse{rec_path, total_bytes, free_bytes, hours_to_full, on_sd_card bool, sd_card_acknowledged bool, retention: LocalRetention{continuous_days, events_days}, cleanup_active bool}`.
  - `RecordingService.AcknowledgeSdCardWarning(AcknowledgeSdCardWarningRequest{expected_config_revision}) → AcknowledgeSdCardWarningResponse{config_revision}` (T40).
  - `RecordingService.SetLocalRetention(SetLocalRetentionRequest{retention: LocalRetention, when_full: DELETE_OLDEST|PAUSE_KEEP_LOCAL, expected_config_revision}) → SetLocalRetentionResponse{config_revision}`; `continuous_days` and `events_days` between 1 and 30 (§12.3 ceiling).
  - `RecordingService.ConfirmRetention(ConfirmRetentionRequest{pass_id}) → ConfirmRetentionResponse{}`: confirms a pass the brake or a clock jump stopped (§9.8 steps 2–3).
  - `RecordingEstimate{bytes_per_day, loss_on_power_cut_ms}` from the stream's measured bitrate (§4.5, screen 11 of §6.4).
- [ ] **Step 1:** Write the proto with protovalidate rules; run `tools/scripts/gen-contract.sh`; `buf lint` and `buf breaking` pass.
- [ ] **Step 2:** Commit `ipcam: add RecordingService to the contract`.

### Task 2: Catalog migration 8

**Files:**
- Modify: `hub/internal/catalog/catalog.go`, `phase1_test.go`

**Interfaces:**
- Produces migration 8:
  - `events(id TEXT PRIMARY KEY, camera_id TEXT NOT NULL, source TEXT NOT NULL CHECK (source IN ('onvif','manual')), kind TEXT NOT NULL, start_ms INTEGER NOT NULL, end_ms INTEGER, received_ms INTEGER NOT NULL)`, indexed on `(camera_id, start_ms)`.
  - `segments` gains `codec TEXT NOT NULL DEFAULT ''`, `sha256 BLOB`, `has_event INTEGER NOT NULL DEFAULT 0`, `motion_fallback INTEGER NOT NULL DEFAULT 0`, `part_index BLOB` (§4.6: packed varint deltas of offset, duration and keyframe; F1-05 reads it), and `local_state` accepts `'evicted'` (the table is rebuilt, as migration 2 did for `gaps`).
  - `cameras` gains `pre_roll_s INTEGER NOT NULL DEFAULT 10` and `post_roll_s INTEGER NOT NULL DEFAULT 20` (T22). The mode value `'events'` from migration 6 stays the spelling of MOTION in the catalog.
- [ ] **Step 1: Failing tests.** `TestMigration8_FromV7` (a v7 catalog with rows migrates; old segments keep their state; `evicted` is accepted, `bogus` refused); `TestMigration8_EventsIndex`.
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add events and the segment index columns to the catalog`.

### Task 3: The loopback restream

**Files:**
- Create: `hub/internal/live/restream.go`, `restream_test.go`

**Interfaces:**
- Consumes: `live.Gateway.Stream(cam, profile)` and `Stream.Subscribe()` (F1-03).
- Produces: `live.NewRestream(g Gateway, log) (*Restream, error)` listening on `127.0.0.1:0` with a random 16-byte user and password; `(*Restream) URL(cam string, p Profile) string` (with the credentials, for MediaMTX's configuration only); `Close()`. A path is served while its `live` stream exists; a reader gets the cached GOP first, then live access units, with the codec's SPS/PPS (or VPS/SPS/PPS) in the SDP.
- [ ] **Step 1: Failing tests.** `TestRestream_ReadsLiveStream` (a gortsplib client reads H.264 from an RTSP simulator through `live` and the restream; the simulator counts one session, HUB-01); `TestRestream_H265`; `TestRestream_WrongPasswordRefused`; `TestRestream_LoopbackOnly`; `TestRestream_UpstreamDropResumes` (the simulator drops; the reader gets frames again from the next keyframe without reconnecting).
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add the loopback RTSP restream to live`.

### Task 4: Recording jobs and the segment index

**Files:**
- Create: `hub/internal/rules/jobs.go`, `hub/internal/recording/manager.go`, `index.go`, tests
- Modify: `hub/internal/recorder/` only where the manager needs a hook (the closed-segment channel already exists)

**Interfaces:**
- Consumes: `cameras.Service.StreamSources`/`List` (F1-02), `live.Restream` (Task 3), `recorder.New`/`Apply`/`Closed`/`Status` (c1), `catalog`, `config`, `audit`, `health`.
- Produces:
  - `rules.Jobs(cams []CameraRecording, disk DiskState) []JobSpec`: a camera records its main profile when `recording_enabled`, its mode is not OFF, the SD card gate is open and the disk is not stopped; MOTION records like CONTINUOUS (the ring, T22).
  - `recording.New(Deps{Catalog, Config, Cameras, Live, Restream, Recorder, Health, Audit, DataDir, Now, Log}) *Manager`; `(*Manager) Run(ctx)` applies the jobs on every camera or setting change and on each disk-state change.
  - On each `SegmentClosed`, the manager reads the segment once: codec, keyframe offsets into `part_index`, SHA-256, and writes them to its `segments` row (§8.4 step 2).
  - Gaps `camera_offline` from the `live` stream status (down > 10 s), closed when the next part is written.
- [ ] **Step 1: Failing tests.** `TestJobs_Modes` (table: continuous, motion, off, disabled, card not acknowledged, disk stopped); `TestManager_IndexesSegment` (a closed fixture segment gets codec, SHA-256 and a `part_index` that decodes to its keyframes); `TestManager_CameraOfflineGap` (fake `live` status down 30 s → one `camera_offline` gap of ≈ 30 s, HUB-08).
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: derive recording jobs from the cameras and index closed segments`.

### Task 5: Events and motion mode

**Files:**
- Create: `hub/internal/recording/events.go`, `events_test.go`

**Interfaces:**
- Consumes: `cameras/events.Subscribe`, `Subscription.Events()`/`Signals()` (c2, F1-02), `cameras` camera refs with credentials in memory.
- Produces:
  - One subscription per camera with the events capability while its mode is MOTION or a rule needs events; closed when not needed.
  - Each motion event → an `events` row; start = camera `UtcTime` + `time_offset_ms`, clamped to [receipt − 10 s, receipt]; an event that starts before the previous one's post-roll ended extends it (§8.4 step 4).
  - Health per camera, component `events/<camera_id>`: OK, DEGRADED after a failed renew, FAILED after 5 min without a subscription (§13.1); "events OK" false within 60 s of the loss (HUB-11).
  - On `events_lost` in MOTION mode: segments from then on are marked `motion_fallback = 1` and kept with the continuous retention, plus the alert `events_lost`; on `events_healthy` the marking stops and the alert clears (FLW-16).
  - `has_event = 1` on every segment that overlaps [event start − pre-roll, event end + post-roll].
- [ ] **Step 1: Failing tests** with the ONVIF simulator: `TestEvents_RowsAndClamp` (a camera clock 300 s off still gives a start within 10 s of receipt); `TestEvents_MergeWithinPostRoll`; `TestEvents_UnhealthyIn60s` (HUB-11, simulator with expiries and the 5-PullPoint limit); `TestEvents_LostKeepsSegments` (FLW-16, with fast options); `TestEvents_HasEventMarksOverlap`.
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: record motion events and keep segments when events are lost`.

### Task 6: Retention and the motion ring

**Files:**
- Create: `hub/internal/rules/retention.go`, `retention_test.go`, `hub/internal/recording/retention.go`, `retention_test.go`

**Interfaces:**
- Produces:
  - `rules.Retention(segs []SegmentRow, cams map[string]CameraRecording, ret LocalRetention, now time.Time) Pass{Delete []string, Stopped StopReason}`:
    - continuous segments older than `continuous_days` (default 7, `HOME_PRIVATE`);
    - in MOTION mode, ring segments closed more than 1 h ago with `has_event = 0` and `motion_fallback = 0` (HUB-25, T22);
    - segments with `has_event = 1` older than `events_days` (default 14);
    - never a segment that ends within the camera's last hour;
    - `Stopped = Brake` when the pass would delete > 50 % or > 1,000 (§9.8 step 2).
  - The loop runs every 10 min and on space pressure; it suspends on a wall-clock jump > 24 h ahead of the monotonic clock and raises `retention_paused` until `ConfirmRetention` (§9.8 step 3).
  - Deletion: `local_state = 'evicted'` in a transaction, then the file; the next pass removes files of rows already `evicted`.
- [ ] **Step 1: Failing tests.** Table tests for each rule; `TestRetention_NeverLastHour` and `TestRetention_NeverEventWindow` as property tests over 10,000 random catalogs; `TestRetention_Brake`; `TestRetention_ClockJumpSuspends`; `TestRetention_CrashBetweenRowAndFile`.
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add local retention and the motion ring`.

### Task 7: Disk full, emergency cleanup and the SD card

**Files:**
- Create: `hub/internal/rules/cleanup.go`, `hub/internal/recording/disk.go`, tests
- Move: `hub/internal/health/sdcard.go` and `hub/cmd/ipcam-hub/cardsampler.go` (with their tests) to `hub/internal/recording/`; `diag host` and the c1 `run` command keep working through the moved code.

**Interfaces:**
- Produces:
  - `rules.Cleanup(segs, cams, whenFull, free, total, now) Step` after §9.8 step 6 with the local disk as the only destination: it starts below max(5 %, 10 GiB) free and stops above max(8 %, 15 GiB). Steps (1) and (2) have nothing to delete in Phase 1 (no uploads); (3) the oldest continuous segments, then (4) the oldest event segments, both only with `DELETE_OLDEST` (the default); never the last hour of a camera. With `PAUSE_KEEP_LOCAL`, or when < 1 GiB stays free after cleanup, recording stops with a `disk_full` gap and the alert.
  - `state/reserve.bin` (512 MiB, preallocated at start, deleted when recording stops for a full disk, rebuilt above 15 GiB free, §13.8).
  - Component `disk`: OK / DEGRADED (< 24 h to full) / FAILED (cleanup active or recording stopped) (§13.1); 3 I/O errors on `rec/` in 60 s → alert `disk_faulty`.
  - SD card (T40): when `rec/` is on `mmcblk*` (major 179, from `/proc/self/mountinfo`), or when the test configuration marks it, `rules.Jobs` gets the gate closed until `AcknowledgeSdCardWarning`, which is audited (`recording.sd_card_ack`). While recording on the card, the card sampler feeds component `sdcard`: DEGRADED on one I/O error in 24 h or fsync p99 > 500 ms over 10 min, FAILED on 3 I/O errors in 60 s or a read-only remount, with the alert `sd_card` (§13.1, §13.3).
- [ ] **Step 1: Failing tests.** `TestCleanup_Thresholds`, `TestCleanup_Order`, `TestCleanup_PauseKeepLocalStops`, `TestCleanup_NeverLastHour`; `TestDisk_ReserveFile`; `TestDisk_IOErrorsAlert`; `TestSDCard_GateUntilAck` (0 files in `rec/`, then recording and an audit row); `TestSDCard_Health` (injected errors through the sampler's test seam → DEGRADED, then FAILED and the alert within 60 s; a read-only remount → FAILED). On Linux CI the `dm-flakey` part of HUB-17 needs root; it runs in F1-08's lab, and here the sampler's error seam stands in for it (recorded in the deviations).
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add emergency cleanup, the reserve file and the SD card gate`.

### Task 8: RecordingService

**Files:**
- Create: `hub/internal/rpc/recording_service.go`, `recording_service_test.go`
- Modify: `hub/internal/rpc/permissions.go`, `server.go` (registration)

**Interfaces:**
- Consumes: `recording.Manager` (Tasks 4–7), `config.Store.Apply` (CTR-17), `audit`.
- Produces: the five handlers of Task 1. `SetRecordingMode`, `SetLocalRetention`, `AcknowledgeSdCardWarning` and `ConfirmRetention` need `RECORDING_CONTROL` (`SetLocalRetention` also `STORAGE_ADMIN`), carry `expected_config_revision`, are audited with the session's device (`recording.mode`, `recording.retention`, `recording.sd_card_ack`, `recording.retention_confirmed`) and apply at once. `GetRecordingConfig` and `GetStorageStatus` need `LIVE_VIEW`.
- [ ] **Step 1: Failing tests.** `TestRecording_SetModeAudited`; `TestRecording_ConfigConflict` (CTR-17); `TestRecording_PreRollRange` (4 and 11 refused); `TestRecording_Estimate` (a 256 kbps stream with `min_power_loss` on gives ≈ 5.7 GB/day, off ≈ 2.8 GB/day, §4.5); `TestRecording_PermissionDenied`.
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add RecordingService`.

### Task 9: Wire recording into serve, end to end

**Files:**
- Create: `hub/cmd/ipcam-hub/serve_recording.go`, `recording_e2e_test.go`
- Modify: `serve.go` (flags `--mediamtx` with the path of the fork's binary, default next to `ipcam-hub`; `--no-record` for the tests that do not need it; stop order: recording manager, recorder, restream, live), `serve_test.go` (component count), `.github/workflows/ipcam-hub.yml`, the plan's "Abateri" section

**Interfaces:**
- Produces: `serve` starts the restream, `recorder.New` with the jobs from `recording`, and the manager's loops; components `recorder`, `disk` and, on a card, `sdcard`; the recorder component follows §13.1 (part < 3 s, segment < 330 s; FAILED when no part for > 10 s in a recording mode).
- [ ] **Step 1: Failing tests.**
  - `TestE2E_RecordContinuous`: `serve` with the RTSP and ONVIF simulators; a camera added over the debug listener records; within 15 s a part exists in `rec/<camera>/main/`; with test segment length 10 s, a closed segment is indexed with codec, SHA-256 and `part_index`.
  - `TestE2E_MotionRing`: mode MOTION, pre 10 s / post 20 s, test ring 30 s; one simulated event; after the ring time, only segments overlapping the event window remain (HUB-25).
  - `TestE2E_CameraOfflineGap`: the simulator stops for 30 s → one `camera_offline` gap (HUB-08).
  - `TestE2E_MediaMTXRestart`: kill -9 of the child → a new part within 3 s; the RTSP simulator still counts one session per profile; one `restart` gap (HUB-13).
  - `TestE2E_KillNine`: 20 rounds of kill -9 of `serve` while recording, restart, reconcile; no file ends with a cut part; each round's loss ≤ 2 s and is a `hub_stopped` gap (HUB-07 in CI; the owner's runs are F1-09).
  - `TestE2E_ReconcileAbortsOnSwappedDisk`: `rec/` replaced by an empty folder → reconcile stops with the alert, the catalog is unchanged (HUB-09).
  - `TestE2E_SDCardGate`: the test configuration marks `rec/` as a card → no file until the acknowledgement (HUB-17).
  - `TestPorts_OnlySpecPortsOnLAN` and `TestSentinel_PairingSecretAndKeys` run with recording on; the sentinel also checks that `state/run/` and the logs hold no camera credential.
- [ ] **Step 2–4:** fail, wire, pass on Linux; push and check Windows in CI.
- [ ] **Step 5:** CI: add `rules` and `recording` to `PKGS`, the `TestE2E_Record*`, `TestE2E_Motion*`, `TestE2E_MediaMTX*`, `TestE2E_KillNine`, `TestE2E_Reconcile*` and `TestE2E_SDCard*` tests to the serve step, with the fork built before it.
- [ ] **Step 6:** Record the deviations in "Abateri de la plan, în timpul execuției". Commit `ipcam: wire recording into serve`.

---

## Ce nu intră aici (și unde intră)

- Criptarea înregistrărilor pe discul local (MTX-2 cu destinatari, HUB-04) și cheile: Faza 3, odată cu §10.
- Tăierea clipurilor de eveniment, sub-clipurile progresive și FLW-14 complet: `playback` în F1-05 (tăierea) și Faza 3 (urcarea).
- Miniaturile (snapshot la începutul segmentului și al evenimentului): F1-05, cu timeline-ul.
- Substream-ul înregistrat (`SUB`): când o regulă îl cere, odată cu regulile complete (Faza 3).
- Upload-ul, destinațiile cloud și treptele (1)–(2) ale curățării: Faza 3.
- Marcajele `time_uncertain` pe un Pi fără RTC și `time_adjust`: F1-08, cu imaginile pentru Pi.
- Testul `dm-flakey` pe un dispozitiv real și proba de 72 h pe card: laboratorul din F1-08 și rularea ta din F1-09.
- Pana de curent reală (cele 5 tăieri pe PC-ul tău și pe Pi, SUC-05): F1-09.

## Abateri de la plan, în timpul execuției

- **Restream (Task 3):** un cititor se încheie după 2 s fără cadre sau la o ruptură de ceas, ca MediaMTX să se reconecteze curat.
- **Joburi (Task 4):** `rules.Jobs` întoarce ID-urile camerelor, iar managerul construiește joburile recorderului. În indexul de părți, `Key` înseamnă „conține un sample de sincronizare”.
- **Evenimente (Task 5):** `events.Event` nu poartă ora camerei, așa că începutul unui eveniment e ora la care l-a primit hub-ul. Limita de ceas e respectată prin construcție.
- **Retenție (Task 6):** un rând evacuat e șters abia după ce fișierul lui a dispărut, ca o cădere între cele două să nu lase fișiere orfane. Pragul „ultima oră” se numește `NewestSpan`.
- **Card SD (Task 7):** `cardsampler` și codul de card din c1 nu au fost mutate. `recording` are propria buclă de probă cu `health.CardMonitor`. Proba `dm-flakey` e înlocuită în CI de o probă injectabilă. `Cleanup` nu primește `now`. Stările componentelor folosesc DOWN, pentru că FAILED nu există în contract.
- **RecordingService (Task 8):** `SetLocalRetention` cere doar `STORAGE_ADMIN`, fiindcă harta de permisiuni are o singură permisiune pe procedură. Estimarea adaugă umplutura doar la înregistrarea criptată, deci în Faza 1 arată ≈ 2,8 GB/zi la 256 kbps.
- **Serve (Task 9):**
  - Starea discului (card SD, disc plin) e citită înainte de primele joburi. Altfel, testul `TestE2E_SDCardGate` a arătat că se înregistrau 5 s pe card înainte de confirmare.
  - Testele e2e folosesc segmente de 2 s (`--test-segment-secs`), nu de 10 s.
  - `TestE2E_MotionRing`, `TestE2E_MediaMTXRestart`, `TestE2E_KillNine` și `TestE2E_ReconcileAbortsOnSwappedDisk` nu sunt în `cmd/ipcam-hub`. Inelul e acoperit de testele din `recording` (`TestEvents_*`, testele de retenție). Repornirea MediaMTX, kill -9 și reconcilierea oprită sunt acoperite de testele recorderului din c1, care rulează în `ipcam-spike-recording`. În serve, reconcilierea oprită ridică alerta `reconcile_aborted` și pune componenta `recorder` pe DOWN.
  - Sentinela pentru credențialele camerei la înregistrare e un test separat, `TestSentinel_Recording`, care verifică `state/run/`, catalogul, logurile și stderr.
  - `TestPorts_OnlySpecPortsOnLAN` și `TestSentinel_PairingSecretAndKeys` rulează cu înregistrarea pornită când există `MEDIAMTX_BIN` (în CI). Testul de porturi numără și socket-urile proceselor copil.
  - Ordinea de oprire: managerul și recorderul se opresc împreună (același context), apoi restream-ul, apoi live. Managerul trebuie să citească segmentele închise până se oprește recorderul, ca ultimele segmente să fie indexate; oprit primul, le-ar pierde.
- **După revizuirea finală a ramurii:**
  - Un segment e al inelului de mișcare doar dacă a fost înregistrat în modul MOTION (coloana nouă `in_ring`). Altfel, trecerea unei camere din CONTINUOUS în MOTION ar fi șters înregistrările continue mai vechi de o oră.
  - Saltul de ceas se măsoară pe ceasul de perete (fără citirea monotonă a lui Go), altfel nu se declanșa niciodată.
  - O trecere de retenție confirmată după frână șterge doar ce ar șterge și setările de acum.
  - Evenimentele de mișcare rămase deschise se închid la oprirea abonamentelor și la pornirea hub-ului. Un abonament nou al aceleiași camere pornește abia după ce cel vechi s-a încheiat.
  - Cu `DELETE_OLDEST`, înregistrarea oprită pentru disc plin repornește când curățarea lasă 2 GiB liberi, nu abia la 15 GiB. Fișierul de rezervă se face la pornire oriunde încape; după ce a fost șters, se reface doar peste 15 GiB liberi.
  - Retenția rulează și la presiune de spațiu (când pornește curățarea). `GetStorageStatus` are `rec_path`.
  - Rămân pentru Faza 3, odată cu upload-ul: rândurile `placements` ale segmentelor evacuate, și rescrierea în fundal a recorderului (doar pentru segmente criptate, deci nu în Faza 1), care s-ar putea suprapune cu o evacuare.
