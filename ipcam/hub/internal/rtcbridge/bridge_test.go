package rtcbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	rtcv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/rtc/v1"
)

// raw is a message as bytes; rawCodec lets the test handlers serve any
// procedure without generated types.
type raw struct{ b []byte }

type rawCodec struct{}

func (rawCodec) Name() string { return "proto" }

func (rawCodec) Marshal(v any) ([]byte, error) {
	r, ok := v.(*raw)
	if !ok {
		return nil, fmt.Errorf("not raw: %T", v)
	}
	return r.b, nil
}

func (rawCodec) Unmarshal(b []byte, v any) error {
	r, ok := v.(*raw)
	if !ok {
		return fmt.Errorf("not raw: %T", v)
	}
	r.b = bytes.Clone(b)
	return nil
}

func mustMarshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// handlers serve the procedures of the golden vectors, and a few the
// other tests use.
type handlers struct {
	big       []byte
	canceled  chan struct{}
	streaming chan struct{}
}

func (h *handlers) mux(t *testing.T) http.Handler {
	t.Helper()
	opt := connect.WithCodec(rawCodec{})
	mux := http.NewServeMux()
	mux.Handle("/ipcam.hub.v1.HubService/GetSettings", connect.NewUnaryHandlerSimple("/ipcam.hub.v1.HubService/GetSettings",
		func(context.Context, *raw) (*raw, error) {
			return &raw{mustMarshal(t, &hubv1.GetSettingsResponse{ConfigRevision: 3})}, nil
		}, opt))
	mux.Handle("/ipcam.hub.v1.LiveService/WatchLiveEvents", connect.NewServerStreamHandlerSimple("/ipcam.hub.v1.LiveService/WatchLiveEvents",
		func(ctx context.Context, _ *raw, s *connect.ServerStream[raw]) error {
			for _, ev := range []*hubv1.WatchLiveEventsResponse{
				{Event: &hubv1.WatchLiveEventsResponse_SlotBound{SlotBound: &hubv1.SlotBound{
					Slot: 1, CameraId: "0193a4b2-7c11-7d2e-9f00-000000000001", Epoch: 1, FirstRtpTimestamp: 90000, Quality: hubv1.LiveQuality_LIVE_QUALITY_SUB}}},
				{Event: &hubv1.WatchLiveEventsResponse_QualityChanged{QualityChanged: &hubv1.QualityChanged{
					Slot: 0, Quality: hubv1.LiveQuality_LIVE_QUALITY_SUB, Reason: "h265_unsupported"}}},
			} {
				if err := s.Send(&raw{mustMarshal(t, ev)}); err != nil {
					return err
				}
			}
			if h.streaming != nil {
				h.streaming <- struct{}{}
			}
			<-ctx.Done()
			if h.canceled != nil {
				close(h.canceled)
			}
			return ctx.Err()
		}, opt))
	mux.Handle("/ipcam.test.v1.TestService/Collect", connect.NewClientStreamHandlerSimple("/ipcam.test.v1.TestService/Collect",
		func(_ context.Context, s *connect.ClientStream[raw]) (*raw, error) {
			var all []byte
			for s.Receive() {
				all = append(all, s.Msg().b[2:]...) // field 1, a one-byte string
			}
			return &raw{append([]byte{0x0a, byte(len(all))}, all...)}, s.Err() //nolint:gosec // G115: a few bytes
		}, opt))
	mux.Handle("/ipcam.test.v1.TestService/Echo", connect.NewBidiStreamHandler("/ipcam.test.v1.TestService/Echo",
		func(_ context.Context, s *connect.BidiStream[raw, raw]) error {
			for {
				m, err := s.Receive()
				if err != nil {
					if errors.Is(err, io.EOF) {
						return nil
					}
					return err
				}
				if err := s.Send(m); err != nil {
					return err
				}
			}
		}, opt))
	mux.Handle("/ipcam.test.v1.TestService/Big", connect.NewUnaryHandlerSimple("/ipcam.test.v1.TestService/Big",
		func(context.Context, *raw) (*raw, error) { return &raw{h.big}, nil }, opt))
	mux.Handle("/ipcam.hub.v1.CameraService/GetCamera", connect.NewUnaryHandlerSimple("/ipcam.hub.v1.CameraService/GetCamera",
		func(context.Context, *raw) (*raw, error) {
			cerr := connect.NewError(connect.CodeNotFound, errors.New("no such camera"))
			d, err := connect.NewErrorDetail(&commonv1.ErrorInfo{CorrelationId: "0193a4b2-7c11-7d2e-9f00-1a2b3c4d5e6f",
				Params: map[string]string{"camera_id": "0193a4b2-7c11-7d2e-9f00-000000000009"}})
			if err != nil {
				return nil, err
			}
			cerr.AddDetail(d)
			return nil, cerr
		}, opt))
	return mux
}

