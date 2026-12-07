package rtcbridge

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	rtcv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/rtc/v1"
)

// Back-pressure (§7.6): sends pause while the channel buffers more than
// highWater, and resume when it drains below the low threshold, which the
// Channel's owner sets to LowWater.
const (
	highWater = 1 << 20
	LowWater  = 256 << 10
)

// The call timeouts of §7.6: unary calls 15 s, PTZ 2 s, streams none.
const (
	unaryTimeout = 15 * time.Second
	ptzTimeout   = 2 * time.Second
	ptzPrefix    = "/ipcam.hub.v1.PtzService/"
)

// maxQueued is how many whole request messages of a stream may wait for
// its handler.
const maxQueued = 64

// MaxBuffered bounds the request bytes that all of a session's calls hold
// while they reassemble: past it a fragment fails its call with
// resource_exhausted. Without it a peer could hold MaxCalls × MaxMessage.
const MaxBuffered = 8 << 20

// maxRefusals is how many refused calls' close frames may wait to be sent;
// a peer that outruns them breaks the protocol.
const maxRefusals = 2 * MaxCalls

// errFlood is a peer that opens calls faster than their refusals drain.
var errFlood = errors.New("rtcbridge: too many refused calls")

// Channel is the "rpc" data channel. Pion's *webrtc.DataChannel satisfies it
// through a small adapter in the session package.
type Channel interface {
	Send(msg []byte) error
	BufferedAmount() uint64
	// OnBufferedAmountLow sets the callback for a drop below LowWater.
	OnBufferedAmountLow(f func())
	// MaxMessageSize is the negotiated SCTP limit; 0 when unknown.
	MaxMessageSize() int
}

// Kind is a procedure's stream type.
type Kind struct{ ClientStream, ServerStream bool }

// Streaming reports whether the call uses Connect's streaming protocol.
func (k Kind) Streaming() bool { return k.ClientStream || k.ServerStream }

// ProcedureKind is the kind of a procedure ("/pkg.Service/Method") of a
// generated service; false when no linked service has it.
func ProcedureKind(procedure string) (Kind, bool) {
	svc, method, ok := strings.Cut(strings.TrimPrefix(procedure, "/"), "/")
	if !ok || svc == "" || method == "" {
		return Kind{}, false
	}
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(svc))
	if err != nil {
		return Kind{}, false
	}
	sd, ok := d.(protoreflect.ServiceDescriptor)
	if !ok {
		return Kind{}, false
	}
	md := sd.Methods().ByName(protoreflect.Name(method))
	if md == nil {
		return Kind{}, false
	}
	return Kind{ClientStream: md.IsStreamingClient(), ServerStream: md.IsStreamingServer()}, true
}

// ErrEndSession ends the session, when an Authorize error wraps it, after the
// refused call's close frame is sent (a call before Hello, CTR-10).
var ErrEndSession = errors.New("rtcbridge: the session must end")

// Options configure a Bridge.
type Options struct {
	// Handler serves the calls: the Connect handler of rpc.New.
	Handler http.Handler
	Channel Channel
	// Context is the parent of every call's context; the session puts its
	// identity in it. Background when nil.
	Context context.Context
	// Authorize runs before each call's handler; its error refuses the
	// call with the error's code and ErrorInfo.
	Authorize func(ctx context.Context, procedure string) error
	// Kind is a procedure's stream type; ProcedureKind when nil.
	Kind func(procedure string) (Kind, bool)
	// OnFatal is called, once and on its own goroutine, when the peer
	// breaks the protocol or Authorize ends the session.
	OnFatal func(error)
	// OpenBulk opens the hub's data channel label for a call's bytes
	// ("bulk/<call_id>", §7.6); nil serves no bulk channel.
	OpenBulk func(label string) (BulkChannel, error)
	// BulkWait is how long a call waits for a free bulk channel; 10 s
	// when 0.
	BulkWait time.Duration
	// FragmentSize overrides the payload size of a message frame (tests).
	FragmentSize int
	Log          *slog.Logger
}

// Bridge serves one session's calls. Receive takes each SCTP message.
type Bridge struct {
	o      Options
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	calls  map[uint64]*call
	lastID uint64
	closed bool

	sendMu sync.Mutex
	low    chan struct{}

	// refusals are the close frames of calls refused before a handler
	// ran, sent in order by one goroutine.
	refusals chan *rtcv1.Frame
	// buffered is the request bytes the calls hold while they reassemble.
	buffered atomic.Int64

	// bulkSlots holds a token per open bulk channel, at most MaxBulk.
	bulkSlots chan struct{}

	fatalOnce sync.Once
	wg        sync.WaitGroup
}

