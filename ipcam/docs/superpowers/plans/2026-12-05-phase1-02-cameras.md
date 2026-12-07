# F1-02: Camerele — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

> **Stare:** aprobat de proprietar pe 2026-12-05 („Da, doar tu”: execuție nativă, apoi o revizie a întregii ramuri). Al doilea plan din lista Fazei 1 aprobată (`2026-11-29-phase1-roadmap.md`), după F1-01.

**Pe scurt (pentru proprietar).** După acest plan, hub-ul știe să lucreze cu camere. Ce face:
- le găsește singur în rețea;
- le adaugă și manual, după IP sau după adresa RTSP;
- verifică automat parola, ceasul, fluxurile video, mișcarea (PTZ) și evenimentele;
- păstrează parolele doar sigilate;
- schimbă substream-ul camerei doar cu acordul tău;
- avertizează la parole implicite.

Tot nu se vede nimic în aplicație: ecranele vin în F1-06, iar imaginea live în F1-03. Totul se verifică automat în CI, cu o cameră ONVIF simulată, pe Linux și Windows.

**Goal:** Add the hub's `cameras` module (§4.3, §4.4, F2 §8.2) and its services `DiscoveryService`, `CameraService` and `PtzService` (§7.8). The module covers:
- LAN discovery;
- manual add by IP/port or RTSP URL;
- the automatic checks: auth, clock, streams, substream, events, real PTZ, security;
- sealed camera passwords;
- the H.264 substream profile, applied only with consent;
- probed-only PTZ with an auto-stop;
- presets;
- the security warnings that need no cloud.

**Architecture:**
- **ONVIF client.** The c2 `cameras/events` package already holds a hand-written SOAP client: WS-UsernameToken, HTTP digest MD5/SHA-256, basic, a clock offset, device and media calls. That client moves into a new `cameras/onvif` package. `events` keeps only PullPoint and imports `onvif`. `onvif` gains PTZ, the video encoder configurations, and full profiles with encoder settings.
- **Stream analysis.** A new `cameras/streamprobe` reads 10 s of RTSP with gortsplib (already a hub dependency) and reports codec, resolution, fps, GOP, B-frames and bitrate.
- **Discovery.** `cameras/discovery` runs WS-Discovery, the D1 port scan and fingerprinting.
- **Orchestration.** `cameras` (the service package) orchestrates, stores cameras in the catalog with the password as a sealed `secrets` row, and changes config through `config` revisions (CTR-17).
- **Simulator.** The existing simulated camera (`cameras/events/onviftest`) moves up to `cameras/onviftest` and gains PTZ, encoder configurations, WS-Discovery and an RTSP stream.
- **Access.** As in F1-01, the services are reachable only through the in-memory handler (tests) and the loopback `--debug-listen`.

**Tech Stack:** Go 1.27.4; net/http + encoding/xml for SOAP (as c2, P06), with the `kerberos-io/onvif` types only; gortsplib v5 and mediacommon v2 for RTSP; modernc.org/sqlite; protovalidate; connect-go.

**Spec:** `ipcam/docs/superpowers/specs/2026-10-17-ipcam-design.md`: §4.3, §4.4 (`cameras`), §4.6 (`cameras`, `camera_streams`, `secrets`), §7.8 (`DiscoveryService`, `CameraService`, `PtzService`, CTR-17), §8.2 (F2, FLW-06…09), §11.8 (sealing), §13.1 (camera health), and HUB-03, HUB-10, HUB-12, A6, T22, D1, K3, P06.

## Global Constraints

**Scope**
- Only `ipcam/` and `.github/workflows/ipcam-*.yml` change, as in F1-01.
- Phase 1a costs nothing.
- Code, identifiers, comments and commit messages are in English.
- CI builds and tests on Linux and Windows. Every pinned version is a release at least two weeks old.

**Credentials (HUB-03, FLW-07)**
- A camera password exists in plaintext only in memory, for the length of a call.
- On disk it is only a sealed `secrets` row of kind `camera`, sealed with `crypto.Sealer` under the row's id.
- No RPC response, error text, log line, audit detail or `config_revisions.diff` holds a camera password. The same holds for an RTSP URL with credentials.
- RTSP URLs are stored without user info. The hub adds the credentials in memory when it opens the stream.

**Camera safety**
- A camera is never changed without consent. `ApplyStreamProfile` needs `consent=true` (FLW-08).
- The PTZ probe moves the camera only with `allow_motion=true` ("camera se va mișca puțin").
- After 3 failed logins to one camera, the hub stops trying it for 60 s, so the camera does not lock its account (§8.2).

