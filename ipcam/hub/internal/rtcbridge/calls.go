package rtcbridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
)

// forwarded are the CallOpen metadata keys passed to the handler as
// headers (§7.6); others are dropped.
var forwarded = map[string]bool{"correlation-id": true, "idempotency-key": true, "accept-language": true}

// Connect's envelope flags.
const (
	flagCompressed = 0x01
	flagEndStream  = 0x02
)

// call is one open call: its request's reassembly and its handler.
type call struct {
	b      *Bridge
	id     uint64
	proc   string
	kind   Kind
	meta   map[string]string
	ctx    context.Context
	cancel context.CancelFunc

	// Guarded by mu.
	mu         sync.Mutex
	buf        []byte // the request message being reassembled
	started    bool   // the handler runs
	halfClosed bool
	override   *commonv1.Status // the close status set by the bridge
	queue      chan []byte      // a stream's whole request messages
	reqW       *io.PipeWriter   // a stream's request body
	bulk       *bulk            // the call's bulk channel, once opened
}

func newCall(b *Bridge, id uint64, proc string, kind Kind, meta map[string]string, timeout time.Duration) *call {
	ctx, cancel := context.WithCancel(b.ctx)
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(b.ctx, timeout)
	}
	return &call{b: b, id: id, proc: proc, kind: kind, meta: meta, ctx: ctx, cancel: cancel}
}

// watchDeadline fails a unary call whose request is still incomplete at its
// deadline: no handler watches its context yet.
func (c *call) watchDeadline() {
	context.AfterFunc(c.ctx, func() {
		c.mu.Lock()
		started := c.started
		c.mu.Unlock()
		if started || c.b.ctx.Err() != nil {
			return
		}
		code := connect.CodeCanceled
		if errors.Is(c.ctx.Err(), context.DeadlineExceeded) {
			code = connect.CodeDeadlineExceeded
		}
		c.fail(codeStatus(code))
	})
}

// receive takes a fragment of a request message.
func (c *call) receive(part []byte, more bool) {
	c.mu.Lock()
	if c.halfClosed || (c.started && !c.kind.Streaming()) {
		c.mu.Unlock()
		c.fail(codeStatus(connect.CodeInvalidArgument)) // a message after half-close, or a second unary one
		return
	}
	if len(c.buf)+len(part) > MaxMessage {
		c.mu.Unlock()
		c.fail(codeStatus(connect.CodeResourceExhausted))
		return
	}
	if c.b.buffered.Add(int64(len(part))) > MaxBuffered {
		c.b.buffered.Add(-int64(len(part)))
		c.mu.Unlock()
		c.fail(codeStatus(connect.CodeResourceExhausted))
		return
	}
	c.buf = append(c.buf, part...)
	if more {
		c.mu.Unlock()
		return
	}
	msg := c.buf
	c.buf = nil
	c.b.buffered.Add(-int64(len(msg)))
	if !c.kind.Streaming() {
		c.started = true
		c.mu.Unlock()
		c.run(bytes.NewReader(msg), int64(len(msg)))
		return
	}
	select {
	case c.queue <- msg:
		if !c.kind.ClientStream {
			// A server stream's request is one message: its end is implied,
			// so the handler does not wait for a half-close.
			c.halfClosed = true
			close(c.queue)
		}
		c.mu.Unlock()
	default:
		c.mu.Unlock()
		c.fail(codeStatus(connect.CodeResourceExhausted))
	}
}

// halfClose ends the request.
func (c *call) halfClose() {
	c.mu.Lock()
	if c.halfClosed {
		c.mu.Unlock()
		return
	}
	c.halfClosed = true
	pending := len(c.buf) > 0
	if c.kind.Streaming() {
		if c.queue != nil {
			close(c.queue)
		}
		c.mu.Unlock()
		if pending {
			c.fail(codeStatus(connect.CodeInvalidArgument))
		}
		return
	}
	if c.started {
		c.mu.Unlock()
		return
	}
	if pending { // the last fragment never came
		c.mu.Unlock()
		c.fail(codeStatus(connect.CodeInvalidArgument))
		return
	}
	c.started = true
	c.mu.Unlock()
	c.run(bytes.NewReader(nil), 0) // a unary call without a message: the empty one
}

// fail ends the call with st: the handler's context is canceled and its
// result discarded.
func (c *call) fail(st *commonv1.Status) {
	c.mu.Lock()
	if c.override == nil {
		c.override = st
	}
	c.b.buffered.Add(-int64(len(c.buf)))
	c.buf = nil
	started := c.started
	if !started {
		c.started = true // no handler will run
	}
	c.mu.Unlock()
	c.cancel()
	c.abortRequest()
	if !started {
		c.b.remove(c.id)
		c.b.closeAsync(c.id, st)
	}
}

// abortRequest unblocks a handler that reads the request.
func (c *call) abortRequest() {
	c.mu.Lock()
	w := c.reqW
	c.mu.Unlock()
	if w != nil {
		_ = w.CloseWithError(context.Canceled)
	}
}

// startStream runs a streaming call's handler at once; its request body is
// the queued messages, in Connect envelopes.
func (c *call) startStream() {
	pr, pw := io.Pipe()
	c.mu.Lock()
	c.queue = make(chan []byte, maxQueued)
	c.reqW = pw
	c.started = true
	c.mu.Unlock()
	c.b.wg.Add(1)
	go func() {
		defer c.b.wg.Done()
		c.pump(pw)
	}()
	c.run(pr, -1)
}

