package transport

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	// legacyPacketSize is the largest message older receivers accept.
	legacyPacketSize = 16 * 1024
	// largePacketSize fits several full TLS records. Peers send it only to
	// receivers that advertise largePackets; every current receiver accepts it.
	largePacketSize = 64 * 1024
	// maxQueuedPacketBytes bounds undelivered receive data per link.
	maxQueuedPacketBytes = 8 << 20
	// maxQueuedPackets holds everything the gateway can deliver at once in small
	// records, so a short stall does not close a relay link. An SCTP window can
	// hold many more small records; the reader of a direct link waits instead.
	maxQueuedPackets = 1024
)

// packetConn turns ordered, reliable messages into the byte stream TLS expects.
// The session multiplexer above TLS supplies stream-level flow control.
type packetConn struct {
	ctx           context.Context
	cancel        context.CancelFunc
	in            chan *packetBuffer
	send          func(context.Context, []byte) error
	onClose       func()
	once          sync.Once
	readMu        sync.Mutex
	writeMu       sync.Mutex
	buffer        []byte
	current       *packetBuffer
	mu            sync.Mutex
	readDeadline  time.Time
	writeDeadline time.Time
	changed       chan struct{}
	// writeCtx is reused across writes until a deadline cancels it; writing
	// reports whether a write is in progress for the deadline timer.
	writeCtx    context.Context
	writeCancel context.CancelFunc
	writing     bool
	writeTimer  *time.Timer
	queued      int // Undelivered receive bytes, protected by mu.
	// room wakes pushWait after a read made space in the queue.
	room  chan struct{}
	cause string // Why the connection failed; see fail. Protected by mu.
	// onConsume, when set before the first read, reports each packet taken
	// from the receive queue.
	onConsume func(bytes int)
	// packetSize is fixed before the link carries traffic.
	packetSize int
	// holding and held batch TLS records under writeMu; see holdWrites.
	holding bool
	held    []byte
}

type packetBuffer struct {
	data   []byte
	bucket int
	owned  bool // data is caller-owned (pushOwned); never returned to a pool.
}

var packetBuffers = [4]sync.Pool{
	{New: func() any { return &packetBuffer{data: make([]byte, 1024), bucket: 0} }},
	{New: func() any { return &packetBuffer{data: make([]byte, 4096), bucket: 1} }},
	{New: func() any { return &packetBuffer{data: make([]byte, legacyPacketSize), bucket: 2} }},
	{New: func() any { return &packetBuffer{data: make([]byte, largePacketSize), bucket: 3} }},
}

var ownedPacketBuffers = sync.Pool{New: func() any { return &packetBuffer{owned: true} }}

func releasePacket(b *packetBuffer) {
	if b == nil {
		return
	}
	if b.owned {
		b.data = nil
		ownedPacketBuffers.Put(b)
		return
	}
	packetBuffers[b.bucket].Put(b)
}

func newConn(parent context.Context, send func(context.Context, []byte) error, closeFn func()) *packetConn {
	ctx, cancel := context.WithCancel(parent)
	return &packetConn{ctx: ctx, cancel: cancel, in: make(chan *packetBuffer, maxQueuedPackets), send: send, onClose: closeFn, changed: make(chan struct{}), room: make(chan struct{}, 1), packetSize: legacyPacketSize}
}

// pushOwned queues b without copying; the caller transfers ownership and
// must not mutate or reuse it. Relay receive uses it for protobuf payloads
// that already own a fresh allocation per packet.
func (c *packetConn) pushOwned(b []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(b) == 0 || len(b) > largePacketSize || len(c.in) == cap(c.in) || c.queued+len(b) > maxQueuedPacketBytes {
		return false
	}
	select {
	case <-c.ctx.Done():
		return false
	default:
	}
	packet := ownedPacketBuffers.Get().(*packetBuffer)
	packet.data = b
	select {
	case c.in <- packet:
		c.queued += len(b)
		return true
	default:
		packet.data = nil
		ownedPacketBuffers.Put(packet)
		return false
	}
}

// pushWait queues a copy of b, waiting for room while the queue is full. It
// returns false once the link is closed or if the size is invalid. Only the
// single reader of a direct data channel may use it: unread messages stay in the
// SCTP receive window, which slows the sender down. The wait is short, because
// stream windows let the multiplexer above always take what arrives.
func (c *packetConn) pushWait(b []byte) bool {
	if len(b) == 0 || len(b) > largePacketSize {
		return false
	}
	for !c.push(b) {
		select {
		case <-c.room:
		case <-c.ctx.Done():
			return false
		}
	}
	return true
}

func (c *packetConn) push(b []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(b) == 0 || len(b) > largePacketSize || len(c.in) == cap(c.in) || c.queued+len(b) > maxQueuedPacketBytes {
		return false
	}
	select {
	case <-c.ctx.Done():
		return false
	default:
	}
	bucket := 0
	if len(b) > 1024 {
		bucket = 1
	}
	if len(b) > 4096 {
		bucket = 2
	}
	if len(b) > legacyPacketSize {
		bucket = 3
	}
	packet := packetBuffers[bucket].Get().(*packetBuffer)
	packet.data = packet.data[:len(b)]
	copy(packet.data, b)
	select {
	case c.in <- packet:
		c.queued += len(b)
		return true
	default:
		releasePacket(packet)
		return false
	}
}