**Config, contract, health**
- Every request that changes cameras (`AddCamera`, `UpdateCamera`, `RemoveCamera`, `ApplyStreamProfile`) carries `expected_config_revision` and goes through `config` (CTR-17, HUB-22). Each change writes one audit event.
- Contract rules from F1-01 hold:
  - every request is validated with protovalidate;
  - every error carries `ErrorInfo`;
  - the camera reasons from `ipcam.common.v1.ErrorReason` are used: `CAMERA_UNREACHABLE`, `CAMERA_AUTH_FAILED`, `CAMERA_TIME_SKEW`, `CAMERA_ONVIF_DISABLED`, `CAMERA_SESSION_LIMIT`, `PTZ_NOT_SUPPORTED`.
- A clock skew over 2 s raises a `camera_clock` alert (HUB-12). Under 5 s the offset is used for WS-UsernameToken; it is always stored as `time_offset_ms`.

**Network (ARH-02)**
- The discovery scan stays on the hub's own subnets: at most a /24 per interface, and no public address.
- It sends only the D1 probes and no login attempts.

## Review Focus

1. **The password stays hidden.** After a full scenario (add, probe, profile change, PTZ, remove), the camera's test password appears nowhere under `<data>`: not in the catalog file, not in the logs, not in the backups. It is also absent from every RPC response (Task 9 `TestSentinel_CameraPassword`).
2. **A camera that lies about PTZ.** A simulator that announces zoom but does not move gets no zoom capability. When the client sends no `Stop`, a `ContinuousMove` is stopped by the hub in ≤ timeout + 200 ms (Task 6, FLW-09, HUB-10).
3. **A camera with a skewed clock.** At 2 min of skew, WS-UsernameToken still logs in through the offset, and the `camera_clock` alert is raised (Task 3, HUB-12).
4. **A wrong password typed three times.** The camera sees 3 attempts, then none for 60 s, and the hub answers `CAMERA_AUTH_FAILED` (Task 7).
5. **A substream that is "almost right".** A 12 fps stream with a 2 s GOP is not marked green, and a change without `consent=true` sends nothing to the camera (Task 4, Task 7, FLW-08).
6. **A broken or hostile camera answer.** Huge, malformed or endless SOAP and RTSP replies are cut by size and time limits. The service then answers with a typed error, never a panic or a hang (fuzz tests in Tasks 2 and 4).

---

### Task 1: Contract for cameras, discovery and PTZ

**Files:**
- Create: `ipcam/contract/proto/ipcam/hub/v1/{camera,discovery,ptz}.proto`
- Create: `ipcam/contract/gen/go/ipcam/hub/v1/nosecret_test.go`
- Modify: `ipcam/apps/packages/api/src/index.ts`

**Interfaces (proto):**

`Camera`, the response shape:

| # | Field | Notes |
|---|---|---|
| 1 | `id` | |
| 2 | `name` | 1..64 chars, no control chars |
| 3 | `vendor` | |
| 4 | `model` | |
| 5 | `firmware` | |
| 6 | `host` | |
| 7 | `onvif_port` | |
| 8 | `source` | `CAMERA_SOURCE_ONVIF` or `CAMERA_SOURCE_RTSP_URL` |
| 9 | `repeated StreamInfo streams` | |
| 10 | `CameraCapabilities caps` | |
| 11 | `time_offset_ms` | |
| 12 | `has_credentials` | bool |
| 13 | `CameraHealth health` | |

There is no password field.

`StreamInfo` fields: `profile` (MAIN/SUB), `codec`, `width`, `height`, `fps`, `gop_frames`, `b_frames`, `bitrate_kbps`, `smart_codec`, `substream_ok`, and `rtsp_path`, which never carries user info.

`CameraCapabilities` fields: `onvif`, `events`, `snapshot`, and `PtzCapabilities ptz`. `PtzCapabilities` is the per-axis pan/tilt/zoom confirmation plus `presets`.

`CameraService` RPCs:
- `AddCamera`:
  - request: `oneof target {OnvifTarget{host, port}; string rtsp_url}`, plus `username`, `password` (max 128 bytes), `name` and `expected_config_revision`;
  - response: `{camera, config_revision}`.
- `ProbeCamera`, a server stream of `ProbeStep{check, state, reason, detail}`. Each step is one row of §8.2's table.
- `ApplyStreamProfile`: `{camera_id, profile, bool consent [const true], expected_config_revision}`.
- `ListCameras`, `GetCamera` and `RemoveCamera` (with `expected_config_revision`).
- `UpdateCamera`: name, credentials and offset, with `expected_config_revision`.
- `GetSnapshot`, returning JPEG bytes ≤ 2 MiB.
- `GetSecurityWarnings`.

