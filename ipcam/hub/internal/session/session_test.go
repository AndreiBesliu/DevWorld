package session

import (
	"crypto/ed25519"
	"errors"
	"slices"
	"testing"
	"time"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/health"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
)

func slotView(slot int, cam string, q hubv1.LiveQuality) *hubv1.SlotView {
	return &hubv1.SlotView{Slot: uint32(slot), CameraId: cam, Quality: q} //nolint:gosec // G115: a test's slot
}

const (
	sub  = hubv1.LiveQuality_LIVE_QUALITY_SUB
	mainQ = hubv1.LiveQuality_LIVE_QUALITY_MAIN
	off  = hubv1.LiveQuality_LIVE_QUALITY_OFF
)

// cameras makes n running H.264 Main cameras with a substream each, ids
// camID(1..n).
func cameras(t *testing.T, g *gateway, n, fps, gopLen int) []*camera {
	t.Helper()
	var out []*camera
	for i := 1; i <= n; i++ {
		c := newCamera(byte(i), "4d001f", fps, gopLen) //nolint:gosec // G115: a few cameras
		c.run(t)
		g.add(camID(i), live.ProfileSub, c.stream)
		g.add(camID(i), live.ProfileMain, c.stream)
		out = append(out, c)
	}
	return out
}

// TestSession_AnswerSigned: the answer's signature verifies with HIK over
// sha256(offer) ‖ answer ‖ session_id (§8.3 step 3).
func TestSession_AnswerSigned(t *testing.T) {
	id := identity(t)
	m, err := New(Options{Live: &gateway{}, Identity: id, Tier: health.TierH2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	c := newClient(t, 1, chromeLike)
	sid, answer, sig, err := m.Accept(t.Context(), c.offer)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(id.Public(), crypto.AnswerTranscript(c.offer, answer, sid), sig) {
		t.Fatal("the answer's signature does not verify")
	}
	if ed25519.Verify(id.Public(), crypto.AnswerTranscript(c.offer, answer, "other"), sig) {
		t.Fatal("the signature does not cover the session id")
	}
}

// TestSession_TierLimit: H1b serves one session; a second Accept is
// refused until the first closes (HUB-26).
func TestSession_TierLimit(t *testing.T) {
	m := newManager(t, &gateway{}, health.TierH1b)
	first := newClient(t, 1, chromeLike)
	sid, _, _, err := m.Accept(t.Context(), first.offer)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.Accept(t.Context(), newClient(t, 1, chromeLike).offer); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("a second session on H1b: %v; want ErrTooManySessions", err)
	}
	if err := m.Close(sid); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.Accept(t.Context(), newClient(t, 1, chromeLike).offer); err != nil {
		t.Fatalf("after the first closed: %v", err)
	}
}

// TestSession_BadOffer: an offer without a video slot, or not SDP, is
// refused and leaves no session.
func TestSession_BadOffer(t *testing.T) {
	m := newManager(t, &gateway{}, "")
	if _, _, _, err := m.Accept(t.Context(), "not sdp"); !errors.Is(err, ErrBadOffer) {
		t.Fatalf("garbage: %v", err)
	}
	if _, _, _, err := m.Accept(t.Context(), newClient(t, 0, chromeLike).offer); !errors.Is(err, ErrBadOffer) {
		t.Fatalf("no video slot: %v", err)
	}
	if n := m.Count(); n != 0 {
		t.Fatalf("%d sessions left", n)
	}
}

// TestSession_OnePeerConnection: four slots in one transport; a page
// switch rebinds them without renegotiating (FLW-11).
func TestSession_OnePeerConnection(t *testing.T) {
	g := &gateway{}
	cameras(t, g, 8, 25, 25)
	m := newManager(t, g, "")
	c := newClient(t, 4, chromeLike)
	s := connect(t, m, c)
	for page := range 2 {
		var views []*hubv1.SlotView
		for slot := range 4 {
			views = append(views, slotView(slot, camID(page*4+slot+1), sub))
		}
		epochs, _, err := s.SetView(t.Context(), views)
		if err != nil {
			t.Fatal(err)
		}
		for slot, e := range epochs {
			if int(e.GetSlot()) != slot || e.GetBindingEpoch() != uint64(page+1) { //nolint:gosec // G115: a test's page
				t.Fatalf("page %d: epoch %v", page, e)
			}
		}
		for slot := range 4 {
			if au := c.auOf(t, slot, page*4+slot+1); !au.key {
				t.Fatalf("page %d slot %d: the first frame %v is no key frame", page, slot, au)
			}
		}
	}
	if st := c.pc.SignalingState().String(); st != "stable" {
		t.Fatalf("signaling state %s", st)
	}
	if n := len(c.pc.GetTransceivers()); n != 4 {
		t.Fatalf("%d transceivers", n)
	}
	// The same view again keeps the bindings and their epochs.
	epochs, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(5), sub)})
	if err != nil || epochs[0].GetBindingEpoch() != 2 {
		t.Fatalf("an unchanged view: %v, %v", epochs, err)
	}
}

