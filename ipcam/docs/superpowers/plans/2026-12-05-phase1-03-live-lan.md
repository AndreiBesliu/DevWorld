# F1-03: Live pe LAN — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

> **Stare:** aprobat de proprietar pe 2026-12-05 („Da, doar tu”: execuție nativă, apoi o revizie a întregii ramuri), cu abaterea de la T10 (devenită T48 în spec). Al treilea plan din lista Fazei 1 aprobată (`2026-11-29-phase1-roadmap.md`), după F1-02.

**Pe scurt (pentru proprietar).** După acest plan, hub-ul trimite imagine live pe rețeaua de acasă. Ce face:
- se conectează o singură dată la fiecare flux al fiecărei camere, oricâte ecrane privesc;
- își creează la prima pornire o „carte de identitate” (o cheie) pe care telefonul o fixează la împerechere;
- scrie tichetul de împerechere în `pairing/ticket.txt` și, pe un hub fără proprietar, îl arată 30 de minute pe pagina `http://<IP>:7443/pair`;
- primește dispozitivul împerecheat pe portul 7443 (HTTPS cu certificat propriu) și îi trimite video printr-o singură conexiune WebRTC, cu toate plăcile din grilă și cu canalul de comenzi;
- refuză sesiunile peste limita hardware-ului.

Tot nu se vede nimic în aplicație: ecranele vin în F1-06, iar aplicația de Windows în F1-07. Totul se verifică automat în CI, cu un client WebRTC de test scris în Go și cu camere simulate, pe Linux și Windows.

**O decizie tehnică pe care o propun (abatere de la spec, T10).** Spec-ul spune că modulul `live` folosește pachetele go2rtc, într-un fork copiat în repo. Propun în schimb codul de flux din spike-ul video (gortsplib, deja folosit de hub, plus cache-ul de GOP), care a trecut porțile G5–G7 pe telefonul, PC-ul și browserele tale. Motive: o dependență și un fork mai puțin de întreținut, digest SHA-256 deja inclus în gortsplib (go2rtc avea nevoie de patch, K2), și cod deja măsurat pe dispozitivele reale. Interfața `live.Gateway` (ARH-05) rămâne cea din spec, deci motorul se poate schimba mai târziu. Dacă aprobi planul, actualizez și T10 în spec.

**Goal:** Add live view on the LAN (§8.3, F1.X2): the hub identity key `HIK`, local pairing, the `live` ingest and fan-out, the `session` WebRTC manager with the `rpc` data channel bridge (§7.6), `SessionService.Hello`, `LiveService`, and `lanapi` (HTTPS on 7443 with a self-signed certificate, `LanService`, the `/pair` page and mDNS).

**Architecture:**
- **Contract.** New package `ipcam.rtc.v1` (`Frame`, §7.6) with golden byte vectors. `ipcam.hub.v1` gains `SessionService`, `LiveService` and `LanService`. `ipcam.common.v1` gains `PairingTicket`.
- **Identity.** `crypto` gains `Identity`: an Ed25519 `HIK` sealed with the existing `Sealer`, the `dns_label`, the fingerprint, and one signing function per transcript the spec names.
- **Pairing and trust.** A new `pairing` package owns the ticket (128 bits, 10 min, single use, rotated), `ticket.txt` and the trusted-device list (catalog migration 7). In Phase 1a there are no accounts, so the claim proof uses an empty `account_id`. F1-11 binds the owner to an account.
- **Live.** A new `live` package ports the c0b spike's `source` package (gortsplib client, Annex-B, GOP cache) behind `live.Gateway` (§4.4). There is one upstream connection per camera and profile, always on, with a 1→60 s backoff plus jitter. Credentials come from `cameras` in memory only.
- **Session.** A new `session` package ports the spike's `session` package (slots, codecs, `ReplaceTrack`-style source switch, RTP rewrite) and replaces the spike's JSON channel with the `rtc.v1` bridge to the existing connect-go handler. The ICE UDP mux is on 7445. NACK and TWCC interceptors are on. A PLI resends the cached GOP.
- **LAN API.** A new `lanapi` package serves one listener on 7443. It reads the first byte: TLS goes to the `LanService` handler with the self-signed certificate; plain HTTP serves only `/pair` (T36) and answers 404 otherwise. It also announces `_ipcam-hub._tcp` over mDNS.
- **Access.** `rpc` services other than `LanService` stay off the LAN listener (T12): they are reached only through a session's data channel, after `Hello`, and through the loopback `--debug-listen`.

**Tech Stack:** Go 1.27.4; pion/webrtc v4 (as the spike, v4.2.22), pion/ice v4, pion/mdns v2; gortsplib v5 and mediacommon v2; connect-go; protovalidate; `rsc.io/qr` (BSD-3-Clause) for the ASCII QR in `ticket.txt`; crypto/ed25519, crypto/ecdsa, crypto/x509 from the standard library.