`DiscoveryService` RPCs:
- `StartScan`, a server stream of `FoundCamera{host, ports, vendor, model, firmware, onvif_state, rtsp_state, mac_oui}`;
- `GetVendorGuide`, `{vendor, topic}` → `{guide_id}`.

`PtzService` RPCs, as §7.8 lists them:
- `GetPtzCapabilities` and `ContinuousMove`, where `timeout` is 0.1–10 s and 1 s by default;
- `Stop`, `ListPresets`, `GotoPreset`, `SetPreset` and `RemovePreset`.

**Steps:**
- [ ] **Step 1: Write the failing test.** `TestNoSecretFields` walks every response message reachable from the three services, by descriptor. It fails if a field is named like `password|passwd|secret|token|credential` or is a URL that could hold user info. `AddCameraRequest` and `UpdateCameraRequest` are the only messages allowed to carry a password, and the test allows them by name.
- [ ] **Step 2:** Run `go test ./contract/gen/go/...`. Expected: FAIL (the protos are missing).
- [ ] **Step 3:** Write the protos and run `tools/scripts/gen-contract.sh`. Export from `@ipcam/api`.
- [ ] **Step 4:** Run `gen-contract.sh --check`, the Go tests and `pnpm --filter @ipcam/api typecheck`. Expected: PASS, with `buf lint` and `buf breaking` clean.
- [ ] **Step 5:** Commit: `ipcam: add the camera, discovery and PTZ contract`.

### Task 2: `cameras/onvif` — the ONVIF client, moved and extended

**Files:**
- Move from `hub/internal/cameras/events/` to `hub/internal/cameras/onvif/`: `auth.go`, `wsse.go`, `soap.go`, `device.go`, `media.go` and `cameraref.go`, with their tests. `events` then imports `onvif`.
- Move: `hub/internal/cameras/events/onviftest` → `hub/internal/cameras/onviftest`. Update the importers: `events`, `cmd/ipcam-hub` (`diag onvif`) and `tools/spikes/upload/mi8`.
- Create: `hub/internal/cameras/onvif/{ptz.go,encoder.go,limits.go}` and their tests.

**Interfaces:**
- `onvif.Client` is built from `CameraRef{Host, Port, User, Pass}`. Its methods:
  - `DeviceInfo()`, `ClockOffset()` and `Services()`;
  - `Profiles()`, which returns `[]Profile{Token, Name, Encoder{Codec, W, H, FPS, GovLength, BitrateKbps, Profile}}`;
  - `StreamURI(profile)` and `SnapshotURI(profile)`;
  - `EncoderOptions(token)` and `SetEncoder(token, cfg)`;
  - `PTZNodes()`, `PTZStatus(profile)`, `ContinuousMove(profile, v)`, `Stop(profile)`, `Presets(profile)`, `GotoPreset`, `SetPreset` and `RemovePreset`.
- Errors are typed: `ErrAuth`, `ErrUnreachable` and `ErrNotSupported` (an ONVIF `ActionNotSupported` fault). They are matched with `errors.Is`.
- Limits, in `limits.go`: a reply over 1 MiB is cut with `ErrBadReply`, and every call has a 10 s timeout.
- The rule from c2 stays: no error holds an address, a user, a password or a URI.

**Steps:**
- [ ] **Step 1: Do the pure move.** Move the files, fix the imports, and run `go test ./hub/... ./tools/spikes/upload/...`. Expected: PASS with no change in behaviour. Commit the move alone: `ipcam: move the ONVIF client out of the events package`.
- [ ] **Step 2: Write the failing tests** against the simulator. The simulator first needs the PTZ and encoder handlers, which land with Task 3 in the same branch, so tests and simulator can be written together.
  - `TestPTZ_MoveStopStatus`;
  - `TestEncoder_SetAndReadBack`;
  - `TestProfiles_EncoderSettings`;
  - `TestReply_OversizedIsCut` (a 5 MiB body gives `ErrBadReply` within 10 s);
  - `TestErrors_NameNoSecret`;
  - `FuzzParseFault`, which feeds random XML into the fault/response decoder: never a panic.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run `go test ./hub/internal/cameras/...` and `go test -run=^$ -fuzz=FuzzParseFault -fuzztime=30s ./hub/internal/cameras/onvif/`. Expected: PASS.
- [ ] **Step 5:** Commit: `ipcam: add ONVIF PTZ, encoder and profile calls with reply limits`.

### Task 3: The simulated camera grows PTZ, encoders, WS-Discovery and RTSP

