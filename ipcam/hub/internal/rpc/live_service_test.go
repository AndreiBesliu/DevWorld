package rpc

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/audit"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/live"
)

const (
	camA = "0190f5a4-7b2c-7def-8abc-00000000000a"
	camB = "0190f5a4-7b2c-7def-8abc-00000000000b"
	camX = "0190f5a4-7b2c-7def-8abc-0000000000ff" // has no stream
)

// tickStream is a live.Stream of synthetic H.264 key frames, one every
// 40 ms while it has subscribers.
type tickStream struct {
	mu   sync.Mutex
	subs map[chan live.AccessUnit]struct{}
	seq  uint64
	gop  []live.AccessUnit
}

func (*tickStream) Codec() live.Codec { return live.Codec{Name: live.CodecH264, Profile: "4d001f"} }
func (*tickStream) FPS() int          { return 25 }

func (s *tickStream) Subscribe() ([]live.AccessUnit, <-chan live.AccessUnit, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan live.AccessUnit, 64)
	s.subs[ch] = struct{}{}
	return slices.Clone(s.gop), ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.subs[ch]; ok {
			delete(s.subs, ch)
			close(ch)
		}
	}
}

func (s *tickStream) tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	au := live.AccessUnit{Key: true, Seq: s.seq, NALUs: [][]byte{
		{0x67, 0x4d, 0x00, 0x1f, 0xac, 0xd9}, {0x68, 0xee, 0x3c, 0x80}, {0x65, 0x88, 0x84, 0x00}}}
	s.gop = []live.AccessUnit{au}
	for ch := range s.subs {
		select {
		case ch <- au:
		default:
		}
	}
}

// tickLive is a live gateway whose cameras camA and camB tick.
type tickLive struct{ streams map[string]*tickStream }