// slotEvent is a SlotBound the test saw.
type slotEvent struct {
	camera  string
	epoch   uint64
	firstTS uint32
}

// TestSession_SlotContract: over 50 switches of one slot between two
// cameras, no frame of the old camera arrives at or after the new
// binding's first_rtp_timestamp, timestamps only increase, and each
// switch shows its first frame within 1.5 s, p90 (FLW-30, HUB-06).
func TestSession_SlotContract(t *testing.T) {
	g := &gateway{}
	cams := cameras(t, g, 2, 25, 25)
	_ = cams
	m := newManager(t, g, "")
	c := newClient(t, 1, chromeLike)
	s := connect(t, m, c)
	events, cancel := s.Watch()
	defer cancel()
	var waits []time.Duration
	var bound []slotEvent
	var got []rxAU
	for i := range 50 {
		cam := 1 + i%2
		start := time.Now()
		epochs, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(cam), sub)})
		if err != nil {
			t.Fatal(err)
		}
		for {
			au := c.au(t, 0)
			got = append(got, au)
			if au.camera == cam {
				waits = append(waits, au.at.Sub(start))
				break
			}
		}
		for {
			select {
			case ev := <-events:
				if b := ev.GetSlotBound(); b != nil {
					bound = append(bound, slotEvent{b.GetCameraId(), b.GetEpoch(), b.GetFirstRtpTimestamp()})
				}
				continue
			case <-time.After(200 * time.Millisecond):
			}
			break
		}
		if n := len(bound); n == 0 || bound[n-1].epoch != epochs[0].GetBindingEpoch() {
			t.Fatalf("switch %d: no SlotBound for epoch %d (have %v)", i, epochs[0].GetBindingEpoch(), bound)
		}
	}
	// Drain what is still in flight.
	deadline := time.After(300 * time.Millisecond)
drain:
	for {
		select {
		case au := <-c.aus[0]:
			got = append(got, au)
		case <-deadline:
			break drain
		}
	}
	for i := 1; i < len(got); i++ {
		if d := got[i].ts - got[i-1].ts; d == 0 || d >= 1<<31 {
			t.Fatalf("timestamps do not increase: %v then %v", got[i-1], got[i])
		}
	}
	for _, au := range got {
		// The binding in force at au.ts is the last whose first timestamp
		// is not after it.
		var cur *slotEvent
		for j := range bound {
			if int32(au.ts-bound[j].firstTS) >= 0 { //nolint:gosec // G115: RTP serial arithmetic
				cur = &bound[j]
			}
		}
		if cur != nil && cur.camera != camID(au.camera) {
			t.Fatalf("%v arrived inside epoch %d of %s", au, cur.epoch, cur.camera)
		}
	}
	slices.Sort(waits)
	if p90 := waits[len(waits)*9/10]; p90 > 1500*time.Millisecond {
		t.Fatalf("first frame p90 %v; want ≤ 1.5 s", p90)
	}
}

// TestSession_FirstFrameMain: a main stream with a 2 s or 4 s GOP shows
// its first frame within 1.5 s, p90, from the cached GOP (HUB-27).
func TestSession_FirstFrameMain(t *testing.T) {
	for _, gopSeconds := range []int{2, 4} {
		g := &gateway{}
		a, b := newCamera(1, "4d001f", 25, 25*gopSeconds), newCamera(2, "4d001f", 25, 25*gopSeconds)
		a.run(t)
		b.run(t)
		g.add(camID(1), live.ProfileMain, a.stream)
		g.add(camID(2), live.ProfileMain, b.stream)
		m := newManager(t, g, "")
		c := newClient(t, 1, chromeLike)
		s := connect(t, m, c)
		time.Sleep(time.Second) // the GOPs fill
		var waits []time.Duration
		for i := range 20 {
			cam := 1 + i%2
			start := time.Now()
			if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(cam), mainQ)}); err != nil {
				t.Fatal(err)
			}
			waits = append(waits, c.auOf(t, 0, cam).at.Sub(start))
		}
		slices.Sort(waits)
		if p90 := waits[len(waits)*9/10]; p90 > 1500*time.Millisecond {
			t.Fatalf("GOP %d s: first frame p90 %v", gopSeconds, p90)
		}
	}
}