func (c *packetConn) Read(b []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if len(b) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	expired := !c.readDeadline.IsZero() && !time.Now().Before(c.readDeadline)
	c.mu.Unlock()
	if expired {
		return 0, os.ErrDeadlineExceeded
	}
	for len(c.buffer) == 0 {
		c.mu.Lock()
		deadline, changed := c.readDeadline, c.changed
		c.mu.Unlock()
		var timer *time.Timer
		var timeout <-chan time.Time
		if !deadline.IsZero() {
			timer = time.NewTimer(time.Until(deadline))
			timeout = timer.C
		}
		select {
		case c.current = <-c.in:
			c.buffer = c.current.data
			c.mu.Lock()
			c.queued -= len(c.buffer)
			c.mu.Unlock()
			select {
			case c.room <- struct{}{}:
			default:
			}
			if c.onConsume != nil {
				c.onConsume(len(c.buffer))
			}
		case <-c.ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return 0, io.EOF
		case <-timeout:
			return 0, os.ErrDeadlineExceeded
		case <-changed:
		}
		if timer != nil {
			timer.Stop()
		}
	}
	n := copy(b, c.buffer)
	c.buffer = c.buffer[n:]
	if len(c.buffer) == 0 {
		releasePacket(c.current)
		c.current = nil
	}
	return n, nil
}

func (c *packetConn) Write(b []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.holding {
		c.held = append(c.held, b...)
		return len(b), nil
	}
	return c.writeLocked(b)
}

// holdWrites collects TLS records written for one multiplexer frame. The
// matching releaseWrites sends them as full packets instead of one message per
// record. Each hold must be followed by releaseWrites from the same caller.
func (c *packetConn) holdWrites() {
	c.writeMu.Lock()
	c.holding = true
	c.writeMu.Unlock()
}

func (c *packetConn) releaseWrites() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.holding = false
	if len(c.held) == 0 {
		return nil
	}
	_, err := c.writeLocked(c.held)
	if cap(c.held) > 1<<20 {
		c.held = nil
	} else {
		c.held = c.held[:0]
	}
	return err
}

func (c *packetConn) writeLocked(b []byte) (int, error) {
	c.mu.Lock()
	if !c.writeDeadline.IsZero() && !time.Now().Before(c.writeDeadline) {
		c.mu.Unlock()
		return 0, os.ErrDeadlineExceeded
	}
	if c.writeCtx == nil || c.writeCtx.Err() != nil {
		c.writeCtx, c.writeCancel = context.WithCancel(c.ctx)
	}
	ctx := c.writeCtx
	c.writing = true
	c.armWriteTimerLocked()
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.writing = false
		if c.writeTimer != nil {
			c.writeTimer.Stop()
			c.writeTimer = nil
		}
		c.mu.Unlock()
	}()
	written := 0
	for len(b) > 0 {
		if err := ctx.Err(); err != nil {
			return written, c.writeError(err)
		}
		n := min(len(b), c.packetSize)
		if err := c.send(ctx, b[:n]); err != nil {
			return written, c.writeError(err)
		}
		written += n
		b = b[n:]
	}
	return written, nil
}

func (c *packetConn) Close() error {
	c.once.Do(func() {
		c.cancel()
		c.readMu.Lock()
		c.mu.Lock()
		releasePacket(c.current)
		c.current = nil
		c.buffer = nil
		for len(c.in) != 0 {
			releasePacket(<-c.in)
		}
		c.queued = 0
		c.mu.Unlock()
		c.readMu.Unlock()
		if c.onClose != nil {
			c.onClose()
		}
	})
	return nil
}

type address string

func (a address) Network() string          { return "control" }
func (a address) String() string           { return string(a) }
func (c *packetConn) LocalAddr() net.Addr  { return address("local") }
func (c *packetConn) RemoteAddr() net.Addr { return address("peer") }
func (c *packetConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readDeadline, c.writeDeadline = t, t
	c.armWriteTimerLocked()
	close(c.changed)
	c.changed = make(chan struct{})
	return nil
}
func (c *packetConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readDeadline = t
	close(c.changed)
	c.changed = make(chan struct{})
	return nil
}
func (c *packetConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeDeadline = t
	c.armWriteTimerLocked()
	return nil
}

func (c *packetConn) armWriteTimerLocked() {
	if c.writeTimer != nil {
		c.writeTimer.Stop()
		c.writeTimer = nil
	}
	if !c.writing || c.writeDeadline.IsZero() {
		return
	}
	if !time.Now().Before(c.writeDeadline) {
		c.writeCancel()
		return
	}
	c.writeTimer = time.AfterFunc(time.Until(c.writeDeadline), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.writing && !c.writeDeadline.IsZero() && !time.Now().Before(c.writeDeadline) {
			c.writeCancel()
		}
	})
}

func (c *packetConn) writeError(err error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() == nil && !c.writeDeadline.IsZero() && !time.Now().Before(c.writeDeadline) {
		return os.ErrDeadlineExceeded
	}
	return err
}
