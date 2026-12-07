package rtcbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
)

// Bulk channels (§7.6, ported from the MI9 spike): for a call's bytes the
// hub opens "bulk/<call_id>", reliable and ordered, at most MaxBulk per
// session. The call's reply says how many bytes come, so the client closes
// the channel once it has them all; the hub side closes it after
// closeGrace otherwise, since a reset right after the last byte made Chrome
// lose the next bulk channel's bytes now and then (MI9). CallClose's
// bulk_bytes counts what was sent.
const (
	// MaxBulk is how many bulk channels a session holds open at once.
	MaxBulk = 4
	// bulkOpenWait is how long a new bulk channel may take to open.
	bulkOpenWait = 10 * time.Second
	// bulkMessage bounds a bulk message: 64 KiB, or the peer's
	// max-message-size when smaller.
	bulkMessage = 64 << 10
)

const (
	// bulkWait is how long a call waits for a free bulk channel, unless
	// Options.BulkWait says otherwise.
	bulkWait = 10 * time.Second
	// closeGrace is how long the hub side holds a written bulk channel
	// open for the client to close it.
	closeGrace = 10 * time.Second
)

// BulkChannel is a data channel the hub opened for a call's bytes; the
// session adapts Pion's.
type BulkChannel interface {
	Channel
	// Opened is closed once the channel is open, Closed once it closed,
	// from either side.
	Opened() <-chan struct{}
	Closed() <-chan struct{}
	Close() error
}

// ErrNoBulk is a call with no bulk channel to send on: one served
// outside a session, such as over the loopback listener.
var ErrNoBulk = errors.New("rtcbridge: no bulk channel outside a session")

// bulkKey is the context key of a call's bulk opener.
type bulkKey struct{}

// BulkOpener opens a call's bulk channel.
type BulkOpener func() (io.WriteCloser, error)

// WithBulk returns ctx with open as its call's bulk opener: tests serve
// handlers that send bulk bytes without a session with it.
func WithBulk(ctx context.Context, open BulkOpener) context.Context {
	return context.WithValue(ctx, bulkKey{}, open)
}

// BulkFromContext opens the bulk channel of the call that ctx belongs to,
// once: it waits while MaxBulk are open, a resource_exhausted error after
// bulkWait. The writer sends in messages of at most 64 KiB, pausing while
// more than 1 MiB is buffered until 256 KiB is. Close marks the end of the
// bytes; a canceled call closes the channel at once. Outside a session it
// fails with ErrNoBulk, a failed_precondition error.
func BulkFromContext(ctx context.Context) (io.WriteCloser, error) {
	open, ok := ctx.Value(bulkKey{}).(BulkOpener)
	if !ok {
		return nil, connect.NewError(connect.CodeFailedPrecondition, ErrNoBulk)
	}
	return open()
}

// bulk is a call's bulk channel.
type bulk struct {
	c      *call
	ch     BulkChannel
	low    chan struct{}
	sent   atomic.Int64
	once   sync.Once // the channel's end
	closed atomic.Bool
}

// errBulkOpened is a second bulk channel asked for by one call.
var errBulkOpened = errors.New("rtcbridge: the call's bulk channel is already open")

// openBulk is the call's BulkOpener.
func (c *call) openBulk() (io.WriteCloser, error) {
	c.mu.Lock()
	if c.bulk != nil {
		c.mu.Unlock()
		return nil, connect.NewError(connect.CodeInternal, errBulkOpened)
	}
	c.mu.Unlock()
	if c.b.o.OpenBulk == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, ErrNoBulk)
	}
	wait := time.NewTimer(c.b.o.BulkWait)
	defer wait.Stop()
	select {
	case c.b.bulkSlots <- struct{}{}:
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	case <-wait.C:
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("rtcbridge: %d bulk channels are open", MaxBulk))
	}
	ch, err := c.b.o.OpenBulk(fmt.Sprintf("bulk/%d", c.id))
	if err != nil {
		<-c.b.bulkSlots
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	bk := &bulk{c: c, ch: ch, low: make(chan struct{}, 1)}
	ch.OnBufferedAmountLow(func() {
		select {
		case bk.low <- struct{}{}:
		default:
		}
	})
	c.mu.Lock()
	c.bulk = bk
	c.mu.Unlock()
	t := time.NewTimer(bulkOpenWait)
	defer t.Stop()
	select {
	case <-ch.Opened():
		return bk, nil
	case <-ch.Closed():
		err = errors.New("rtcbridge: the bulk channel closed before it opened")
	case <-c.ctx.Done():
		err = c.ctx.Err()
	case <-t.C:
		err = errors.New("rtcbridge: the bulk channel did not open")
	}
	bk.end(false)
	return nil, connect.NewError(connect.CodeUnavailable, err)
}

// Write sends p in messages, with the backpressure of §7.6.
func (bk *bulk) Write(p []byte) (int, error) {
	size := bulkMessage
	if m := bk.ch.MaxMessageSize(); m > 0 && m < size {
		size = m
	}
	n := 0
	for len(p) > 0 {
		if bk.closed.Load() {
			return n, io.ErrClosedPipe
		}
		for bk.ch.BufferedAmount() > highWater {
			t := time.NewTimer(100 * time.Millisecond) // in case a callback is missed
			select {
			case <-bk.low:
			case <-bk.c.ctx.Done():
			case <-bk.ch.Closed():
			case <-t.C:
			}
			t.Stop()
			if err := bk.c.ctx.Err(); err != nil {
				return n, err
			}
			select {
			case <-bk.ch.Closed():
				return n, io.ErrClosedPipe
			default:
			}
		}
		if err := bk.c.ctx.Err(); err != nil {
			return n, err
		}
		chunk := p[:min(len(p), size)]
		if err := bk.ch.Send(chunk); err != nil {
			return n, err
		}
		bk.sent.Add(int64(len(chunk)))
		n += len(chunk)
		p = p[len(chunk):]
	}
	return n, nil
}

// Close marks the end of the bytes: the channel waits, without holding
// the handler, for the client to close it, at most closeGrace. A Close
// after the call ended (a cancel) ends the channel at once.
func (bk *bulk) Close() error {
	bk.end(bk.c.ctx.Err() == nil)
	return nil
}

// end ends the channel once: after its grace when graceful, else at once;
// then its slot is free.
func (bk *bulk) end(graceful bool) {
	bk.once.Do(func() {
		bk.closed.Store(true)
		finish := func() {
			_ = bk.ch.Close()
			<-bk.c.b.bulkSlots
		}
		if !graceful {
			finish()
			return
		}
		bk.c.b.wg.Go(func() {
			t := time.NewTimer(closeGrace)
			defer t.Stop()
			select {
			case <-bk.ch.Closed():
			case <-t.C:
			case <-bk.c.b.ctx.Done():
			}
			finish()
		})
	})
}

// finishBulk ends the call's bulk channel when its handler is done: a
// channel the handler left open ends gracefully if the call succeeded, at
// once otherwise. It returns the bytes sent.
func (c *call) finishBulk(ok bool) int64 {
	c.mu.Lock()
	bk := c.bulk
	c.mu.Unlock()
	if bk == nil {
		return 0
	}
	bk.end(ok && c.ctx.Err() == nil)
	return bk.sent.Load()
}