// New returns a Bridge over o.Channel.
func New(o Options) *Bridge {
	if o.Context == nil {
		o.Context = context.Background()
	}
	if o.Kind == nil {
		o.Kind = ProcedureKind
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.BulkWait <= 0 {
		o.BulkWait = bulkWait
	}
	ctx, cancel := context.WithCancel(o.Context)
	b := &Bridge{o: o, ctx: ctx, cancel: cancel, calls: map[uint64]*call{}, low: make(chan struct{}, 1),
		refusals: make(chan *rtcv1.Frame, maxRefusals), bulkSlots: make(chan struct{}, MaxBulk)}
	o.Channel.OnBufferedAmountLow(func() {
		select {
		case b.low <- struct{}{}:
		default:
		}
	})
	b.wg.Add(1)
	go b.sendRefusals()
	return b
}

// sendRefusals sends the refused calls' close frames until Close.
func (b *Bridge) sendRefusals() {
	defer b.wg.Done()
	for {
		select {
		case <-b.ctx.Done():
			return
		case f := <-b.refusals:
			_ = b.send(f)
		}
	}
}

// Receive handles one SCTP message of the "rpc" channel. It never blocks
// on a handler.
func (b *Bridge) Receive(msg []byte) {
	f, err := decodeFrame(msg)
	if err != nil {
		b.fatal(err)
		return
	}
	switch body := f.GetBody().(type) {
	case *rtcv1.Frame_Open:
		b.open(f.GetCallId(), body.Open)
	case *rtcv1.Frame_Message:
		b.message(f.GetCallId(), body.Message, f.GetContinued())
	case *rtcv1.Frame_Cancel:
		b.cancelCall(f.GetCallId())
	case *rtcv1.Frame_HalfClose:
		b.halfClose(f.GetCallId())
	default: // a close from the client, or no body
		b.fatal(ErrMalformed)
	}
}

// Close ends every call and stops sending. It does not wait: Wait does.
func (b *Bridge) Close() {
	b.mu.Lock()
	b.closed = true
	calls := make([]*call, 0, len(b.calls))
	for _, c := range b.calls {
		calls = append(calls, c)
	}
	b.mu.Unlock()
	b.cancel()
	for _, c := range calls {
		c.abortRequest()
	}
}

// Wait waits for every call's goroutines after Close.
func (b *Bridge) Wait() { b.wg.Wait() }

func (b *Bridge) fatal(err error) {
	b.fatalOnce.Do(func() {
		b.o.Log.Warn("rpc channel protocol error; closing the session", "err", err.Error())
		if b.o.OnFatal != nil {
			go b.o.OnFatal(err)
		}
	})
}

func (b *Bridge) open(id uint64, open *rtcv1.CallOpen) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if id <= b.lastID {
		b.mu.Unlock()
		b.fatal(ErrMalformed)
		return
	}
	b.lastID = id
	b.mu.Unlock()
	proc := open.GetProcedure()
	kind, known := b.o.Kind(proc)
	// Authorize first: a call before Hello ends the session whatever its
	// procedure (CTR-10).
	if b.o.Authorize != nil {
		if err := b.o.Authorize(b.ctx, proc); err != nil {
			b.closeAsync(id, errStatus(err))
			if errors.Is(err, ErrEndSession) {
				b.fatal(err)
			}
			return
		}
	}
	if !known {
		b.closeAsync(id, codeStatus(connect.CodeUnimplemented))
		return
	}
	timeout := time.Duration(0)
	if t := open.GetTimeout(); t != nil && t.AsDuration() > 0 {
		timeout = t.AsDuration()
	}
	if !kind.Streaming() {
		limit := unaryTimeout
		if strings.HasPrefix(proc, ptzPrefix) {
			limit = ptzTimeout
		}
		if timeout == 0 || timeout > limit {
			timeout = limit
		}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if len(b.calls) >= MaxCalls {
		b.mu.Unlock()
		b.closeAsync(id, codeStatus(connect.CodeResourceExhausted))
		return
	}
	c := newCall(b, id, proc, kind, open.GetMetadata(), timeout)
	b.calls[id] = c
	b.mu.Unlock()
	if kind.Streaming() {
		c.startStream()
	} else {
		c.watchDeadline()
	}
}

func (b *Bridge) lookup(id uint64) *call {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[id]
}

func (b *Bridge) message(id uint64, part []byte, more bool) {
	if c := b.lookup(id); c != nil {
		c.receive(part, more)
	}
}

func (b *Bridge) halfClose(id uint64) {
	if c := b.lookup(id); c != nil {
		c.halfClose()
	}
}

func (b *Bridge) cancelCall(id uint64) {
	if c := b.lookup(id); c != nil {
		// The client gave up: its close needs no ErrorInfo.
		c.fail(&commonv1.Status{Code: uint32(connect.CodeCanceled)})
	}
}

// remove forgets a finished call.
func (b *Bridge) remove(id uint64) {
	b.mu.Lock()
	delete(b.calls, id)
	b.mu.Unlock()
}

// closeAsync queues the close frame of a call that no handler ran, without
// blocking Receive. A full queue ends the session: the peer opens calls
// faster than it reads their refusals.
func (b *Bridge) closeAsync(id uint64, st *commonv1.Status) {
	select {
	case b.refusals <- closeFrame(id, st):
	default:
		b.fatal(errFlood)
	}
}

// errClosed is a send after Close.
var errClosed = errors.New("rtcbridge: closed")

// send writes one frame, waiting while the channel buffers more than
// highWater.
func (b *Bridge) send(f *rtcv1.Frame) error {
	msg, err := encodeFrame(f)
	if err != nil {
		return err
	}
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	for b.o.Channel.BufferedAmount() > highWater {
		t := time.NewTimer(100 * time.Millisecond) // in case a callback is missed
		select {
		case <-b.low:
		case <-b.ctx.Done():
		case <-t.C:
		}
		t.Stop()
		if b.ctx.Err() != nil {
			return errClosed
		}
	}
	if b.ctx.Err() != nil {
		return errClosed
	}
	return b.o.Channel.Send(msg)
}

// fragmentSize is a message frame's largest payload.
func (b *Bridge) fragmentSize() int {
	if b.o.FragmentSize > 0 {
		return b.o.FragmentSize
	}
	limit := MaxFrame
	if m := b.o.Channel.MaxMessageSize(); m > 0 && m < limit {
		limit = m
	}
	return max(limit-frameOverhead, 1)
}

// sendMessage sends one message of call id, in fragments.
func (b *Bridge) sendMessage(id uint64, msg []byte) error {
	size := b.fragmentSize()
	for {
		n := min(len(msg), size)
		if err := b.send(messageFrame(id, msg[:n], n < len(msg))); err != nil {
			return err
		}
		msg = msg[n:]
		if len(msg) == 0 {
			return nil
		}
	}
}