**Spec:** `ipcam/docs/superpowers/specs/2026-10-17-ipcam-design.md`: §4.2 (ports), §4.3, §4.4 (`live.Gateway`, `session.Manager`), §4.8 (sessions per tier), §4.9 (`pairing/`), §7.6 (framing, CTR-09, CTR-10), §7.8 (`SessionService`, `LiveService`, `LanService`, `PairingTicket`), §8.1 (F1 steps 2–3, 5–7, X1, X2, X3, FLW-01, FLW-28), §8.3 (F3 steps 1, 3, 5–7, 10, X2, X4, FLW-11, FLW-13, FLW-30), §10.3 (`HIK`, `DK`), §11.3, §11.5, and HUB-01, HUB-02, HUB-05, HUB-06, HUB-26, HUB-27, T04, T12, T19, T24, T25, T36, T42, A6, A7.

## Global Constraints

**Scope**
- Only `ipcam/` and `.github/workflows/ipcam-*.yml` change, as in F1-01 and F1-02.
- Phase 1a costs nothing: no domain, no cloud, no paid service.
- Code, identifiers, comments and commit messages are in English.
- CI builds and tests on Linux and Windows, and builds for arm64 and armv7. Every pinned version is a release at least two weeks old.

**Ports (HUB-02, ARH-02)**
- On the LAN the hub listens only on 7443/tcp, 7445/udp and 5353/udp. Everything else listens on 127.0.0.1.
- 7443 and mDNS bind only to private interfaces (RFC 1918, RFC 4193, link-local). 7445 binds to all, as §4.2 says.
- Tests take the ports from options, so they run in parallel; the defaults are the spec's.

**Secrets**
- The private `HIK`, the TLS key and the pairing secret exist in plaintext only in memory. On disk they are sealed (`HIK`, TLS key) or in `pairing/ticket.txt` with the strict ACL already used by `strictfile_*.go`.
- No log line, audit detail, RPC response or error holds a pairing secret, a private key or a camera credential. The ticket appears only in `ticket.txt`, on `/pair` and, on Docker, in the log line written for the owner by design (§8.1 step 3); that one line is the documented exception and goes through a dedicated logger call, `logging.OwnerNotice`.

**Identity and trust**
- Signatures are exactly those the spec names, with these domain prefixes: `"ipcam-lan-id-v1" ‖ nonce_client ‖ hub_id ‖ SHA-256(SPKI)` (GetIdentity, §11.5 modes 1 and 2); `sha256(offer) ‖ answer ‖ session_id` (SDP answer, §8.3 step 3); `"ipcam-rtc-v1" ‖ role ‖ session_id ‖ fp_client ‖ fp_hub ‖ client_nonce` (Hello, CTR-10); `"ipcam-claim-v1" ‖ hub_id ‖ account_id ‖ dk_public ‖ nonce` (claim HMAC, §8.1 step 5). Each variable-length field is length-prefixed (uint16 big-endian) so the transcript cannot be split two ways.
- `HIK` is Ed25519. `DK` is ECDSA P-256 with IEEE-P1363 `r‖s` signatures and SPKI public keys (§10.3, APP-20).
- The fingerprint is the first 16 hex characters of SHA-256(`HIK` public), in groups of 4 (T24).
- A hub with an owner refuses `PairDevice` with `failed_precondition` (X3). There is one owner grant, with every permission (O8.8).

**Sessions**
- One PeerConnection per session (A7, FLW-11). The first call is `SessionService/Hello`; any other first call gets `unauthenticated` and the session is closed (CTR-10).
- Limits from §7.6: SCTP message ≤ min(64 KiB, negotiated), `rpc` message ≤ 4 MiB, 32 concurrent calls, unary timeout 15 s, PTZ 2 s.
- Concurrent sessions per tier (§4.8, HUB-26): H1 2, H2 4, H3 3, H4 2, H1b 1, H1c 1. Over the limit, `Offer` answers `resource_exhausted`.

## Review Focus

1. **A viewer disappears mid-move.** The data channel closes during `ContinuousMove`; the simulated camera gets `Stop` in ≤ 1.2 s (FLW-13, X4). Test in Task 8.
2. **A slot switch shows the wrong camera.** After 50 page switches, no frame of the old camera arrives after `SlotBound.first_rtp_timestamp`, and RTP timestamps stay monotonic per sender (FLW-30). Test in Task 6.
3. **A camera drops and comes back.** The upstream reconnects with backoff 1→60 s plus jitter; subscribers keep their slot and get frames again from the next keyframe; HUB-01 still counts one RTSP session (X2). Test in Task 4.
4. **A stranger on the LAN.** A device that is not on the trust list, a forged Hello, a wrong DTLS fingerprint, a second `PairDevice` with a used ticket, a `Host` header for another name, and a CORS origin outside §11.5 are all refused, and nothing is written. Tests in Tasks 3, 7 and 9.
5. **Hostile bytes on the data channel.** Malformed, oversized or endless `Frame`s, a 33rd call and a call before `Hello` end in a typed error or a closed session, never a panic or a leak (fuzz in Task 5, tests in Task 7).

---

## Files