// testKind adds the test service's procedures to the generated ones.
func testKind(proc string) (Kind, bool) {
	switch proc {
	case "/ipcam.test.v1.TestService/Collect":
		return Kind{ClientStream: true}, true
	case "/ipcam.test.v1.TestService/Echo":
		return Kind{ClientStream: true, ServerStream: true}, true
	case "/ipcam.test.v1.TestService/Big":
		return Kind{}, true
	}
	return ProcedureKind(proc)
}

// channel is a fake data channel that records the hub's frames.
type channel struct {
	mu       sync.Mutex
	frames   []*rtcv1.Frame
	sizes    []int
	buffered atomic.Uint64
	maxMsg   int
	low      func()
	notify   chan struct{}
}

func newChannel() *channel { return &channel{notify: make(chan struct{}, 1)} }

func (c *channel) Send(msg []byte) error {
	f := &rtcv1.Frame{}
	if err := proto.Unmarshal(msg, f); err != nil {
		return err
	}
	c.mu.Lock()
	c.frames = append(c.frames, f)
	c.sizes = append(c.sizes, len(msg))
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
	return nil
}

func (c *channel) BufferedAmount() uint64 { return c.buffered.Load() }

func (c *channel) OnBufferedAmountLow(f func()) {
	c.mu.Lock()
	c.low = f
	c.mu.Unlock()
}

func (c *channel) MaxMessageSize() int { return c.maxMsg }

// sent is a copy of the frames so far.
func (c *channel) sent() []*rtcv1.Frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*rtcv1.Frame(nil), c.frames...)
}

// waitFor waits until cond holds for the frames sent.
func (c *channel) waitFor(t *testing.T, what string, cond func([]*rtcv1.Frame) bool) []*rtcv1.Frame {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		if fs := c.sent(); cond(fs) {
			return fs
		}
		select {
		case <-c.notify:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("%s: not within 10 s; frames %v", what, c.sent())
		}
	}
}

// closed is the close frame of call id among fs, or nil.
func closed(fs []*rtcv1.Frame, id uint64) *rtcv1.CallClose {
	for _, f := range fs {
		if f.GetCallId() == id && f.GetClose() != nil {
			return f.GetClose()
		}
	}
	return nil
}

func newBridge(t *testing.T, h http.Handler, ch *channel, mod func(*Options)) *Bridge {
	t.Helper()
	o := Options{Handler: h, Channel: ch, Kind: testKind}
	if mod != nil {
		mod(&o)
	}
	b := New(o)
	t.Cleanup(func() {
		b.Close()
		b.Wait()
	})
	return b
}

func encode(t *testing.T, f *rtcv1.Frame) []byte {
	t.Helper()
	return mustMarshal(t, f)
}

func open(id uint64, proc string) *rtcv1.Frame {
	return &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Open{Open: &rtcv1.CallOpen{Procedure: proc}}}
}

func half(id uint64) *rtcv1.Frame {
	return &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_HalfClose{HalfClose: &rtcv1.HalfClose{}}}
}