// TestSession_AddedLatency: from a camera's access unit to the client's
// receipt, p95 ≤ 150 ms on loopback (HUB-05).
func TestSession_AddedLatency(t *testing.T) {
	g := &gateway{}
	cams := cameras(t, g, 1, 25, 25)
	m := newManager(t, g, "")
	c := newClient(t, 1, chromeLike)
	s := connect(t, m, c)
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(1), sub)}); err != nil {
		t.Fatal(err)
	}
	c.auOf(t, 0, 1)
	var lat []time.Duration
	for len(lat) < 100 {
		au := c.au(t, 0)
		if sent := cams[0].sent(au.frame); !sent.IsZero() && au.at.Sub(sent) < time.Second {
			lat = append(lat, au.at.Sub(sent))
		}
	}
	slices.Sort(lat)
	if p95 := lat[len(lat)*95/100]; p95 > 150*time.Millisecond {
		t.Fatalf("added latency p95 %v", p95)
	}
}

// TestSession_UnknownCamera: a view of a camera without a stream refuses
// the whole request and changes no slot.
func TestSession_UnknownCamera(t *testing.T) {
	g := &gateway{}
	cameras(t, g, 1, 25, 25)
	m := newManager(t, g, "")
	c := newClient(t, 2, chromeLike)
	s := connect(t, m, c)
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(1), sub), slotView(1, camID(9), sub)}); !errors.Is(err, ErrUnknownCamera) {
		t.Fatalf("SetView: %v; want ErrUnknownCamera", err)
	}
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(2, camID(1), sub)}); !errors.Is(err, ErrBadSlot) {
		t.Fatalf("slot 2 of 2: %v; want ErrBadSlot", err)
	}
	select {
	case au := <-c.aus[0]:
		t.Fatalf("slot 0 received %v after a refused view", au)
	case <-time.After(300 * time.Millisecond):
	}
	epochs, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(1), sub)})
	if err != nil || epochs[0].GetBindingEpoch() != 1 {
		t.Fatalf("the refused view raised the epoch: %v, %v", epochs, err)
	}
}

// TestSession_OffStopsSlot: OFF sends nothing more on the slot.
func TestSession_OffStopsSlot(t *testing.T) {
	g := &gateway{}
	cameras(t, g, 1, 25, 25)
	m := newManager(t, g, "")
	c := newClient(t, 1, chromeLike)
	s := connect(t, m, c)
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(1), sub)}); err != nil {
		t.Fatal(err)
	}
	c.auOf(t, 0, 1)
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, "", off)}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	for len(c.aus[0]) > 0 {
		<-c.aus[0]
	}
	select {
	case au := <-c.aus[0]:
		t.Fatalf("an OFF slot received %v", au)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestSession_H264ProfileMatch: H.264 goes out in the offered entry of the
// stream's profile; a main stream whose profile is not offered falls back
// to the substream, with QualityChanged.
func TestSession_H264ProfileMatch(t *testing.T) {
	g := &gateway{}
	mainCam := newCamera(1, "640028", 25, 25) // High
	subCam := newCamera(2, "4d001f", 25, 25)
	mainCam.run(t)
	subCam.run(t)
	g.add(camID(1), live.ProfileMain, mainCam.stream)
	g.add(camID(1), live.ProfileSub, subCam.stream)
	m := newManager(t, g, "")
	c := newClient(t, 1, codecOffer{h264: []string{"42e01f", "4d001f"}})
	s := connect(t, m, c)
	events, cancel := s.Watch()
	defer cancel()
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(1), mainQ)}); err != nil {
		t.Fatal(err)
	}
	au := c.auOf(t, 0, 2)
	if p := c.wireProfile(0, au); p != "4d001f" {
		t.Fatalf("went out as %q; want the offered Main entry", p)
	}
	for {
		select {
		case ev := <-events:
			if q := ev.GetQualityChanged(); q != nil {
				if q.GetQuality() != sub || q.GetReason() != reasonProfile {
					t.Fatalf("QualityChanged %v", q)
				}
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no QualityChanged")
		}
	}
}