func newTickLive(t *testing.T) *tickLive {
	t.Helper()
	g := &tickLive{streams: map[string]*tickStream{}}
	for _, id := range []string{camA, camB} {
		g.streams[id] = &tickStream{subs: map[chan live.AccessUnit]struct{}{}}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(40 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				for _, s := range g.streams {
					s.tick()
				}
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return g
}

func (*tickLive) Apply(context.Context, []live.StreamSpec) error { return nil }
func (g *tickLive) Stream(cam string, _ live.Profile) (live.Stream, error) {
	if s, ok := g.streams[cam]; ok {
		return s, nil
	}
	return nil, live.ErrUnknownStream
}
func (*tickLive) Status(string, live.Profile) live.StreamStatus { return live.StreamStatus{} }
func (*tickLive) Close()                                        {}

const setViewProcedure = "/ipcam.hub.v1.LiveService/SetView"

func subView(slot uint32, cam string) *hubv1.SlotView {
	return &hubv1.SlotView{Slot: slot, CameraId: cam, Quality: hubv1.LiveQuality_LIVE_QUALITY_SUB}
}

func setView(t *testing.T, c *rtcClient, views ...*hubv1.SlotView) []uint64 {
	t.Helper()
	res := &hubv1.SetViewResponse{}
	if st := c.call(t, setViewProcedure, &hubv1.SetViewRequest{Slots: views}, res); st.GetCode() != 0 {
		t.Fatalf("SetView: %v", st)
	}
	var out []uint64
	for _, e := range res.GetSlots() {
		out = append(out, e.GetBindingEpoch())
	}
	return out
}

// TestLive_SetViewReturnsEpochs: each changed slot gets the next epoch, an
// unchanged one keeps its own, and live.view is audited once per camera
// that a slot starts showing, with the owner's device id.
func TestLive_SetViewReturnsEpochs(t *testing.T) {
	h := newRTCHub(t, rtcOptions{live: newTickLive(t)})
	c := dialHub(t, h, 2)
	c.hello(t, h)
	if got := setView(t, c, subView(0, camA), subView(1, camB)); !slices.Equal(got, []uint64{1, 1}) {
		t.Fatalf("epochs %v; want [1 1]", got)
	}
	if got := setView(t, c, subView(0, camA), subView(1, camB)); !slices.Equal(got, []uint64{1, 1}) {
		t.Fatalf("unchanged epochs %v; want [1 1]", got)
	}
	if got := setView(t, c, subView(0, camB)); !slices.Equal(got, []uint64{2}) {
		t.Fatalf("epochs %v; want [2]", got)
	}
	select {
	case <-c.aus:
	case <-time.After(10 * time.Second):
		t.Fatal("no video arrived")
	}
	rows, err := audit.List(t.Context(), h.db, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var views []string
	owner := ""
	for _, r := range rows {
		switch r.Action {
		case "pairing.claimed":
			owner = r.DeviceID
		case "live.view":
			if r.DeviceID != owner || owner == "" {
				t.Fatalf("live.view by %q; want the owner %q", r.DeviceID, owner)
			}
			views = append(views, r.Target)
		}
	}
	if !slices.Equal(views, []string{camA, camB}) {
		t.Fatalf("live.view targets %v; want [camA camB]", views)
	}
}

// TestLive_WatchEventsSlotBound: a watcher gets SlotBound with the epoch
// SetView returned, once the slot's first frame went out.
func TestLive_WatchEventsSlotBound(t *testing.T) {
	h := newRTCHub(t, rtcOptions{live: newTickLive(t)})
	c := dialHub(t, h, 1)
	c.hello(t, h)
	watch := c.start(t, "/ipcam.hub.v1.LiveService/WatchLiveEvents", &hubv1.WatchLiveEventsRequest{})
	time.Sleep(100 * time.Millisecond) // the watcher subscribes before SetView
	epochs := setView(t, c, subView(0, camA))
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, m := range c.messages(watch) {
			ev := &hubv1.WatchLiveEventsResponse{}
			if err := proto.Unmarshal(m, ev); err != nil {
				t.Fatal(err)
			}
			if b := ev.GetSlotBound(); b != nil {
				if b.GetSlot() != 0 || b.GetCameraId() != camA || b.GetEpoch() != epochs[0] {
					t.Fatalf("SlotBound %v; want slot 0, camA, epoch %d", b, epochs[0])
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no SlotBound in 10 s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestLive_UnknownCamera: a request naming a camera without a stream is
// not_found and changes no slot.
func TestLive_UnknownCamera(t *testing.T) {
	h := newRTCHub(t, rtcOptions{live: newTickLive(t)})
	c := dialHub(t, h, 2)
	c.hello(t, h)
	st := c.call(t, setViewProcedure, &hubv1.SetViewRequest{Slots: []*hubv1.SlotView{subView(0, camA), subView(1, camX)}}, nil)
	if st.GetCode() != uint32(connect.CodeNotFound) || st.GetErrorInfo().GetCorrelationId() == "" {
		t.Fatalf("status %v; want not_found with an ErrorInfo", st)
	}
	if got := setView(t, c, subView(0, camA)); !slices.Equal(got, []uint64{1}) {
		t.Fatalf("epochs %v; want [1]: the refused request changed slot 0", got)
	}
	rows, err := audit.List(t.Context(), h.db, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if r.Action == "live.view" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d live.view events; want 1", n)
	}
}

// TestPTZ_SessionDropStops: a session that closes mid-move stops the head
// at once, long before the move's own timeout (X4, FLW-13).
func TestPTZ_SessionDropStops(t *testing.T) {
	sim, target := startCamera(t, onviftest.Config{PTZ: &onviftest.PTZ{Pan: true, Tilt: true}})
	var svc *cameras.Service
	h := newRTCHub(t, rtcOptions{
		deps: func(d *Deps) {
			sealer, err := crypto.NewSealer(filepath.Join(t.TempDir(), "cams"))
			if err != nil {
				t.Fatal(err)
			}
			svc = cameras.New(cameras.Deps{Catalog: d.Catalog, Config: d.Config, Sealer: sealer, AnalyzeFor: 1500 * time.Millisecond})
			d.Cameras = svc
			rev, err := d.Config.Revision(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			cam, _, err := svc.Add(t.Context(), audit.LocalDevice, &hubv1.AddCameraRequest{
				Target: &hubv1.AddCameraRequest_Onvif{Onvif: target}, Username: camUser, Password: camPass, Name: "Poarta",
				ExpectedConfigRevision: rev})
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.Probe(t.Context(), cam.GetId(), true, func(*hubv1.ProbeCameraResponse) error { return nil }); err != nil {
				t.Fatal(err)
			}
		},
		onClose: func(id string) { svc.StopAll(id) },
	})
	cams, err := svc.List(t.Context())
	if err != nil || len(cams) != 1 {
		t.Fatalf("cameras %v, %v", cams, err)
	}
	c := dialHub(t, h, 1)
	c.hello(t, h)
	if st := c.call(t, "/ipcam.hub.v1.PtzService/ContinuousMove", &hubv1.ContinuousMoveRequest{CameraId: cams[0].GetId(),
		Velocity: &hubv1.Velocity{Pan: 0.5}, Timeout: durationpb.New(10 * time.Second)}, nil); st.GetCode() != 0 {
		t.Fatalf("ContinuousMove: %v", st)
	}
	before := len(sim.PTZCalls())
	dropped := time.Now()
	_ = c.pc.Close()
	deadline := dropped.Add(3 * time.Second)
	for {
		for _, call := range sim.PTZCalls()[before:] {
			if call.Op == "Stop" {
				if d := call.At.Sub(dropped); d > 1200*time.Millisecond {
					t.Fatalf("the head stopped %v after the drop; want at most 1.2 s", d)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no Stop after the session dropped; calls %v", sim.PTZCalls()[before:])
		}
		time.Sleep(20 * time.Millisecond)
	}
}


// TestAudit_SessionActor: a config change over a session is audited with
// the session's device, not the hub's own id (review finding 9).
func TestAudit_SessionActor(t *testing.T) {
	h := newRTCHub(t, rtcOptions{live: newTickLive(t)})
	c := dialHub(t, h, 1)
	c.hello(t, h)
	req := update("Hol", 0, "k1").Msg
	if st := c.call(t, "/ipcam.hub.v1.HubService/UpdateSettings", req, &hubv1.UpdateSettingsResponse{}); st.GetCode() != 0 {
		t.Fatalf("UpdateSettings: %v", st)
	}
	rows, err := audit.List(t.Context(), h.db, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	owner, actor := "", ""
	for _, r := range rows {
		switch r.Action {
		case "pairing.claimed":
			owner = r.DeviceID
		case "settings.update":
			actor = r.DeviceID
		}
	}
	if owner == "" || actor != owner {
		t.Fatalf("settings.update by %q; want the owner %q", actor, owner)
	}
}
