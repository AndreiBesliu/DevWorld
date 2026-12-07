package session

import (
	"sync"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/rtcbridge"
)

// openBulk opens the hub's bulk channel label in the session's
// PeerConnection: reliable and ordered (§7.6).
func (s *Session) openBulk(label string) (rtcbridge.BulkChannel, error) {
	dc, err := s.pc.CreateDataChannel(label, nil)
	if err != nil {
		return nil, err
	}
	b := &bulkChannel{dataChannel: dataChannel{dc: dc, pc: s.pc}, opened: make(chan struct{}), closed: make(chan struct{})}
	var openOnce sync.Once
	dc.OnOpen(func() { openOnce.Do(func() { close(b.opened) }) })
	dc.OnClose(func() { b.closeOnce.Do(func() { close(b.closed) }) })
	return b, nil
}

// bulkChannel adapts a Pion data channel to rtcbridge.BulkChannel.
type bulkChannel struct {
	dataChannel
	opened, closed chan struct{}
	closeOnce      sync.Once
}

func (b *bulkChannel) Opened() <-chan struct{} { return b.opened }
func (b *bulkChannel) Closed() <-chan struct{} { return b.closed }

func (b *bulkChannel) Close() error {
	err := b.dc.Close()
	b.closeOnce.Do(func() { close(b.closed) })
	return err
}