// TestSession_H265OnlyWhenOffered: an H.265 main stream goes out as H.265
// to a client that offers it, and falls back to the H.264 substream for
// one that does not (A6).
func TestSession_H265OnlyWhenOffered(t *testing.T) {
	g := &gateway{}
	h265 := newCamera(1, "", 25, 25)
	h264 := newCamera(2, "4d001f", 25, 25)
	h265.run(t)
	h264.run(t)
	g.add(camID(1), live.ProfileMain, h265.stream)
	g.add(camID(1), live.ProfileSub, h264.stream)
	m := newManager(t, g, "")

	with := newClient(t, 1, chromeLike)
	s := connect(t, m, with)
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(1), mainQ)}); err != nil {
		t.Fatal(err)
	}
	if au := with.auOf(t, 0, 1); au.mime != "video/H265" || !au.key {
		t.Fatalf("H.265 client got %v (%s)", au, au.mime)
	}
	s.Close()

	without := newClient(t, 1, codecOffer{h264: []string{"42e01f", "4d001f"}})
	s = connect(t, m, without)
	events, cancel := s.Watch()
	defer cancel()
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(1), mainQ)}); err != nil {
		t.Fatal(err)
	}
	if au := without.auOf(t, 0, 2); au.mime != "video/H264" {
		t.Fatalf("H.264 client got %v (%s)", au, au.mime)
	}
	for {
		select {
		case ev := <-events:
			if q := ev.GetQualityChanged(); q != nil {
				if q.GetReason() != reasonH265 {
					t.Fatalf("QualityChanged %v", q)
				}
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no QualityChanged")
		}
	}
}

// TestSession_PLIResendsGOP: a PLI gets the cached GOP again, from its key
// frame.
func TestSession_PLIResendsGOP(t *testing.T) {
	g := &gateway{}
	cameras(t, g, 1, 25, 250) // a key frame every 10 s
	m := newManager(t, g, "")
	c := newClient(t, 1, chromeLike)
	s := connect(t, m, c)
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(0, camID(1), sub)}); err != nil {
		t.Fatal(err)
	}
	first := c.auOf(t, 0, 1)
	time.Sleep(600 * time.Millisecond)
	c.pli(t, 0)
	deadline := time.After(3 * time.Second)
	for {
		select {
		case au := <-c.aus[0]:
			if au.key && au.frame == first.frame {
				return
			}
		case <-deadline:
			t.Fatal("no key frame within 3 s of the PLI")
		}
	}
}

// TestSession_ClosesWithRPCChannel: a client that closes its rpc channel
// ends the session (A7, X4), and OnClose is told.
func TestSession_ClosesWithRPCChannel(t *testing.T) {
	closed := make(chan string, 1)
	m, err := New(Options{Live: &gateway{}, Identity: identity(t), Tier: health.TierH2, OnClose: func(id string) { closed <- id }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	c := newClient(t, 1, chromeLike)
	s := connect(t, m, c)
	if err := c.dc.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-closed:
		if id != s.ID() {
			t.Fatalf("OnClose(%s)", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not close with its rpc channel")
	}
	if _, err := m.Session(s.ID()); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("the closed session is still open: %v", err)
	}
}

// TestSession_Renegotiate: Negotiate adds slots in the same
// PeerConnection, with a signed answer.
func TestSession_Renegotiate(t *testing.T) {
	g := &gateway{}
	cameras(t, g, 2, 25, 25)
	m := newManager(t, g, "")
	c := newClient(t, 1, chromeLike)
	s := connect(t, m, c)
	if _, err := c.pc.AddTransceiverFromKind(webrtcVideo, recvonly); err != nil {
		t.Fatal(err)
	}
	c.aus = append(c.aus, make(chan rxAU, 4096))
	offer, err := c.pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	answer, sig, err := s.Negotiate(t.Context(), c.pc.LocalDescription().SDP)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(m.o.Identity.Public(), crypto.AnswerTranscript(c.pc.LocalDescription().SDP, answer, s.ID()), sig) {
		t.Fatal("the renegotiated answer's signature does not verify")
	}
	if err := c.pc.SetRemoteDescription(answerDesc(answer)); err != nil {
		t.Fatal(err)
	}
	if n := s.Slots(); n != 2 {
		t.Fatalf("%d slots after renegotiation", n)
	}
	if _, _, err := s.SetView(t.Context(), []*hubv1.SlotView{slotView(1, camID(2), sub)}); err != nil {
		t.Fatal(err)
	}
	c.auOf(t, 1, 2)
}