**Files:**
- Modify: `hub/internal/cameras/onviftest/sim.go`, split into `ptz.go`, `encoder.go`, `discovery.go` and `rtsp.go`.
- Modify: `hub/internal/cameras/onviftest/cmd/onvifsim/main.go`, to add the flags for the new modes.

**What the simulator gains:**
- `Config.PTZ{Pan, Tilt, Zoom bool; FakeZoom bool}`. `FakeZoom` announces zoom in `GetNodes` but `GetStatus` never changes.
- Every `ContinuousMove` and `Stop` is recorded with its time, so a test can measure when `Stop` arrived.
- Presets with a limit of 8.
- Video encoder configurations that can be read and set. A set is applied only when it is within `GetVideoEncoderConfigurationOptions`. `Config.ProfileLocked` makes a set fail with `ActionNotSupported`.
- A WS-Discovery responder on a UDP socket. Tests send it a unicast probe on 127.0.0.1, because multicast is not available on CI runners.
- An RTSP stream per profile from `rtsptest`, with a configurable GOP, fps and B-frames. A 2 s GOP is the case for Review Focus 5.
- `Config.MaxRTSPSessions`, which gives `453 Not Enough Bandwidth` past the limit (`CAMERA_SESSION_LIMIT`).

**Steps:**
- [ ] **Step 1: Write the failing tests:**
  - `TestSim_FakeZoomNeverMoves`;
  - `TestSim_EncoderOptionsEnforced`;
  - `TestSim_DiscoveryAnswersProbe`;
  - `TestSim_RTSPGopAndBFrames` (decoding the stream gives the configured GOP);
  - `TestSim_SessionLimit`.
- [ ] **Step 2:** Run `go test ./hub/internal/cameras/onviftest/...`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run the tests. Expected: PASS. Run `go test ./hub/internal/cameras/... ./tools/spikes/upload/mi8/`. Expected: PASS, since the c2 modes are unchanged.
- [ ] **Step 5:** Commit: `ipcam: extend the simulated ONVIF camera with PTZ, encoders, discovery and RTSP`.

### Task 4: `cameras/streamprobe` — what a stream really is

**Files:**
- Create: `hub/internal/cameras/streamprobe/{probe.go,h264.go,h265.go,verdict.go}` and their tests.

**Interfaces:**
- `func Analyze(ctx, url string, user, pass string, d time.Duration) (Report, error)`:
  - it runs DESCRIBE, SETUP and PLAY with gortsplib for `d` (10 s in production);
  - it reads SPS/PPS (VPS for H.265) and slice types;
  - it returns `Report{Codec, Width, Height, FPS, GOPFrames, BFrames bool, BitrateKbps, Keyframes int}`.
- The URL argument carries no user info. Credentials come separately, so nothing logs them.
- `func SubstreamVerdict(r Report) (ok bool, problems []Problem)`. It is green only for H.264 with GOP = fps (±1 frame) and no B-frames (A6, FLW-08). The problems it can name are `NOT_H264`, `GOP_TOO_LONG`, `B_FRAMES` and `NO_KEYFRAME`.
- `func MainStreamWarnings(r Report) []Problem`: GOP over 2 s, and smart codec when detectable.
- Errors map as follows:
  - RTSP 401 → `ErrAuth`;
  - 453, or a connection refused after OPTIONS → `ErrSessionLimit`;
  - no RTP within 5 s → `ErrNoMedia`.
- Limits: at most 2 MiB per access unit and 40 MiB in total.

**Steps:**
- [ ] **Step 1: Write the failing tests:**
  - `TestAnalyze_SubstreamGreen` (12 fps, GOP 12);
  - `TestAnalyze_GOP2sAt12fpsNotGreen`;
  - `TestAnalyze_BFramesDetected`;
  - `TestAnalyze_H265Reported`;
  - `TestAnalyze_AuthAndSessionLimit`;
  - `TestAnalyze_NoMediaTimesOut`;
  - `FuzzParseSPS`.
  - The tests use 3 s windows, so CI stays fast.
- [ ] **Step 2:** Run `go test ./hub/internal/cameras/streamprobe/`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run the tests and `-fuzz=FuzzParseSPS -fuzztime=30s`. Expected: PASS.
- [ ] **Step 5:** Commit: `ipcam: add RTSP stream analysis with the substream verdict (A6, FLW-08)`.

### Task 5: `cameras/discovery` — find the cameras on the LAN

**Files:**
- Create: `hub/internal/cameras/discovery/{scan.go,wsd.go,ports.go,fingerprint.go,subnets.go}` and their tests.

