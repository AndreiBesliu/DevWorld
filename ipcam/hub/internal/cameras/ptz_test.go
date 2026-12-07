package cameras

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onvif"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// ptzCamera starts a simulated camera with head, and a client of it.
func ptzCamera(t *testing.T, head *onviftest.PTZ) (*onviftest.Sim, *onvif.Client) {
	t.Helper()
	s := onviftest.New(onviftest.Config{User: "admin", Pass: "SENT" + "INEL-pass", PTZ: head})
	t.Cleanup(s.Close)
	return s, onvif.NewClient(onvif.CameraRef{ID: "cam-1", XAddr: s.XAddr(), User: "admin", Pass: "SENT" + "INEL-pass"}, onvif.Options{})
}

// TestProbePTZ_FakeZoomNotConfirmed (Review Focus 2, FLW-09): a head that
// announces a zoom that never moves gets pan and tilt confirmed, not zoom,
// and is moved back where it was.
func TestProbePTZ_FakeZoomNotConfirmed(t *testing.T) {
	s, c := ptzCamera(t, &onviftest.PTZ{Pan: true, Tilt: true, FakeZoom: true})
	caps, err := ProbePTZ(t.Context(), c, onviftest.MainProfile, true)
	if err != nil {
		t.Fatal(err)
	}
	if caps.Announced != (Axes{Pan: true, Tilt: true, Zoom: true}) || caps.Confirmed != (Axes{Pan: true, Tilt: true}) ||
		caps.NeedsPermission || caps.MaxPresets != onviftest.MaxPresets {
		t.Errorf("caps = %+v", caps)
	}
	if pan, tilt, _ := s.PTZPosition(); pan > 0.05 || pan < -0.05 || tilt > 0.05 || tilt < -0.05 {
		t.Errorf("the head ends at pan %v, tilt %v; want back near 0", pan, tilt)
	}
	triedZoom := false
	for _, call := range s.PTZCalls() {
		triedZoom = triedZoom || (call.Op == "ContinuousMove" && call.Zoom != 0)
	}
	if !triedZoom {
		t.Error("the probe never tried the announced zoom")
	}
}

// TestProbePTZ_NoMotionWithoutPermission: without allowMotion the probe
// reads the node and sends no move; a fixed camera gives empty caps.
func TestProbePTZ_NoMotionWithoutPermission(t *testing.T) {
	s, c := ptzCamera(t, &onviftest.PTZ{Pan: true, Tilt: true, Zoom: true})
	caps, err := ProbePTZ(t.Context(), c, onviftest.MainProfile, false)
	if err != nil {
		t.Fatal(err)
	}
	if !caps.NeedsPermission || caps.Confirmed.any() || !caps.Announced.Zoom {
		t.Errorf("caps = %+v", caps)
	}
	if calls := s.PTZCalls(); len(calls) != 0 {
		t.Errorf("the camera moved: %+v", calls)
	}
	_, fixed := ptzCamera(t, nil)
	if caps, err := ProbePTZ(t.Context(), fixed, onviftest.MainProfile, true); err != nil || caps.Announced.any() {
		t.Errorf("a fixed camera: %+v, %v", caps, err)
	}
}

// TestMover_AutoStopWithinTimeoutPlus200ms (HUB-10, Review Focus 2): with
// no Stop from the client, the camera gets Stop within the move's timeout
// plus 200 ms, over 20 runs.
func TestMover_AutoStopWithinTimeoutPlus200ms(t *testing.T) {
	const timeout = time.Second
	for i := range 20 {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			s, c := ptzCamera(t, &onviftest.PTZ{Pan: true, Tilt: true})
			m := NewMover(c, onviftest.MainProfile, Axes{Pan: true, Tilt: true}, nil)
			if err := m.Move(t.Context(), onvif.Velocity{Pan: 0.5}, timeout); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(timeout + time.Second)
			for time.Now().Before(deadline) {
				if calls := s.PTZCalls(); len(calls) == 2 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			calls := s.PTZCalls()
			if len(calls) != 2 || calls[0].Op != "ContinuousMove" || calls[1].Op != "Stop" {
				t.Fatalf("run %d: calls %+v", i, calls)
			}
			if d := calls[1].At.Sub(calls[0].At); d < timeout || d > timeout+200*time.Millisecond {
				t.Errorf("run %d: Stop came %v after the move; want within [1 s, 1.2 s]", i, d)
			}
		})
	}
}