| Path | Responsibility |
|---|---|
| `contract/proto/ipcam/rtc/v1/frame.proto` | `Frame` and friends, §7.6 verbatim |
| `contract/proto/ipcam/hub/v1/session.proto`, `live.proto`, `lan.proto` | `SessionService`, `LiveService`, `LanService` |
| `contract/proto/ipcam/common/v1/pairing.proto` | `PairingTicket` |
| `contract/testdata/rtc/*.bin`, `*.json` | golden vectors: unary, server-stream, client-stream, bidi, error (CTR-09) |
| `hub/internal/crypto/identity.go` | `Identity`: `HIK`, `dns_label`, fingerprint, transcript signing |
| `hub/internal/catalog/migrations.go` | migration 7: `trusted_devices` |
| `hub/internal/pairing/` | ticket, `ticket.txt`, QR, claim proof, trust list |
| `hub/internal/live/` | `Gateway`, upstream ingest, GOP cache, status |
| `hub/internal/rtcbridge/` | `Frame` codec, fragmentation, call table, connect bridge |
| `hub/internal/session/` | `Manager`, PeerConnection, slots, codecs, Hello, limits |
| `hub/internal/rpc/session_service.go`, `live_service.go` | the connect handlers |
| `hub/internal/lanapi/` | 7443 listener, TLS cert, `LanService`, `/pair`, Host and CORS checks, mDNS |
| `hub/cmd/ipcam-hub/serve.go` | wiring; components `live`, `session`, `lanapi` |
| `hub/cmd/ipcam-hub/live_e2e_test.go` | the end-to-end test with a Go Pion client |
| `.github/workflows/ipcam-hub.yml` | new packages, fuzz targets, the e2e test |

---

### Task 1: The contract

**Files:**
- Create: the four `.proto` files above; `contract/testdata/rtc/`
- Modify: `apps/packages/core/src/errors/*` only if a new `ErrorReason` is needed (none is planned)
- Test: `contract/gen/go/.../rtc_golden_test.go`, the TS golden test in `apps/packages/api`

**Interfaces:**
- Produces:
  - `ipcam.rtc.v1.Frame{call_id, oneof body{open, message, close, cancel, half_close}, continued}`, `CallOpen{procedure, metadata, timeout}`, `CallClose{status, bulk_bytes}`, `Cancel{}`, `HalfClose{}` (§7.6). `common.v1.Status{code, error_info}` if F1-01 did not already define it.
  - `SessionService.Hello(HelloRequest{protocol, device_public_key, client_nonce, signature}) → HelloResponse{hub_id, grant{role, permissions}, signature}`. `enrollment_proof` is reserved (Phase 3).
  - `LiveService.SetView(SetViewRequest{repeated SlotView{slot uint32, camera_id, quality: MAIN|SUB|OFF}}) → SetViewResponse{repeated SlotEpoch{slot, binding_epoch uint64}}`; `Negotiate(NegotiateRequest{offer_sdp}) → NegotiateResponse{answer_sdp, signature}`; `WatchLiveEvents(WatchLiveEventsRequest{}) → stream LiveEvent{oneof SlotBound{slot, camera_id, epoch, first_rtp_timestamp uint32} | QualityChanged{slot, quality, reason}}`.
  - `LanService.GetIdentity(GetIdentityRequest{nonce bytes(32)}) → GetIdentityResponse{hub_id, hub_public_key, fingerprint, owned bool, signature}`; `PairDevice(PairDeviceRequest{ticket_id, dk_public, nonce bytes(16), proof bytes(32), device_name}) → PairDeviceResponse{result: PairingResult{hub_id, dk_public, role}, signature}`; `Offer(OfferRequest{offer_sdp}) → OfferResponse{session_id, answer_sdp, signature}`; `Trickle(TrickleRequest{session_id, candidate}) → TrickleResponse{}`.
  - `common.v1.PairingTicket{hub_id, hub_public_key, ticket_id, secret bytes(16), expires_at, cloud_url (empty in 1a), dns_label, repeated lan_ips}`.
  - Validation: every byte field has an exact length; SDP ≤ 64 KiB; slot < 64; `procedure` matches `^/ipcam\.hub\.v1\.[A-Za-z]+/[A-Za-z]+$`.

- [ ] **Step 1:** Write the protos with protovalidate rules, run `tools/scripts/gen-contract.sh`; `buf lint` and `buf breaking` pass.
- [ ] **Step 2:** Write the golden vectors (one file per call shape, plus an error `CallClose` with `ErrorInfo`), and a Go and a TS test that decode each vector and re-encode it byte for byte.
- [ ] **Step 3:** Run both tests; they pass. Commit `ipcam: add the rtc.v1 frame, session, live and LAN services to the contract`.

### Task 2: The hub identity

**Files:**
- Create: `hub/internal/crypto/identity.go`, `identity_test.go`

**Interfaces:**
- Consumes: `crypto.Sealer` (F1-01).
- Produces:
  - `LoadOrCreateIdentity(ctx, s Sealer, keysDir string, rand io.Reader) (*Identity, error)`: creates `keys/hik.sealed` (label `"hik"`) and `keys/dns_label` on first start, loads them after.
  - `(*Identity) Public() ed25519.PublicKey`, `DNSLabel() string` (16 random bytes, lowercase base32 without padding, T25), `Fingerprint() string` (`"a1b2 c3d4 e5f6 0718"`).
  - `SignLanID(nonce []byte, hubID string, spki []byte) []byte`, `SignAnswer(offer, answer, sessionID string) []byte`, `SignHello(sessionID string, fpClient, fpHub, clientNonce []byte) []byte`, `SignPairingResult(r *commonv1.PairingResult...) []byte`, each building the transcript named in the Global Constraints through one unexported `transcript(parts ...[]byte) []byte`.
  - `VerifyDevice(dkSPKI, msg, sigP1363 []byte) error` for ECDSA P-256 `r‖s`.