**Interfaces:**
- `func Scan(ctx, opts Options, found func(Found))` returns when the scan ends. The scan ends after at most 30 s or when `ctx` is done.
- `Options` holds `Interfaces func() ([]net.Interface, error)`, a `Dial` and a `ListenUDP`. These seams let tests point the scan at 127.0.0.1.
- What the scan does:
  - **WS-Discovery:** a Probe to `239.255.255.250:3702`.
  - **Port scan:** a TCP connect to the D1 ports on each IPv4 subnet of the hub's up, non-loopback interfaces. A wider subnet is cut to the /24 that holds the hub's address. Concurrency is limited to 64, with a 500 ms timeout per connect.
  - **Fingerprinting:** the `Server` header of RTSP `OPTIONS`, the `Server` header of HTTP `GET /`, and ONVIF `GetSystemDateAndTime` without authentication. The OUI is read from the ARP/neighbour table where the OS exposes it: `/proc/net/arp` on Linux, `GetIpNetTable2` on Windows.
- `Found` holds the host, open ports, vendor, model, firmware, `OnvifState` (ON/OFF/UNKNOWN), `RTSPState` and the OUI. Results are merged per host and streamed once per change.
- `vendorFromOUI` and `vendorFromBanner` use a small embedded table for the MVP vendors in §8.2.6.