// TestMover_RepeatedMoveExtends: a second Move before the timeout re-arms
// the Stop from its own time, and an explicit Stop disarms it.
func TestMover_RepeatedMoveExtends(t *testing.T) {
	s, c := ptzCamera(t, &onviftest.PTZ{Pan: true, Tilt: true})
	m := NewMover(c, onviftest.MainProfile, Axes{Pan: true}, nil)
	const timeout = 400 * time.Millisecond
	if err := m.Move(t.Context(), onvif.Velocity{Pan: 0.5}, timeout); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if err := m.Move(t.Context(), onvif.Velocity{Pan: -0.5}, timeout); err != nil {
		t.Fatal(err)
	}
	time.Sleep(timeout + 300*time.Millisecond)
	calls := s.PTZCalls()
	if len(calls) != 3 || calls[2].Op != "Stop" {
		t.Fatalf("calls %+v; want two moves then one Stop", calls)
	}
	if d := calls[2].At.Sub(calls[1].At); d < timeout || d > timeout+200*time.Millisecond {
		t.Errorf("Stop came %v after the second move", d)
	}
	if err := m.Move(t.Context(), onvif.Velocity{Pan: 0.5}, timeout); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(timeout + 200*time.Millisecond)
	if calls := s.PTZCalls(); len(calls) != 5 {
		t.Errorf("calls %+v; want the explicit Stop only", calls[3:])
	}
}

// TestMover_StopOwned (X4): StopOwned stops only the armed move of its
// owner; another session's move, or a move another session took over,
// keeps going.
func TestMover_StopOwned(t *testing.T) {
	s, c := ptzCamera(t, &onviftest.PTZ{Pan: true, Tilt: true})
	m := NewMover(c, onviftest.MainProfile, Axes{Pan: true}, nil)
	if err := m.MoveOwned(t.Context(), "a", onvif.Velocity{Pan: 0.5}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.StopOwned(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	if err := m.MoveOwned(t.Context(), "b", onvif.Velocity{Pan: -0.5}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.StopOwned(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if calls := s.PTZCalls(); len(calls) != 2 {
		t.Fatalf("calls %+v; want the two moves only", calls)
	}
	if err := m.StopOwned(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	if err := m.StopOwned(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	if calls := s.PTZCalls(); len(calls) != 3 || calls[2].Op != "Stop" {
		t.Fatalf("calls %+v; want one Stop for b", calls)
	}
}

// TestMover_UnconfirmedAxisRefused (FLW-09): a move on an axis the probe
// did not confirm is refused, and nothing reaches the camera.
func TestMover_UnconfirmedAxisRefused(t *testing.T) {
	s, c := ptzCamera(t, &onviftest.PTZ{Pan: true, Tilt: true, FakeZoom: true})
	m := NewMover(c, onviftest.MainProfile, Axes{Pan: true, Tilt: true}, nil)
	if err := m.Move(t.Context(), onvif.Velocity{Pan: 0.2, Zoom: 0.5}, time.Second); !errors.Is(err, ErrPTZNotSupported) {
		t.Errorf("zoom: %v; want ErrPTZNotSupported", err)
	}
	if calls := s.PTZCalls(); len(calls) != 0 {
		t.Errorf("the camera saw %+v", calls)
	}
}

// lostReply forwards each request, but loses the reply of the second
// ContinuousMove: the camera moves, the hub hears an error.
type lostReply struct {
	mu    sync.Mutex
	moves int
}

func (l *lostReply) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || !bytes.Contains(body, []byte("ContinuousMove")) {
		return resp, err
	}
	l.mu.Lock()
	l.moves++
	lose := l.moves == 2
	l.mu.Unlock()
	if lose {
		_ = resp.Body.Close()
		return nil, errors.New("connection reset")
	}
	return resp, nil
}

// TestMover_FailedMoveStillStops (HUB-10): a Move whose reply is lost
// disarmed the previous Stop; the hub stops the head at once instead.
func TestMover_FailedMoveStillStops(t *testing.T) {
	s := onviftest.New(onviftest.Config{User: "admin", Pass: "SENT" + "INEL-pass", PTZ: &onviftest.PTZ{Pan: true}})
	t.Cleanup(s.Close)
	c := onvif.NewClient(onvif.CameraRef{ID: "cam-1", XAddr: s.XAddr(), User: "admin", Pass: "SENT" + "INEL-pass"},
		onvif.Options{HTTP: &http.Client{Transport: &lostReply{}}})
	m := NewMover(c, onviftest.MainProfile, Axes{Pan: true}, nil)
	if err := m.Move(t.Context(), onvif.Velocity{Pan: 0.5}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.Move(t.Context(), onvif.Velocity{Pan: 0.6}, 10*time.Second); err == nil {
		t.Fatal("the second Move's lost reply gave no error")
	}
	calls := s.PTZCalls()
	if len(calls) != 3 || calls[2].Op != "Stop" {
		t.Fatalf("calls %+v; want the two moves, then Stop", calls)
	}
}
