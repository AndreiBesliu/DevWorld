package rtcbridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	rtcv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/rtc/v1"
)

// fakeBulk is a bulk channel whose buffer drains at a set pace.
type fakeBulk struct {
	label    string
	opened   chan struct{}
	closed   chan struct{}
	once     sync.Once
	mu       sync.Mutex
	data     bytes.Buffer
	sizes    []int
	buffered atomic.Int64
	maxBuf   atomic.Int64
	low      func()
	drain    bool // the buffer empties at every Send
}

func newFakeBulk(label string, drain bool) *fakeBulk {
	f := &fakeBulk{label: label, opened: make(chan struct{}), closed: make(chan struct{}), drain: drain}
	close(f.opened)
	return f
}

func (f *fakeBulk) Send(p []byte) error {
	select {
	case <-f.closed:
		return io.ErrClosedPipe
	default:
	}
	f.mu.Lock()
	f.data.Write(p)
	f.sizes = append(f.sizes, len(p))
	f.mu.Unlock()
	if !f.drain {
		b := f.buffered.Add(int64(len(p)))
		if b > f.maxBuf.Load() {
			f.maxBuf.Store(b)
		}
	}
	return nil
}

// drainTo empties the buffer to n bytes and calls the low callback.
func (f *fakeBulk) drainTo(n int64) {
	f.buffered.Store(n)
	f.mu.Lock()
	low := f.low
	f.mu.Unlock()
	if low != nil && n <= LowWater {
		low()
	}
}

func (f *fakeBulk) BufferedAmount() uint64 { return uint64(f.buffered.Load()) } //nolint:gosec // never negative
func (f *fakeBulk) OnBufferedAmountLow(fn func()) {
	f.mu.Lock()
	f.low = fn
	f.mu.Unlock()
}
func (f *fakeBulk) MaxMessageSize() int     { return 0 }
func (f *fakeBulk) Opened() <-chan struct{} { return f.opened }
func (f *fakeBulk) Closed() <-chan struct{} { return f.closed }
func (f *fakeBulk) Close() error            { f.once.Do(func() { close(f.closed) }); return nil }
func (f *fakeBulk) size() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.data.Len()
}

func (f *fakeBulk) isClosed() bool {
	select {
	case <-f.closed:
		return true
	default:
		return false
	}
}

// bulkEnv is a bridge whose test procedure Bulk writes size bytes on its
// call's bulk channel, waiting on hold first when set.
type bulkEnv struct {
	b     *Bridge
	ch    *channel
	mu    sync.Mutex
	bulks map[string]*fakeBulk
	open  atomic.Int32
	size  int
	hold  chan struct{}
	drain bool
	errs  chan error
}

func newBulkEnv(t *testing.T, size int, drain bool, mods ...func(*Options)) *bulkEnv {
	t.Helper()
	e := &bulkEnv{ch: newChannel(), bulks: map[string]*fakeBulk{}, size: size, drain: drain, errs: make(chan error, 16)}
	mux := http.NewServeMux()
	mux.Handle("/ipcam.test.v1.TestService/Big", connect.NewUnaryHandlerSimple("/ipcam.test.v1.TestService/Big",
		func(ctx context.Context, _ *raw) (*raw, error) {
			w, err := BulkFromContext(ctx)
			if err != nil {
				e.errs <- err
				return nil, err
			}
			if e.hold != nil {
				select {
				case <-e.hold:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			payload := make([]byte, e.size)
			for i := range payload {
				payload[i] = byte(i)
			}
			if _, err := w.Write(payload); err != nil {
				e.errs <- err
				_ = w.Close() // a handler that closes anyway: the slot is still free at once
				return nil, err
			}
			return &raw{}, w.Close()
		}, connect.WithCodec(rawCodec{})))
	e.b = newBridge(t, mux, e.ch, func(o *Options) {
		o.OpenBulk = func(label string) (BulkChannel, error) {
			f := newFakeBulk(label, e.drain)
			e.mu.Lock()
			e.bulks[label] = f
			e.mu.Unlock()
			e.open.Add(1)
			go func() { <-f.closed; e.open.Add(-1) }()
			return f, nil
		}
		for _, m := range mods {
			m(o)
		}
	})
	return e
}

func (e *bulkEnv) call(t *testing.T, id uint64) {
	t.Helper()
	e.b.Receive(encode(t, open(id, "/ipcam.test.v1.TestService/Big")))
	e.b.Receive(encode(t, &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Message{Message: nil}}))
}

func (e *bulkEnv) bulk(label string) *fakeBulk {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.bulks[label]
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 10 s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestBulk_BytesCountInClose: the call's bytes arrive on bulk/<call_id> in
// messages of at most 64 KiB, and its close frame counts them.
func TestBulk_BytesCountInClose(t *testing.T) {
	e := newBulkEnv(t, 300_000, true)
	e.call(t, 7)
	fs := e.ch.waitFor(t, "the close", func(fs []*rtcv1.Frame) bool { return closed(fs, 7) != nil })
	c := closed(fs, 7)
	if c.GetStatus().GetCode() != 0 || c.GetBulkBytes() != 300_000 {
		t.Fatalf("close %v; want OK with 300000 bulk bytes", c)
	}
	f := e.bulk("bulk/7")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data.Len() != 300_000 || f.data.Bytes()[256] != 0 || f.data.Bytes()[257] != 1 {
		t.Fatalf("%d bytes on the channel", f.data.Len())
	}
	for _, n := range f.sizes {
		if n > bulkMessage {
			t.Fatalf("a message of %d bytes", n)
		}
	}
}

// TestBulk_FiveWaitsForFour: a fifth call waits for a bulk channel until
// one of four closes; after bulkWait it fails with resource_exhausted.
func TestBulk_FiveWaitsForFour(t *testing.T) {
	e := newBulkEnv(t, 10, true)
	e.hold = make(chan struct{})
	for id := uint64(1); id <= 5; id++ {
		e.call(t, id)
	}
	waitUntil(t, "four open", func() bool { return e.open.Load() == 4 })
	time.Sleep(100 * time.Millisecond)
	if n := e.open.Load(); n != 4 {
		t.Fatalf("%d bulk channels open; want 4", n)
	}
	e.hold <- struct{}{} // one call writes and closes
	var first *fakeBulk
	waitUntil(t, "a written channel", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, f := range e.bulks {
			if f.size() == 10 {
				first = f
				return true
			}
		}
		return false
	})
	_ = first.Close() // the client has every byte and closes it
	waitUntil(t, "the fifth opens", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return len(e.bulks) == 5
	})
	close(e.hold)

	// A fifth that waits longer than bulkWait.
	e2 := newBulkEnv(t, 10, true, func(o *Options) { o.BulkWait = 200 * time.Millisecond })
	e2.hold = make(chan struct{})
	defer close(e2.hold)
	for id := uint64(1); id <= 5; id++ {
		e2.call(t, id)
	}
	// The calls start in any order: one of the five is refused.
	e2.ch.waitFor(t, "a refusal", func(fs []*rtcv1.Frame) bool {
		for id := uint64(1); id <= 5; id++ {
			if c := closed(fs, id); c != nil {
				if c.GetStatus().GetCode() != uint32(connect.CodeResourceExhausted) {
					t.Fatalf("call %d closed with %v; want resource_exhausted", id, c)
				}
				return true
			}
		}
		return false
	})
}