**Steps:**
- [ ] **Step 1: Write the failing tests:**
  - `TestSubnets_CappedAt24AndPrivateOnly` (a /16 interface gives one /24; a public address gives none);
  - `TestScan_FindsSimulatedCameras` (three simulators on 127.0.0.1: ONVIF on, ONVIF off, RTSP only; all are found within the test's 10 s);
  - `TestScan_NoLoginAttempts` (the simulators record no authenticated request);
  - `TestFingerprint_Vendors`.
- [ ] **Step 2:** Run `go test ./hub/internal/cameras/discovery/`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run the tests on Linux; Windows runs in CI. Expected: PASS.
- [ ] **Step 5:** Commit: `ipcam: add LAN camera discovery (WS-Discovery, D1 ports, fingerprints)`.

FLW-06 (all lab cameras found in ≤ 30 s on a real /24) needs the lab of F1-08. Here the scan is tested on loopback.

### Task 6: PTZ, probed and with an auto-stop

**Files:**
- Create: `hub/internal/cameras/ptz.go` and `ptz_test.go`.

**Interfaces:**
- `func ProbePTZ(ctx, c *onvif.Client, profile string, allowMotion bool) (PtzCaps, error)`:
  - `GetNodes` and `GetConfigurations` list the announced axes;
  - with `allowMotion`, each axis gets a 300 ms `ContinuousMove` and a `Stop`, comparing `GetStatus` before and after, then a move back;
  - an axis is confirmed only when its position changed;
  - without `allowMotion`, nothing is confirmed and the probe step says "needs permission".
- `type Mover struct` serialises PTZ commands per camera. `Move(v, timeout)` sends `ContinuousMove` and arms a timer that sends `Stop` at the timeout. A new `Move` re-arms the timer; `Stop` disarms it.
- An axis that was not confirmed is refused with `PTZ_NOT_SUPPORTED` and is never sent to the camera (FLW-09).

**Steps:**
- [ ] **Step 1: Write the failing tests:**
  - `TestProbePTZ_FakeZoomNotConfirmed`;
  - `TestProbePTZ_NoMotionWithoutPermission`;
  - `TestMover_AutoStopWithinTimeoutPlus200ms` (timeout 1 s; the simulator records `Stop` at ≤ 1.2 s, checked over 20 runs);
  - `TestMover_RepeatedMoveExtends`;
  - `TestMover_UnconfirmedAxisRefused`.
- [ ] **Step 2:** Run `go test ./hub/internal/cameras/ -run PTZ\|Mover`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run the tests with `-race`. Expected: PASS.
- [ ] **Step 5:** Commit: `ipcam: add probed PTZ with an automatic stop (HUB-10, FLW-09)`.

### Task 7: Cameras in the catalog, sealed passwords and the probe

**Files:**
- Modify: `hub/internal/catalog/catalog.go` (migration 6) and `phase1_test.go`.
- Modify: `hub/internal/config/store.go`, to add `Apply`. `UpdateSettings` is rewritten on it.
- Create: `hub/internal/cameras/{service.go,store.go,probe.go,lockout.go}` and their tests.

**Interfaces:**
- **Migration 6:**
  - `cameras(id, name, vendor, model, firmware, host, onvif_port, source, rtsp_path, mode DEFAULT 'continuous', recording_enabled DEFAULT 1, audio_enabled DEFAULT 0, min_power_loss DEFAULT 1, time_offset_ms, caps BLOB, secret_id REFERENCES secrets(id), created_ms)`;
  - `camera_streams(camera_id, profile, codec, width, height, fps, gop, bitrate_kbps, b_frames, onvif_token, PRIMARY KEY(camera_id, profile))`.
  - `mode` is validated by a CHECK. A camera without credentials has a NULL `secret_id`.
- **`config.Store.Apply`.** It has the shape `Apply(ctx, actor string, expected uint64, action, target string, change func(tx *sql.Tx) (diff proto.Message, err error)) (uint64, error)`:
  - it checks the revision, runs `change`, writes the revision row with `diff`, and appends the audit event, all in one transaction;
  - `diff` must not hold a secret. The cameras code passes a `CameraChange` message without the password.
- **`cameras.Service`.** `New(deps{Catalog, Config, Sealer, Health, Alerts, Now, Log, Dial…})`. Its methods follow the RPCs:
  - `Add` checks the login first (one attempt), then seals and stores;
  - `Probe(ctx, id, allowMotion, emit func(ProbeStep))` runs §8.2's table. The order is auth, clock, streams, substream, events, PTZ, security, and the first step is emitted as soon as login succeeds (O9);
  - `ApplyStreamProfile`, `List`, `Get`, `Update`, `Remove` and `Snapshot`.
  - `Remove` deletes the camera's secret row in the same transaction.
- **Lockout.** 3 failed logins per camera (or per host before the camera exists) block further attempts for 60 s, answered with `CAMERA_AUTH_FAILED` and a `retry_after`.
- **The substream proposal (T22).** H.264 Main, the supported resolution nearest to 640×360, 12 fps, GOP 12, about 512 kbps, no B-frames. It is computed from `EncoderOptions`. `ApplyStreamProfile` sends it only with `consent=true`, then re-analyses the stream and reports the verdict.
- **Clock.**
  - The skew is measured with `GetSystemDateAndTime`, using the midpoint of the request's round trip.
  - A skew over 2 s raises the `camera_clock` alert and sets the camera's health to DEGRADED. It is cleared when the skew is back under 2 s.
  - The offset is stored as `time_offset_ms` and used for every WS-UsernameToken.

**Steps:**
- [ ] **Step 1: Write the failing tests:**
  - `TestMigration_Cameras`;
  - `TestConfigApply_ConflictAndRollback`;
  - `TestService_AddSealsPassword` (the catalog file bytes do not contain the password);
  - `TestService_RTSPURLStoredWithoutUserInfo`;
  - `TestService_ProbeFirstStepIsAuth`;
  - `TestService_ClockSkewRaisesAlert` (with a fake clock and a 2 min skew; HUB-12);
  - `TestService_LockoutAfterThreeFailures` (the simulator counts 3 attempts, then 0 for 60 s on a fake clock);
  - `TestService_ProfileNeedsConsent` (`consent=false` is refused by validation, and the simulator sees no `SetVideoEncoderConfiguration`);
  - `TestService_ProfileAppliedAndReanalysed`;
  - `TestService_ProfileLockedOpensGuide` (the step names the vendor guide);
  - `TestService_RemoveDeletesSecret`;
  - `TestService_RevisionConflict`.
- [ ] **Step 2:** Run `go test ./hub/internal/cameras/ ./hub/internal/config/ ./hub/internal/catalog/`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run the tests with `-race`. Expected: PASS.
- [ ] **Step 5:** Commit: `ipcam: store cameras with sealed passwords and run the F2 checks`.

### Task 8: Security warnings and vendor guides

**Files:**
- Create: `hub/internal/cameras/security.go`, `security_test.go` and `testdata/default_passwords.json`. The JSON is an embedded table of brand → known default passwords for the MVP brands, from the vendors' public manuals.
- Create: `hub/internal/cameras/guides.go` and `guides_test.go`.

**Interfaces:**
- `func Warnings(brand, user, pass string) []Warning`. It compares locally only and never logs in again. It returns `DEFAULT_PASSWORD`, and `WEAK_ADMIN` for `admin` with fewer than 8 characters.
- Two checks need services that do not exist yet. Both are returned as `NOT_CHECKED` with a reason, so the app can say they were not done:
  - **Exposed ports** needs the cloud's `PortCheckRequest`, which comes in F1-11 or Phase 2.
  - **Vulnerable firmware** needs the signed CDN feed, which needs infrastructure from Faza 0-bis.
- `func Guide(vendor string, topic Topic) string`. It returns a guide id such as `hikvision.onvif_off` or `generic.rtsp_off`. The id exists for every MVP brand × topic, with `generic.*` as the fallback. The texts are the app's (F1-06).

**Steps:**
- [ ] **Step 1: Write the failing tests:**
  - `TestWarnings_DefaultPassword`;
  - `TestWarnings_WeakAdmin`;
  - `TestWarnings_NoCloudChecksAreNotChecked`;
  - `TestGuide_EveryBrandAndTopic`.
- [ ] **Step 2–4:** Fail, implement, pass.
- [ ] **Step 5:** Commit: `ipcam: add camera security warnings and vendor guide ids`.

### Task 9: The RPC services, the daemon and the sentinel

**Files:**
- Create: `hub/internal/rpc/{camera_service.go,discovery_service.go,ptz_service.go}` and their tests.
- Modify: `hub/internal/rpc/server.go` (`Deps` gets `Cameras`, `Discovery` and `PTZ`) and `errors.go` (camera errors → reasons).
- Modify: `hub/cmd/ipcam-hub/serve.go`. `serve` builds the sealer (software on Linux, DPAPI on Windows, as c2), `cameras.Service` and a camera health component.
- Create: `hub/cmd/ipcam-hub/sentinel_test.go`.
- Modify: `.github/workflows/ipcam-hub.yml`, so `PKGS` adds `./hub/internal/cameras/...`, which also runs the moved simulator and events tests. Each moved package keeps running in the spike workflows too.

**Interfaces:**
- Error mapping:
  - `onvif.ErrAuth` → `unauthenticated` + `CAMERA_AUTH_FAILED`;
  - `ErrUnreachable` → `unavailable` + `CAMERA_UNREACHABLE`;
  - ONVIF disabled → `failed_precondition` + `CAMERA_ONVIF_DISABLED`;
  - `ErrSessionLimit` → `resource_exhausted` + `CAMERA_SESSION_LIMIT`;
  - an unconfirmed PTZ axis → `failed_precondition` + `PTZ_NOT_SUPPORTED`;
  - the lockout → `unavailable` + `CAMERA_AUTH_FAILED` + `retry_after`.
- `StartScan` and `ProbeCamera` are server streams, which Connect serves over HTTP/1.1 and HTTP/2 alike. The client's cancel stops the scan or probe.

**Steps:**
- [ ] **Step 1: Write the failing tests:**
  - `TestCameraService_AddListGetHidePassword` (no response holds the password: checked as bytes and as JSON);
  - `TestCameraService_ProbeStreams`;
  - `TestCameraService_ErrorsCarryReasons`;
  - `TestDiscoveryService_StreamsFound`;
  - `TestPtzService_AutoStop`;
  - `FuzzCameraService_AddCamera` (as F1-01's fuzz test: only OK, 400 and 409 are allowed, and a camera error code is allowed only with an `ErrorInfo`).
  - `TestSentinel_CameraPassword`:
    - it runs `serve` in-process with the simulator;
    - it calls add, probe, `ApplyStreamProfile`, PTZ, update credentials, `Backup` and remove;
    - it then stops and walks every file under `<data>` (catalog, WAL, backups, logs) and every response;
    - both passwords (old and new) and the RTSP user info must have 0 matches (HUB-03, FLW-07).
- [ ] **Step 2:** Run the tests. Expected: FAIL.
- [ ] **Step 3:** Implement and wire everything into `serve`.
- [ ] **Step 4:** Run `go test -race ./hub/internal/... ./hub/cmd/ipcam-hub/ -run 'Serve|Sentinel'`, then the fuzz test for 30 s. Push, and read `ipcam-hub.yml`, `ipcam-spike-upload.yml` and `ipcam-spike-recording.yml` on Linux and Windows. Expected: PASS.
- [ ] **Step 5:** Commit: `ipcam: serve the camera, discovery and PTZ services`.

## Abateri de la plan, în timpul execuției

- **`CameraRef` păstrează `XAddr`**, nu `Host`/`Port`: clientul ONVIF mutat din c2 lucrează deja cu adresa serviciului `device`. Serviciul camerelor o compune din host și port.
- **Descoperirea are seam-urile `Prefixes` și `Targets`**, nu `Interfaces`, și nu are `ports.go`: lista D1 stă în `scan.go`. Pe Windows, tabela de vecini se citește cu `GetIpNetTable`, nu `GetIpNetTable2`.
- **Fluxurile H.264/H.265 sintetice ale simulatorului** au felii de umplutură, nu imagine reală. Analiza citește doar SPS-ul, tipul feliilor și timpii, deci ajunge.
- **Verdictul substream-ului are și `GOP_TOO_SHORT`**: un GOP mult sub o secundă costă bitrate degeaba.
- **Proba PTZ folosește doar `GetNodes`**, nu și `GetConfigurations`: nodul spune deja axele și limita de preseturi.
- **Limita de 1 MiB pentru răspunsuri** se aplică acum și abonării la evenimente, fiindcă au același client.
- **RTSP-ul simulatorului e al lui**, nu `rtsptest`: are nevoie de autentificare, de limita de sesiuni și de fluxuri construite din encoderul profilului.
- **Pasul 8 s-a făcut înaintea pasului 7**: proba folosește avertismentele și ghidurile, deci au intrat primele. Fiecare are commit-ul lui.
- **`camera_streams` are și coloana `smart_codec`**, ca un GOP variabil să se vadă și după o repornire.
- **Diff-ul reviziei unei camere e mesajul `Camera` al contractului**, nu un mesaj nou `CameraChange`. `Camera` nu are câmp de parolă, deci nu poate ține una.
- **Pasul de evenimente al probei verifică doar serviciul de evenimente și PullPoint**, fără o abonare reală. F1-04 se abonează de-adevăratelea.
- **Erori noi în clientul ONVIF:**
  - `ErrNotOnvif`: serverul web răspunde, dar nu cu SOAP. E camera cu ONVIF oprit, iar aplicația primește `CAMERA_ONVIF_DISABLED`.
  - `Snapshot`, cu login HTTP digest sau basic. Simulatorul servește și el o imagine JPEG.
- **Ceasul camerei** se măsoară la mijlocul drumului dus-întors al lui `GetSystemDateAndTime`. Offset-ul se salvează în `time_offset_ms`; fiecare client nou îl măsoară din nou înainte de primul login WS-UsernameToken.
- **Blocarea după 3 login-uri greșite** ține 60 s și se numără în serviciu, pe cameră (sau pe host, înainte să existe camera). Clientul ONVIF își are pauza lui, separat.
- **Interceptorul de erori validează și cererile de tip stream** (`ProbeCamera`, `StartScan`). Înainte, doar cele unare erau validate și primeau `ErrorInfo`.
- **Componenta de sănătate `cameras`** apare în `GetHubInfo`. E `DEGRADED` cât timp o cameră nu e OK, de exemplu cu ceasul decalat.
- **Simulatorul are `SetAccount`**, ca testul santinelă să poată schimba parola camerei la mijlocul testului.
- **`ApplyStreamProfile` schimbă camera înainte de tranzacția reviziei.** Camera nu poate intra în tranzacția catalogului. Revizia e verificată înainte de orice cerere către cameră. Dacă totuși o altă schimbare trece în cele câteva secunde ale reanalizei, sau reanaliza eșuează, camera rămâne cu profilul nou, iar următoarea probă îl înregistrează.
- **Blocarea numără fiecare login refuzat de cameră**, nu fiecare operație: un login ONVIF încearcă mai multe metode. Login-urile aceleiași camere trec pe rând, iar cheia e host-ul normalizat (litere mici, fără punctul final) și portul. Astfel camera vede cel mult 3 refuzuri la 60 s.
- **Credențialele din query-ul URL-ului RTSP** (`usr`, `pwd` și altele, la Foscam sau unele Uniview) sunt sigilate cu restul login-ului. Nu apar în `rtsp_path` și nici în răspunsuri.
- **URI-ul fluxului primit prin ONVIF e mutat pe host-ul camerei**, cu portul lui, la fel ca URI-ul imaginii. Login-ul nu pleacă spre un host pe care proprietarul nu l-a scris.

## Ce nu intră aici

- **Pentru alte planuri:**
  - **F1-03:** live-ul și imaginea camerei în aplicație.
  - **F1-04:** înregistrarea și abonarea continuă la evenimente. Proba de aici doar verifică dacă abonarea reușește și dacă vine un eveniment.
  - **F1-06:** textele ghidurilor pe mărci, cu capturi, în aplicație.
  - **F1-08:** scanarea reală pe un /24 din laborator (FLW-06).
  - **F1-11 sau Faza 2:** verificarea porturilor expuse, prin cloud.
  - **După Faza 0-bis:** feed-ul semnat de vulnerabilități.
- **Ce nu face:**
  - Hub-ul nu transcodează (X4).
  - Nu se schimbă NTP-ul pe cameră; propunerea e doar un pas din probă, cu ghid.
  - Nu se verifică limita de camere a nivelului hardware (HUB-34). Aceasta vine cu `live`/`recorder`, când contează bugetul.
- **Simulatorul.** Lista planurilor zicea `e2e/simulators/`. Planul refolosește simulatorul existent din c2, mutat în `hub/internal/cameras/onviftest`, ca să nu existe două camere simulate. F1-08 îl poate împacheta ca imagine pentru laborator.