// golden reads a vector of contract/testdata/rtc/v1.
func golden(t *testing.T, name string) (from []string, frames []*rtcv1.Frame) {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "contract", "testdata", "rtc", "v1")
	bin, err := os.ReadFile(filepath.Join(dir, name+".binpb")) //nolint:gosec // G304: the golden files
	if err != nil {
		t.Fatal(err)
	}
	js, err := os.ReadFile(filepath.Join(dir, name+".json")) //nolint:gosec // G304: the golden files
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Frames []struct {
			From  string          `json:"from"`
			Frame json.RawMessage `json:"frame"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(js, &v); err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(bin)
	for _, vf := range v.Frames {
		f := &rtcv1.Frame{}
		if err := protodelim.UnmarshalFrom(r, f); err != nil {
			t.Fatal(err)
		}
		var fromJSON rtcv1.Frame
		if err := protojson.Unmarshal(vf.Frame, &fromJSON); err != nil || !proto.Equal(f, &fromJSON) {
			t.Fatalf("%s: binary and JSON differ (%v)", name, err)
		}
		from, frames = append(from, vf.From), append(frames, f)
	}
	return from, frames
}

// TestBridge_GoldenVectors: each vector's client frames, given to the
// bridge in order, make the hub send exactly the vector's hub frames
// (CTR-09). A hub frame is awaited before the client frames after it.
func TestBridge_GoldenVectors(t *testing.T) {
	for _, name := range []string{"unary", "server_stream", "client_stream", "bidi", "fragmented", "error"} {
		t.Run(name, func(t *testing.T) {
			from, frames := golden(t, name)
			h := &handlers{big: bytes.Repeat([]byte{0xa5}, 40)}
			ch := newChannel()
			b := newBridge(t, h.mux(t), ch, func(o *Options) {
				if name == "fragmented" {
					o.FragmentSize = 16
				}
			})
			var want []*rtcv1.Frame
			for i, f := range frames {
				if from[i] == "client" {
					b.Receive(encode(t, f))
					continue
				}
				want = append(want, f)
				n := len(want)
				ch.waitFor(t, fmt.Sprintf("hub frame %d", n), func(fs []*rtcv1.Frame) bool { return len(fs) >= n })
			}
			time.Sleep(50 * time.Millisecond) // nothing more may follow
			got := ch.sent()
			if len(got) != len(want) {
				t.Fatalf("hub sent %d frames %v; want %d %v", len(got), got, len(want), want)
			}
			for i := range want {
				if !proto.Equal(got[i], want[i]) {
					t.Errorf("hub frame %d:\n got  %v\n want %v", i, got[i], want[i])
				}
			}
		})
	}
}

// TestBridge_Fragmentation: a 3 MiB reply arrives in frames of at most
// 64 KiB that reassemble to it.
func TestBridge_Fragmentation(t *testing.T) {
	big := make([]byte, 3<<20)
	for i := range big {
		big[i] = byte(i * 7)
	}
	h := &handlers{big: big}
	ch := newChannel()
	ch.maxMsg = 256 << 10
	b := newBridge(t, h.mux(t), ch, nil)
	b.Receive(encode(t, open(1, "/ipcam.test.v1.TestService/Big")))
	b.Receive(encode(t, half(1)))
	fs := ch.waitFor(t, "the close", func(fs []*rtcv1.Frame) bool { return closed(fs, 1) != nil })
	if st := closed(fs, 1).GetStatus(); st.GetCode() != 0 {
		t.Fatalf("status %v", st)
	}
	var got []byte
	ch.mu.Lock()
	sizes := append([]int(nil), ch.sizes...)
	ch.mu.Unlock()
	for i, f := range fs[:len(fs)-1] {
		if sizes[i] > MaxFrame {
			t.Fatalf("frame %d is %d bytes", i, sizes[i])
		}
		if f.GetContinued() != (i < len(fs)-2) {
			t.Fatalf("frame %d continued = %v", i, f.GetContinued())
		}
		got = append(got, f.GetMessage()...)
	}
	if !bytes.Equal(got, big) {
		t.Fatalf("reassembled %d bytes differ from the %d sent", len(got), len(big))
	}
}

// TestBridge_TooLarge: a request message over 4 MiB ends its call with
// resource_exhausted; the bridge keeps serving.
func TestBridge_TooLarge(t *testing.T) {
	ch := newChannel()
	b := newBridge(t, (&handlers{}).mux(t), ch, nil)
	b.Receive(encode(t, open(1, "/ipcam.test.v1.TestService/Echo")))
	part := make([]byte, 60<<10)
	for range (MaxMessage / len(part)) + 1 {
		b.Receive(encode(t, &rtcv1.Frame{CallId: 1, Body: &rtcv1.Frame_Message{Message: part}, Continued: true}))
	}
	fs := ch.waitFor(t, "the refusal", func(fs []*rtcv1.Frame) bool { return closed(fs, 1) != nil })
	if c := closed(fs, 1).GetStatus().GetCode(); c != uint32(connect.CodeResourceExhausted) {
		t.Fatalf("code %d; want resource_exhausted", c)
	}
	if closed(fs, 1).GetStatus().GetErrorInfo().GetCorrelationId() == "" {
		t.Error("the error has no ErrorInfo")
	}
	b.Receive(encode(t, open(2, "/ipcam.hub.v1.HubService/GetSettings")))
	b.Receive(encode(t, &rtcv1.Frame{CallId: 2, Body: &rtcv1.Frame_Message{Message: nil}}))
	fs = ch.waitFor(t, "the next call", func(fs []*rtcv1.Frame) bool { return closed(fs, 2) != nil })
	if c := closed(fs, 2).GetStatus().GetCode(); c != 0 {
		t.Fatalf("the next call: code %d", c)
	}
}

// TestBridge_33rdCall: 32 open calls are served; the 33rd is refused with
// resource_exhausted until one ends.
func TestBridge_33rdCall(t *testing.T) {
	h := &handlers{streaming: make(chan struct{}, MaxCalls)}
	ch := newChannel()
	b := newBridge(t, h.mux(t), ch, nil)
	for id := uint64(1); id <= MaxCalls; id++ {
		b.Receive(encode(t, open(id, "/ipcam.hub.v1.LiveService/WatchLiveEvents")))
		b.Receive(encode(t, &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Message{Message: nil}}))
		b.Receive(encode(t, half(id)))
	}
	for range MaxCalls {
		<-h.streaming
	}
	b.Receive(encode(t, open(MaxCalls+1, "/ipcam.hub.v1.HubService/GetSettings")))
	fs := ch.waitFor(t, "the refusal", func(fs []*rtcv1.Frame) bool { return closed(fs, MaxCalls+1) != nil })
	if c := closed(fs, MaxCalls+1).GetStatus().GetCode(); c != uint32(connect.CodeResourceExhausted) {
		t.Fatalf("code %d; want resource_exhausted", c)
	}
	b.Receive(encode(t, &rtcv1.Frame{CallId: 1, Body: &rtcv1.Frame_Cancel{Cancel: &rtcv1.Cancel{}}}))
	ch.waitFor(t, "the cancel", func(fs []*rtcv1.Frame) bool { return closed(fs, 1) != nil })
	b.Receive(encode(t, open(MaxCalls+2, "/ipcam.hub.v1.HubService/GetSettings")))
	b.Receive(encode(t, &rtcv1.Frame{CallId: MaxCalls + 2, Body: &rtcv1.Frame_Message{Message: nil}}))
	fs = ch.waitFor(t, "a call after one ended", func(fs []*rtcv1.Frame) bool { return closed(fs, MaxCalls+2) != nil })
	if c := closed(fs, MaxCalls+2).GetStatus().GetCode(); c != 0 {
		t.Fatalf("code %d after a call ended", c)
	}
}

// TestBridge_CancelStopsHandler: a cancel frame cancels the handler's
// context, and the call closes with canceled.
func TestBridge_CancelStopsHandler(t *testing.T) {
	h := &handlers{canceled: make(chan struct{}), streaming: make(chan struct{}, 1)}
	ch := newChannel()
	b := newBridge(t, h.mux(t), ch, nil)
	b.Receive(encode(t, open(1, "/ipcam.hub.v1.LiveService/WatchLiveEvents")))
	b.Receive(encode(t, &rtcv1.Frame{CallId: 1, Body: &rtcv1.Frame_Message{Message: nil}}))
	<-h.streaming
	b.Receive(encode(t, &rtcv1.Frame{CallId: 1, Body: &rtcv1.Frame_Cancel{Cancel: &rtcv1.Cancel{}}}))
	select {
	case <-h.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler's context was not canceled")
	}
	fs := ch.waitFor(t, "the close", func(fs []*rtcv1.Frame) bool { return closed(fs, 1) != nil })
	if c := closed(fs, 1).GetStatus().GetCode(); c != uint32(connect.CodeCanceled) {
		t.Fatalf("code %d; want canceled", c)
	}
}

// TestBridge_BackPressure: above 1 MiB buffered the bridge stops sending,
// and resumes when the channel drains.
func TestBridge_BackPressure(t *testing.T) {
	h := &handlers{streaming: make(chan struct{}, 1)}
	ch := newChannel()
	ch.buffered.Store(highWater + 1)
	b := newBridge(t, h.mux(t), ch, nil)
	b.Receive(encode(t, open(1, "/ipcam.hub.v1.LiveService/WatchLiveEvents")))
	b.Receive(encode(t, &rtcv1.Frame{CallId: 1, Body: &rtcv1.Frame_Message{Message: nil}}))
	time.Sleep(300 * time.Millisecond)
	if n := len(ch.sent()); n != 0 {
		t.Fatalf("%d frames sent above the high-water mark", n)
	}
	ch.buffered.Store(LowWater - 1)
	ch.mu.Lock()
	low := ch.low
	ch.mu.Unlock()
	low()
	ch.waitFor(t, "the events", func(fs []*rtcv1.Frame) bool { return len(fs) >= 2 })
}

// TestBridge_AuthorizeRefuses: a refused call gets the error's code and
// ErrorInfo; ErrEndSession also ends the session after the close frame.
func TestBridge_AuthorizeRefuses(t *testing.T) {
	ch := newChannel()
	fatal := make(chan error, 1)
	b := newBridge(t, (&handlers{}).mux(t), ch, func(o *Options) {
		o.Authorize = func(context.Context, string) error {
			return fmt.Errorf("%w: %w", ErrEndSession, connect.NewError(connect.CodeUnauthenticated, errors.New("hello first")))
		}
		o.OnFatal = func(err error) { fatal <- err }
	})
	b.Receive(encode(t, open(1, "/ipcam.hub.v1.HubService/GetSettings")))
	fs := ch.waitFor(t, "the refusal", func(fs []*rtcv1.Frame) bool { return closed(fs, 1) != nil })
	if c := closed(fs, 1).GetStatus().GetCode(); c != uint32(connect.CodeUnauthenticated) {
		t.Fatalf("code %d; want unauthenticated", c)
	}
	select {
	case err := <-fatal:
		if !errors.Is(err, ErrEndSession) {
			t.Fatalf("OnFatal(%v)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session was not ended")
	}
}

// TestBridge_ProtocolErrors: garbage, a client close frame and a call id
// that does not increase end the session, without a panic.
func TestBridge_ProtocolErrors(t *testing.T) {
	for name, msgs := range map[string][][]byte{
		"garbage":    {{0xff, 0xff, 0xff}},
		"close":      {mustMarshal(t, &rtcv1.Frame{CallId: 1, Body: &rtcv1.Frame_Close{Close: &rtcv1.CallClose{}}})},
		"empty":      {mustMarshal(t, &rtcv1.Frame{CallId: 1})},
		"id reused":  {mustMarshal(t, open(2, "/ipcam.hub.v1.HubService/GetSettings")), mustMarshal(t, open(2, "/ipcam.hub.v1.HubService/GetSettings"))},
		"too large":  {make([]byte, MaxFrame+1)},
		"id is zero": {mustMarshal(t, open(0, "/ipcam.hub.v1.HubService/GetSettings"))},
	} {
		t.Run(name, func(t *testing.T) {
			fatal := make(chan error, 1)
			b := newBridge(t, (&handlers{}).mux(t), newChannel(), func(o *Options) { o.OnFatal = func(err error) { fatal <- err } })
			for _, m := range msgs {
				b.Receive(m)
			}
			select {
			case err := <-fatal:
				if !errors.Is(err, ErrMalformed) {
					t.Fatalf("OnFatal(%v)", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no fatal error")
			}
		})
	}
}

// TestBridge_UnknownProcedure: unimplemented.
func TestBridge_UnknownProcedure(t *testing.T) {
	ch := newChannel()
	b := newBridge(t, (&handlers{}).mux(t), ch, nil)
	b.Receive(encode(t, open(1, "/ipcam.hub.v1.NoService/Nothing")))
	fs := ch.waitFor(t, "the refusal", func(fs []*rtcv1.Frame) bool { return closed(fs, 1) != nil })
	if c := closed(fs, 1).GetStatus().GetCode(); c != uint32(connect.CodeUnimplemented) {
		t.Fatalf("code %d; want unimplemented", c)
	}
}

// FuzzFrameDecode: no input panics the bridge or leaks its goroutines.
func FuzzFrameDecode(f *testing.F) {
	for _, name := range []string{"unary", "server_stream", "client_stream", "bidi", "fragmented", "error"} {
		dir := filepath.Join("..", "..", "..", "contract", "testdata", "rtc", "v1")
		bin, err := os.ReadFile(filepath.Join(dir, name+".binpb")) //nolint:gosec // G304: the golden files
		if err != nil {
			f.Fatal(err)
		}
		r := bytes.NewReader(bin)
		for {
			fr := &rtcv1.Frame{}
			if protodelim.UnmarshalFrom(r, fr) != nil {
				break
			}
			b, _ := proto.Marshal(fr)
			f.Add(b)
		}
	}
	f.Fuzz(func(t *testing.T, msg []byte) {
		h := &handlers{big: []byte{1}}
		b := New(Options{Handler: h.mux(t), Channel: newChannel(), Kind: testKind})
		b.Receive(msg)
		b.Receive(msg)
		// The input as a sequence of length-delimited frames: calls that
		// open, fragment and close across messages.
		r := bytes.NewReader(msg)
		for range 256 {
			fr := &rtcv1.Frame{}
			if protodelim.UnmarshalFrom(r, fr) != nil {
				break
			}
			m, _ := proto.Marshal(fr)
			b.Receive(m)
		}
		if n := b.buffered.Load(); n < 0 || n > MaxBuffered {
			t.Fatalf("buffered %d bytes; want 0..%d", n, MaxBuffered)
		}
		b.Close()
		done := make(chan struct{})
		go func() {
			b.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the bridge's goroutines did not end after Close")
		}
	})
}

// TestBridge_RefusalsBounded: a peer that stops reading and floods opens
// that are all refused gets no goroutine per refusal; past the queue the
// session ends.
func TestBridge_RefusalsBounded(t *testing.T) {
	ch := newChannel()
	ch.buffered.Store(highWater + 1) // the peer reads nothing
	fatal := make(chan error, 1)
	b := newBridge(t, (&handlers{}).mux(t), ch, func(o *Options) { o.OnFatal = func(err error) { fatal <- err } })
	before := runtime.NumGoroutine()
	for i := range uint64(5000) {
		b.Receive(encode(t, open(i+1, "/ipcam.hub.v1.NoService/Nothing")))
	}
	if n := runtime.NumGoroutine() - before; n > 10 {
		t.Fatalf("%d goroutines for 5000 refusals", n)
	}
	select {
	case err := <-fatal:
		if !errors.Is(err, errFlood) {
			t.Fatalf("OnFatal(%v)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the flood did not end the session")
	}
}

// TestBridge_UnknownBeforeHello (CTR-10): Authorize runs before the
// procedure's lookup, so an unknown first call ends the session too.
func TestBridge_UnknownBeforeHello(t *testing.T) {
	ch := newChannel()
	fatal := make(chan error, 1)
	b := newBridge(t, (&handlers{}).mux(t), ch, func(o *Options) {
		o.Authorize = func(context.Context, string) error {
			return fmt.Errorf("%w: %w", ErrEndSession, connect.NewError(connect.CodeUnauthenticated, errors.New("hello first")))
		}
		o.OnFatal = func(err error) { fatal <- err }
	})
	b.Receive(encode(t, open(1, "/ipcam.hub.v1.NoService/Nothing")))
	fs := ch.waitFor(t, "the refusal", func(fs []*rtcv1.Frame) bool { return closed(fs, 1) != nil })
	if c := closed(fs, 1).GetStatus().GetCode(); c != uint32(connect.CodeUnauthenticated) {
		t.Fatalf("code %d; want unauthenticated", c)
	}
	select {
	case <-fatal:
	case <-time.After(5 * time.Second):
		t.Fatal("the session was not ended")
	}
}

// TestBridge_IncompleteRequestTimesOut: a unary request whose last
// fragment never comes fails at the call's deadline and frees its bytes.
func TestBridge_IncompleteRequestTimesOut(t *testing.T) {
	ch := newChannel()
	b := newBridge(t, (&handlers{}).mux(t), ch, nil)
	b.Receive(encode(t, &rtcv1.Frame{CallId: 1, Body: &rtcv1.Frame_Open{Open: &rtcv1.CallOpen{
		Procedure: "/ipcam.hub.v1.HubService/GetSettings", Timeout: durationpb.New(50 * time.Millisecond)}}}))
	b.Receive(encode(t, &rtcv1.Frame{CallId: 1, Body: &rtcv1.Frame_Message{Message: make([]byte, 1000)}, Continued: true}))
	fs := ch.waitFor(t, "the timeout", func(fs []*rtcv1.Frame) bool { return closed(fs, 1) != nil })
	if c := closed(fs, 1).GetStatus().GetCode(); c != uint32(connect.CodeDeadlineExceeded) {
		t.Fatalf("code %d; want deadline_exceeded", c)
	}
	if n := b.buffered.Load(); n != 0 {
		t.Fatalf("%d bytes still held", n)
	}
}

// TestBridge_BufferBudget: the calls of a session hold at most
// MaxBuffered request bytes while reassembling.
func TestBridge_BufferBudget(t *testing.T) {
	ch := newChannel()
	b := newBridge(t, (&handlers{}).mux(t), ch, nil)
	part := make([]byte, 60<<10)
	var refused uint64
	for id := uint64(1); id <= MaxCalls && refused == 0; id++ {
		b.Receive(encode(t, open(id, "/ipcam.hub.v1.HubService/GetSettings")))
		for range (MaxMessage / len(part)) - 1 {
			b.Receive(encode(t, &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Message{Message: part}, Continued: true}))
			if closed(ch.sent(), id) != nil {
				refused = id
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		if closed(ch.sent(), id) != nil {
			refused = id
		}
	}
	if refused == 0 {
		t.Fatal("no call was refused")
	}
	if c := closed(ch.sent(), refused).GetStatus().GetCode(); c != uint32(connect.CodeResourceExhausted) {
		t.Fatalf("code %d; want resource_exhausted", c)
	}
	if n := b.buffered.Load(); n > MaxBuffered {
		t.Fatalf("%d bytes held; want at most %d", n, MaxBuffered)
	}
}