// TestBulk_CancelClosesChannel: a Cancel stops the handler's writes and
// closes the call's channel at once, and its slot is free.
func TestBulk_CancelClosesChannel(t *testing.T) {
	e := newBulkEnv(t, 64<<20, false) // never drains: the write blocks
	e.call(t, 3)
	waitUntil(t, "the channel", func() bool { return e.bulk("bulk/3") != nil })
	f := e.bulk("bulk/3")
	waitUntil(t, "a full buffer", func() bool { return f.buffered.Load() > highWater })
	e.b.Receive(encode(t, &rtcv1.Frame{CallId: 3, Body: &rtcv1.Frame_Cancel{Cancel: &rtcv1.Cancel{}}}))
	fs := e.ch.waitFor(t, "the close", func(fs []*rtcv1.Frame) bool { return closed(fs, 3) != nil })
	if c := closed(fs, 3); c.GetStatus().GetCode() != uint32(connect.CodeCanceled) {
		t.Fatalf("close %v; want canceled", c)
	}
	waitUntil(t, "the channel closed", f.isClosed)
	if n := len(e.b.bulkSlots); n != 0 {
		t.Fatalf("%d slots held after the cancel", n)
	}
	select {
	case err := <-e.errs:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the write ended with %v; want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the write did not end")
	}
}

// TestBulk_Backpressure: the writer pauses with more than 1 MiB buffered
// and resumes when the buffer drains to 256 KiB.
func TestBulk_Backpressure(t *testing.T) {
	e := newBulkEnv(t, 8<<20, false)
	e.call(t, 1)
	waitUntil(t, "the channel", func() bool { return e.bulk("bulk/1") != nil })
	f := e.bulk("bulk/1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			fs := e.ch.sent()
			if closed(fs, 1) != nil {
				return
			}
			if f.buffered.Load() > highWater {
				time.Sleep(2 * time.Millisecond)
				f.drainTo(LowWater)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	fs := e.ch.waitFor(t, "the close", func(fs []*rtcv1.Frame) bool { return closed(fs, 1) != nil })
	<-done
	if c := closed(fs, 1); c.GetBulkBytes() != 8<<20 {
		t.Fatalf("close %v", c)
	}
	if m := f.maxBuf.Load(); m > highWater+bulkMessage {
		t.Errorf("%d bytes buffered at most; want ≤ 1 MiB + one message", m)
	}
}

// TestBulk_NoSession: outside a session BulkFromContext fails with
// failed_precondition.
func TestBulk_NoSession(t *testing.T) {
	_, err := BulkFromContext(t.Context())
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !errors.Is(err, ErrNoBulk) {
		t.Fatalf("err %v", err)
	}
}