- [ ] **Step 1: Failing tests.** `TestIdentity_StableAcrossRestarts` (same public key and label after a reload); `TestIdentity_SealedOnDisk` (the private key bytes do not appear in `keys/`); `TestIdentity_Fingerprint` (a fixed key gives a fixed 19-character string); `TestTranscript_LengthPrefixed` (`transcript("ab","c") != transcript("a","bc")`); `TestVerifyDevice_P1363` (a WebCrypto-format fixture from `contract/testdata/` verifies, a DER signature is refused).
- [ ] **Step 2:** Run; they fail. **Step 3:** Implement. **Step 4:** Run; they pass. **Step 5:** Commit `ipcam: add the hub identity key (HIK)`.

### Task 3: Pairing and the trust list

**Files:**
- Modify: `hub/internal/catalog/migrations.go`, `phase1_test.go` (migration 7)
- Create: `hub/internal/pairing/ticket.go`, `trust.go`, `ticketfile.go`, tests

**Interfaces:**
- Consumes: `Identity` (Task 2), `catalog.DB`, `audit` (F1-01), the strict-file helpers from `cmd/ipcam-hub/strictfile_*.go`, moved to `hub/internal/datadir/strictfile_*.go`.
- Produces:
  - Migration 7: `trusted_devices(device_id TEXT PRIMARY KEY, dk_spki BLOB NOT NULL UNIQUE, name TEXT NOT NULL, role TEXT NOT NULL CHECK(role='owner'), pinned_via TEXT NOT NULL CHECK(pinned_via IN ('qr','ticket_file')), added_at_ms INTEGER NOT NULL)`.
  - `pairing.New(Deps{DB, Identity, HubID, PairingDir, LANIPs func() []netip.Addr, Now, Rand, Audit, Log}) *Pairing`.
  - `(*Pairing) Current() (*commonv1.PairingTicket, error)`: the live ticket; a new one when the old expired or was used (10 min, single use, FLW-01). Each new ticket rewrites `ticket.txt`.
  - `(*Pairing) Claim(ctx, req *hubv1.PairDeviceRequest) (*hubv1.PairDeviceResponse, error)`: checks the HMAC with `account_id = ""`, consumes the ticket, adds the owner in one transaction with an audit event `pairing.claimed`. Errors: `PAIRING_EXPIRED` for an unknown, used or expired ticket (X1); `failed_precondition` when an owner exists (X3); `invalid_argument` for a bad proof, after a constant-time compare.
  - `(*Pairing) Owned(ctx) (bool, error)`, `Trusted(ctx, dkSPKI []byte) (Device, bool, error)`.
  - `ticket.txt` holds three blocks: the base64url `PairingTicket` (T42), an ASCII QR of the same string (`rsc.io/qr`, level M), and the fingerprint.
- Rate limit: 5 failed claims per minute per ticket, then the ticket rotates.