// pump writes the queued messages to the request body.
func (c *call) pump(pw *io.PipeWriter) {
	c.mu.Lock()
	q := c.queue
	c.mu.Unlock()
	var head [5]byte
	for {
		select {
		case <-c.ctx.Done():
			_ = pw.CloseWithError(c.ctx.Err())
			return
		case msg, ok := <-q:
			if !ok {
				_ = pw.Close()
				return
			}
			binary.BigEndian.PutUint32(head[1:], uint32(len(msg))) //nolint:gosec // G115: at most MaxMessage
			if _, err := pw.Write(head[:]); err != nil {
				return
			}
			if _, err := pw.Write(msg); err != nil {
				return
			}
		}
	}
}

// run starts the handler with body and relays its response.
func (c *call) run(body io.Reader, length int64) {
	c.b.wg.Add(1)
	go func() {
		defer c.b.wg.Done()
		st := c.serve(body, length)
		c.mu.Lock()
		if c.override != nil {
			st = c.override
		}
		c.mu.Unlock()
		sent := c.finishBulk(st.GetCode() == 0)
		c.cancel()
		c.b.remove(c.id)
		f := closeFrame(c.id, st)
		f.GetClose().BulkBytes = sent
		_ = c.b.send(f)
	}()
}

// serve runs the handler and sends its messages; it returns the call's
// status.
func (c *call) serve(body io.Reader, length int64) *commonv1.Status {
	req, err := http.NewRequestWithContext(WithBulk(c.ctx, c.openBulk), http.MethodPost, "http://rtc"+c.proc, body)
	if err != nil {
		return codeStatus(connect.CodeInvalidArgument)
	}
	req.RemoteAddr = "rtc"
	// A data channel is full duplex, as HTTP/2 is: connect-go serves bidi
	// streams only over HTTP/2.
	req.Proto, req.ProtoMajor, req.ProtoMinor = "HTTP/2.0", 2, 0
	req.ContentLength = length
	req.Header.Set("Connect-Protocol-Version", "1")
	if c.kind.Streaming() {
		req.Header.Set("Content-Type", "application/connect+proto")
	} else {
		req.Header.Set("Content-Type", "application/proto")
		if dl, ok := c.ctx.Deadline(); ok {
			req.Header.Set("Connect-Timeout-Ms", strconv.FormatInt(max(1, time.Until(dl).Milliseconds()), 10))
		}
	}
	for k, v := range c.meta {
		if forwarded[k] {
			req.Header.Set(k, v)
		}
	}
	pr, pw := io.Pipe()
	w := &responseWriter{h: http.Header{}, pw: pw, header: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				c.b.o.Log.Error("rpc handler panicked", "procedure", c.proc)
				w.writeHeader(http.StatusInternalServerError)
				_ = pw.CloseWithError(errors.New("handler panic"))
				return
			}
			w.writeHeader(http.StatusOK)
			_ = pw.Close()
		}()
		c.b.o.Handler.ServeHTTP(w, req)
	}()
	var st *commonv1.Status
	if c.kind.Streaming() {
		st = c.relayStream(pr, w)
	} else {
		st = c.relayUnary(pr, w)
	}
	_ = pr.CloseWithError(errDiscarded) // a handler still writing gets an error
	<-done
	return st
}

var errDiscarded = errors.New("rtcbridge: response discarded")

func (c *call) relayUnary(pr *io.PipeReader, w *responseWriter) *commonv1.Status {
	b, err := io.ReadAll(io.LimitReader(pr, MaxMessage+1))
	<-w.header
	switch {
	case err != nil:
		return codeStatus(connect.CodeInternal)
	case w.status != http.StatusOK:
		return statusOfWire(b, w.status)
	case len(b) > MaxMessage:
		return codeStatus(connect.CodeResourceExhausted)
	}
	if err := c.b.sendMessage(c.id, b); err != nil {
		return codeStatus(connect.CodeCanceled)
	}
	return okStatus()
}

func (c *call) relayStream(pr *io.PipeReader, w *responseWriter) *commonv1.Status {
	var head [5]byte
	for {
		if _, err := io.ReadFull(pr, head[:]); err != nil {
			<-w.header
			if w.status != http.StatusOK {
				return codeStatus(codeOfHTTP(w.status))
			}
			return codeStatus(connect.CodeInternal) // the stream ended without its end message
		}
		<-w.header
		if w.status != http.StatusOK {
			rest, _ := io.ReadAll(io.LimitReader(pr, MaxMessage))
			return statusOfWire(append(head[:], rest...), w.status)
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n > MaxMessage || head[0]&flagCompressed != 0 {
			return codeStatus(connect.CodeInternal)
		}
		msg := make([]byte, n)
		if _, err := io.ReadFull(pr, msg); err != nil {
			return codeStatus(connect.CodeInternal)
		}
		if head[0]&flagEndStream != 0 {
			var end endStream
			if err := json.Unmarshal(msg, &end); err != nil {
				return codeStatus(connect.CodeInternal)
			}
			if end.Error != nil {
				return wireStatus(end.Error)
			}
			return okStatus()
		}
		if err := c.b.sendMessage(c.id, msg); err != nil {
			return codeStatus(connect.CodeCanceled)
		}
	}
}

// responseWriter pipes a handler's body to the relay.
type responseWriter struct {
	h      http.Header
	pw     *io.PipeWriter
	once   sync.Once
	status int
	header chan struct{} // closed once status is set
}

func (w *responseWriter) Header() http.Header { return w.h }

func (w *responseWriter) writeHeader(code int) {
	w.once.Do(func() {
		w.status = code
		close(w.header)
	})
}

func (w *responseWriter) WriteHeader(code int) { w.writeHeader(code) }

func (w *responseWriter) Write(p []byte) (int, error) {
	w.writeHeader(http.StatusOK)
	return w.pw.Write(p)
}

// Flush is a no-op: every Write already reaches the relay.
func (w *responseWriter) Flush() {}