- [ ] **Step 1: Failing tests.** `TestTicket_RotatesAfterExpiry` (fake clock at 10 min 1 s gives a new ticket id); `TestClaim_SingleUse` (second claim with the same ticket → `PAIRING_EXPIRED`); `TestClaim_WrongProofWritesNothing`; `TestClaim_OwnedHubRefuses` (`failed_precondition`); `TestClaim_Audited`; `TestTicketFile_ACL` (Windows: only Administrators and the installing user; Linux: 0600); `TestTicketFile_RoundTrip` (the base64url block decodes to `Current()`); `TestMigration_TrustedDevices`.
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add local pairing and the trust list`.

### Task 4: `live`, the ingest and fan-out

**Files:**
- Create: `hub/internal/live/gateway.go`, `upstream.go`, `gop.go`, `annexb.go`, `status.go`, tests (port from `tools/spikes/video/source/` with its tests)
- Modify: `hub/internal/cameras/service.go` (add `StreamSources`), `hub/internal/rtsptest/rtsptest.go` (session counter, disconnect)

**Interfaces:**
- Consumes: `cameras.Service.StreamSources(ctx) ([]cameras.StreamSource, error)` with `StreamSource{CameraID, Profile ("main"|"sub"), URL, User, Pass string}`, built with the sealed credentials and `withQuery`; and `cameras.Deps.OnStreamsChanged func()`, called after each committed camera change.
- Produces (§4.4):
  - `type Gateway interface { Apply(ctx, want []StreamSpec) error; Subscribe(ctx, cam string, p Profile) (Source, error); Status(cam string, p Profile) StreamStatus }`. `RestreamURL` comes in F1-04.
  - `StreamSpec{CameraID string; Profile Profile; URL, User, Pass string}`; `Source interface{ Codec() Codec; Next(ctx) (AccessUnit, error); Close() }`; `AccessUnit{NALUs [][]byte; PTS time.Duration; Key bool}`; `Codec{Name ("h264"|"h265"), SPS, PPS, VPS []byte, ProfileIDC byte}`.
  - `StreamStatus{State (CONNECTING|LIVE|DOWN), Bitrate, FPS float64, LastKeyframe time.Time, LastError string}`, with no URL and no credential.
  - `New(Options{Now, Log, Health func(cam string, p Profile, st StreamStatus), Backoff func(attempt int) time.Duration}) *gateway`.
- Rules: one upstream per (camera, profile), whatever the number of subscribers (HUB-01); always on while the spec is applied; a new subscriber starts with the cached GOP, sent at once with compressed timestamps (HUB-06, HUB-27); a slow subscriber drops to the next keyframe instead of blocking the upstream; backoff 1 s doubling to 60 s with ±20 % jitter, reset after 30 s live (§13.2); `Apply` diffs, so an unchanged spec keeps its connection.

- [ ] **Step 1: Failing tests.** `TestGateway_OneUpstreamPerProfile` (rtsptest counts 1 RTSP session with 6 subscribers on main and 1 on sub; HUB-01); `TestGateway_NewSubscriberStartsAtKeyframe`; `TestGateway_ReconnectBackoff` (server drops, fake clock: attempts at 1, 2, 4 s ±20 %, subscribers resume at the next keyframe); `TestGateway_SlowSubscriberDoesNotStall` (one subscriber never reads; another still gets every frame); `TestGateway_ApplyKeepsUnchanged`; `TestGateway_StatusHasNoCredentials`; `TestCameras_StreamSourcesCarryCreds` (in `cameras`).
- [ ] **Step 2–4:** fail, implement (port the spike's GOP cache and RTSP client; keep its tests that still apply), pass with `-race`. **Step 5:** Commit `ipcam: add the live gateway`.

### Task 5: The data-channel bridge (`rtcbridge`)

**Files:**
- Create: `hub/internal/rtcbridge/codec.go`, `calls.go`, `bridge.go`, tests, `FuzzFrameDecode`

**Interfaces:**
- Consumes: a `Channel` interface `{ Send([]byte) error; BufferedAmount() uint64; OnBufferedAmountLow(func()); MaxMessageSize() int }` (Pion's `*webrtc.DataChannel` satisfies it through a small adapter in `session`), and an `http.Handler` (the existing `rpc.New` handler).
- Produces:
  - `New(Options{Handler http.Handler, Channel Channel, Authorize func(procedure string) error, Log}) *Bridge`; `(*Bridge) Receive(msg []byte)`; `Close(reason)`.
  - Fragmentation by `continued` at min(64 KiB, `MaxMessageSize`); reassembly limit 4 MiB, else `resource_exhausted` on that call; at most 32 open calls, the 33rd gets `resource_exhausted`; `cancel` cancels the request context; back-pressure pauses sends above 1 MiB buffered and resumes below 256 KiB.
  - The bridge builds a Connect request: `application/proto` for unary calls, `application/connect+proto` with the 5-byte envelope for streams; the frame `message` carries the bare protobuf (§7.6). `CallClose.status` carries the Connect code and `ErrorInfo`. Unary timeout 15 s, `PtzService/*` 2 s, streams unbounded.
  - `Authorize` runs before the handler. Session uses it for Hello-first (CTR-10) and permission checks.

- [ ] **Step 1: Failing tests.** `TestBridge_GoldenVectors` (each `contract/testdata/rtc` vector through the bridge gives the recorded reply); `TestBridge_Fragmentation` (a 3 MiB reply arrives in ≤ 64 KiB frames and reassembles); `TestBridge_TooLarge`; `TestBridge_33rdCall`; `TestBridge_CancelStopsHandler`; `TestBridge_BackPressure`; `FuzzFrameDecode` (no panic, no allocation over 4 MiB + 64 KiB).
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add the rtc.v1 bridge to the connect handlers`.

### Task 6: `session`, the PeerConnection manager

**Files:**
- Create: `hub/internal/session/manager.go`, `pc.go`, `slots.go`, `codecs.go`, `rewrite.go`, `limits.go`, tests (port from `tools/spikes/video/session/`)

**Interfaces:**
- Consumes: `live.Gateway` (Task 4), `crypto.Identity` (Task 2), `rtcbridge` (Task 5), the `rpc` handler, `health.Tier` (Step 3 below).
- Produces (§4.4):
  - `New(Options{Live, Identity, HubID, Handler http.Handler, Trust func(ctx, dk []byte) (pairing.Device, bool, error), ICEPort int (7445), MDNS bool, Tier health.Tier, Now, Log}) (*Manager, error)`.
  - `(*Manager) Accept(ctx, offerSDP string) (sessionID, answerSDP string, sig []byte, err error)`: answer signed with `SignAnswer`; `resource_exhausted` over the tier limit (HUB-26).
  - `(*Manager) AddCandidate(sessionID, candidate string) error`, `Close(sessionID string, reason commonv1.ErrorReason)`.
  - Per session: `SetView(ctx, []SlotView) ([]SlotEpoch, error)`, `Negotiate(ctx, offer) (answer, sig, error)`, `Events() <-chan *hubv1.LiveEvent`, used by the `LiveService` handler through `session.FromContext(ctx)`.
  - `health.Tier` (H1, H2, H3, H4, H1b, H1c) with `MaxSessions()`; `health.DetectTier(roots)` reuses the Pi model and core detection of `diag_host.go`.
- Rules: one ICE UDP mux on the ICE port for all sessions; mDNS resolution of `.local` candidates; interceptors NACK (512 packets), TWCC, RTCP reports; on PLI or FIR, resend the cached GOP; H.264 payload chosen by `profile_idc` with `level-asymmetry-allowed=1`; H.265 only when offered (A6); RTP timestamps (90 kHz) and sequence numbers rewritten per sender so they stay monotonic across source switches; `SlotBound` sent when the first frame of the new binding is written.

- [ ] **Step 1: Failing tests** (a Pion client in the test, rtsptest cameras): `TestSession_OnePeerConnection` (4 slots, one transport, page switch does not renegotiate; FLW-11); `TestSession_SlotContract` (50 switches, no old-camera frame after `first_rtp_timestamp`, timestamps monotonic; FLW-30); `TestSession_FirstFrameSub` (p90 of 50 `SetView` ≤ 1.5 s, sub GOP 1 s; HUB-06); `TestSession_FirstFrameMain` (p90 ≤ 1.5 s, GOP 2 s and 4 s; HUB-27); `TestSession_AddedLatency` (p95 of the time from upstream access unit to RTP write ≤ 150 ms; HUB-05); `TestSession_TierLimit` (H1b: second `Accept` → `resource_exhausted`); `TestSession_AnswerSigned`; `TestSession_H264ProfileMatch` and `TestSession_H265OnlyWhenOffered` (ported from the spike).
- [ ] **Step 2–4:** fail, implement, pass with `-race`. **Step 5:** Commit `ipcam: add the WebRTC session manager`.

### Task 7: `SessionService.Hello` and permissions

**Files:**
- Create: `hub/internal/rpc/session_service.go`, `hub/internal/session/hello.go`, tests
- Modify: `hub/internal/rpc/server.go` (Deps gets `Sessions`), `errors.go`

**Interfaces:**
- Consumes: `Identity.SignHello`, `VerifyDevice`, `pairing.Trusted`, the bridge's `Authorize`.
- Produces: the Hello handler (transcript of CTR-10 with both DTLS fingerprints read from the PeerConnection), `session.Grant{Role, Permissions}`, and `rpc.RequiredPermission(procedure string) (commonv1.Permission, bool)`: a table mapping every `ipcam.hub.v1` procedure to its permission (§7.8). `Authorize` refuses: any call before Hello (`unauthenticated`, then the session closes); a procedure missing from the table (`permission_denied`); a permission the grant lacks (`permission_denied` with `PERMISSION_NOT_GRANTED`); any `LanService` procedure (`unimplemented`, T12).

- [ ] **Step 1: Failing tests.** `TestHello_FirstCall` (`ListCameras` first → `unauthenticated`, session closed); `TestHello_UntrustedDevice` (`DEVICE_NOT_TRUSTED`); `TestHello_WrongSignature`; `TestHello_FingerprintMismatch` (signature over another DTLS fingerprint fails); `TestHello_OwnerGrant`; `TestPermissions_EveryProcedureMapped` (iterates the generated service descriptors; fails on an unmapped one).
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add session Hello and per-call permissions`.

### Task 8: `LiveService` and PTZ over the session

**Files:**
- Create: `hub/internal/rpc/live_service.go`, tests
- Modify: `hub/internal/cameras/ptz_service.go` (session-bound auto-stop)

**Interfaces:**
- Consumes: the per-session API of Task 6.
- Produces: `SetView`, `Negotiate`, `WatchLiveEvents` handlers; `LIVE_VIEW` required; an audit event `live.view` per camera when a slot starts showing it. When a session closes, `cameras.Mover` gets `StopAll(sessionID)` so a camera moved by that session stops at once (X4).

- [ ] **Step 1: Failing tests.** `TestLive_SetViewReturnsEpochs`; `TestLive_WatchEventsSlotBound`; `TestLive_UnknownCamera` (`not_found`, no slot changes); `TestPTZ_SessionDropStops` (data channel closed mid-move → simulator sees `Stop` ≤ 1.2 s; FLW-13).
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: serve LiveService over the session`.

### Task 9: `lanapi`

**Files:**
- Create: `hub/internal/lanapi/listener.go`, `cert.go`, `service.go`, `pairpage.go`, `guard.go`, `mdns.go`, tests
- Create: `hub/internal/lanapi/pairpage.html` (embedded, static, no script)

**Interfaces:**
- Consumes: `Identity`, `Pairing`, `session.Manager`, `datadir.Layout` (`certs/`, `keys/`).
- Produces:
  - `New(Options{Addr (":7443"), Interfaces func() []netip.Prefix, Identity, Pairing, Sessions, CertDir, Sealer, StartedAt, Now, MDNS bool, Log}) (*Server, error)`; `Serve(ctx) error`.
  - Certificate: ECDSA P-256 key sealed (label `"lan-tls"`), self-signed, 825 days, SANs = the hub's private IPs and `<dns_label>.local`; regenerated when the IP set changes. `GetIdentity` signs `SHA-256(SPKI)` of this certificate (§11.5 mode 2).
  - First-byte mux: `0x16` → TLS + `LanService` (connect handler); anything else → plain HTTP: `GET /pair` while unowned and within 30 min of start (FLW-28), else 404.
  - Guards: the TLS listener answers only on private source addresses; `Host` must be one of the hub's own IPs (with port) or `<dns_label>.local`, else 421; CORS allows exactly the §11.5 origins (`capacitor://localhost`, `https://localhost`, `http://tauri.localhost`, `https://tauri.localhost`); the cloud origins arrive with the domain.
  - mDNS: announce `_ipcam-hub._tcp` port 7443 with TXT `v=1` only; the hub id is not broadcast (identity is checked with `GetIdentity`).
  - `PairDevice` calls `Pairing.Claim`; `Offer` calls `Sessions.Accept`; `Trickle` calls `AddCandidate`. Only `PairDevice` and `GetIdentity` work without a trusted device: `Offer` itself needs no device key (the Hello does), as §8.3 says.

- [ ] **Step 1: Failing tests.** `TestLan_GetIdentityCoversSPKI` (client reads the cert, verifies the signature with the pinned key); `TestLan_PairPageWindow` (unowned at 0 min → 200 with the QR; at 30 min 1 s → 404; after a claim → 404; after a restart while unowned → 200; FLW-28); `TestLan_PairPageNoScript`; `TestLan_HostGuard` (`Host: evil.example` → 421); `TestLan_CORS` (each allowed origin passes its preflight, `https://evil.example` fails); `TestLan_OnlyLanService` (`/ipcam.hub.v1.CameraService/ListCameras` over 7443 → 404); `TestLan_CertStableAcrossRestart`; `TestLan_MDNSAnnounces` (Linux only, as the spike's `mdns_linux_test.go`).
- [ ] **Step 2–4:** fail, implement, pass. **Step 5:** Commit `ipcam: add the LAN HTTPS endpoint and the pair page`.

### Task 10: Wiring, the end-to-end test and CI

**Files:**
- Modify: `hub/cmd/ipcam-hub/serve.go`, `serve_test.go` (7 components), `sentinel_test.go`
- Create: `hub/cmd/ipcam-hub/live_e2e_test.go`, `ports_test.go`
- Modify: `.github/workflows/ipcam-hub.yml`, the plan's "Abateri" section, spec T10 (if the owner approves the deviation)

**Interfaces:**
- Consumes: everything above.
- Produces: `serve` flags `--lan-port` (7443), `--ice-port` (7445), `--no-mdns` (tests); components `live`, `session`, `lanapi`; on Docker (`IPCAM_DOCKER=1`) the ticket goes to `logging.OwnerNotice` at start.

- [ ] **Step 1: Failing tests.**
  - `TestE2E_PairAndWatch`: start `serve` with an ONVIF sim and an RTSP sim; read `pairing/ticket.txt`; `GetIdentity` over 7443 (pin from the ticket, check the SPKI signature); `PairDevice`; `Offer` with a Pion client; verify the answer signature; Hello; `SetView` 4 slots; frames arrive on all 4; FLW-05 lab part: from `serve` start to first frame ≤ 60 s.
  - `TestE2E_PairAgainRefused` (second device → `failed_precondition`).
  - `TestPorts_OnlySpecPortsOnLAN` (HUB-02: list the process's sockets with `gopsutil`-free code, `/proc/net` on Linux and `GetExtendedTcpTable`/`GetExtendedUdpTable` on Windows; non-loopback ones are exactly 7443/tcp, 7445/udp, 5353/udp).
  - `TestSentinel_PairingSecretAndKeys`: after the e2e, the pairing secret, the private `HIK` and the TLS key appear in no file under `<data>` except `pairing/ticket.txt`, and in no log line except the one `OwnerNotice` line on Docker.
- [ ] **Step 2–4:** fail, wire, pass on Linux; push and check Windows in CI.
- [ ] **Step 5:** CI: add the new packages to `PKGS`, the e2e and ports tests to the serve step, `FuzzFrameDecode` to the fuzz step (30 s); the armv7 build already covers the new code.
- [ ] **Step 6:** Record the deviations in "Abateri de la plan, în timpul execuției". Commit `ipcam: wire live view, sessions and the LAN API into serve`.

---

## Ce nu intră aici (și unde intră)

- MSE peste canalul `bulk` și snapshot-ul de rezervă al playerului: F1-06, împreună cu playerul.
- Restream-ul RTSP pe 127.0.0.1 pentru MediaMTX: F1-04.
- Plafonul de bandă la distanță și scara de coborâre a calității (§8.3 pașii 9–10, în afară de NACK/TWCC/PLI): odată cu accesul de la distanță (Faza 2).
- Varianta cu cod, revendicarea prin cloud și legarea de cont: F1-11.
- Pluginul `lan-http` și APP-23 pe partea de aplicație: F1-07. Hub-ul de aici semnează deja SPKI-ul.
- „Resetare proprietar” (X3) din aplicație: F1-07; comanda `ipcam-hub reset-owner` intră aici doar dacă e nevoie în teste.

## Abateri de la plan, în timpul execuției

- **Task 2.** `Identity` expune constructorii de transcript (`LanIDTranscript`, `AnswerTranscript`, `HelloTranscript`, `ClaimTranscript`) și un singur `Sign`, în locul câte unei metode `Sign...` pe fiecare transcript. Nu există fixture P1363 din WebCrypto în `contract/testdata/`: testul semnează în Go în formatul `r‖s` și verifică faptul că DER e refuzat.
- **Task 3.** ACL-ul pe `ticket.txt` (Windows) stă în `pairing`, nu în `datadir`. `PairingResult` poartă `Grant`-ul proprietarului.
- **Task 1/9.** `GetIdentityResponse` are în plus `signature_no_spki`, semnătura fără SPKI pentru clienții care nu pot citi certificatul (§11.5 modul 1).
- **Task 4.** `live.Stream` dă GOP-ul și un canal (`Subscribe`), nu callback-uri. Testul abonatului lent e la nivelul GOP-ului (`gop_test.go`).
- **Task 5.** `Authorize` din punte primește și contextul apelului (ca să găsească sesiunea).
- **Task 6.** Evenimentele live vin prin `Session.Watch()`, nu printr-un `Events()`.
- **Task 7.** `Hello` și `Grant` stau în `session`; `Authorize` (harta permisiunilor) stă în `rpc`.
- **Task 8.** Oprirea PTZ la închiderea sesiunii e `cameras.Service.StopAll(sessionID)` (peste `Mover.StopOwned`): oprește doar mișcarea armată pornită de acea sesiune. `Session.SetView` întoarce și camerele care încep să fie afișate, pentru `live.view` din audit.
- **Task 9.** Handler-ul `LanService` stă în `rpc/lan_service.go` (`rpc.NewLan`), ca să folosească aceleași interceptoare (validare, `ErrorInfo`); `lanapi` are ascultătorul, certificatul, gărzile, pagina `/pair` și mDNS. `PairDevice` pe un hub cu proprietar dă `failed_precondition` înainte de a verifica biletul. Răspunzătorul mDNS e scris peste `x/net/dns/dnsmessage`, fără dependență nouă (orice dependență nouă a hub-ului schimbă `go.mod`-ul fork-ului MediaMTX). Certificatul se reemite cu aceeași cheie când se schimbă adresele.
- **Task 10.** Pe Docker, biletul merge la stderr (logul containerului) între două linii de marcaj, prin `pairing.Deps.OnTicket`; nu există încă un `logging.OwnerNotice`. Testul de porturi rulează doar pe Linux (`/proc/net`); varianta Windows (`GetExtendedTcpTable`) rămâne pentru F1-07, odată cu instalarea serviciului.
- **Pion.** Versiunile Pion din hub sunt fixate la cele ale fork-ului MediaMTX (webrtc v4.2.20, ice v4.4.2, interceptor v0.1.48, rtcp v1.2.17): fork-ul cere modulul hub, iar un Pion mai nou îl muta pe `pion/transport/v5`, cu care nu compilează. În workspace, `go.work` alege tot v4.2.22 (cerut de spike-ul video), deci codul hub-ului compilează cu ambele.
- **mDNS pentru ICE.** Rezolvarea candidaților `.local` (`MDNS` în `session`) leagă portul 5353 per PeerConnection, fără reutilizarea adresei, deci nu coexistă cu răspunzătorul `lanapi`. Conexiunea merge oricum prin candidații peer-reflexivi; repararea (un `transport.Net` cu `SO_REUSEADDR`) cere aceeași versiune Pion în workspace și în modul, deci rămâne pentru când se aliniază versiunile.

- **După recenzia ramurii.**
  - Puntea verifică întâi `Authorize` (sesiunea și permisiunea), apoi dacă procedura există: înainte de `Hello`, un client nu află ce proceduri are hub-ul. Refuzurile trec printr-o coadă mărginită (`2×MaxCalls`); un client care o umple e deconectat. Cererile neterminate au un buget comun de 8 MiB (`MaxBuffered`) și respectă termenul apelului.
  - O sesiune are 15 s să se conecteze și să facă `Hello`; altfel e închisă. Canalele de date în afară de `rpc` sunt închise. Răspunsul SDP mai lung de 64 KiB e refuzat (limita transcriptului semnat).
  - Biletul de împerechere se reînnoiește singur (`Pairing.Keep`) când expiră sau după 5 dovezi greșite, cât timp hub-ul nu are proprietar.
  - `privateAddr` nu mai include CGNAT (100.64/10), cum cere planul. mDNS răspunde doar surselor private și intră în grup doar pe interfețele cu adresă IPv4 privată.
  - `lanapi.Serve` se oprește și întoarce eroarea dacă `Accept` cade definitiv (componenta `lanapi` devine DOWN).
  - Auditul (`camera.*`, `settings.update`) poartă dispozitivul sesiunii, nu `local`.
  - Pe Windows, `ticket.txt.tmp` se creează direct cu DACL-ul restrâns (`CreateFile` cu descriptor), fără fereastră cu ACL-ul moștenit.
  - Rămân pentru mai târziu: auditul unui `Hello` eșuat (F1-05, odată cu jurnalul de securitate); ACL-ul pentru SID-ul utilizatorului care instalează serviciul (F1-07); oprirea PTZ la o pierdere bruscă a clientului se face abia la timeout-ul ICE (~30 s). Testul de porturi verifică porturile deschise, nu și interfețele pe care ascultă.
