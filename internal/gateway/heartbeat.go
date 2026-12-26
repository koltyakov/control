package gateway

import (
	"context"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
	"google.golang.org/protobuf/proto"
)

const (
	gatewayHeartbeatInterval = 5 * time.Second
	gatewayHeartbeatTimeout  = 10 * time.Second
	// gatewayProbeTimeout bounds an early check requested by a reconnecting
	// identity. A healthy connection answers well within it.
	gatewayProbeTimeout = 3 * time.Second
	// gatewayWriteTimeout bounds a socket write to an endpoint that is silent.
	gatewayWriteTimeout = 10 * time.Second
	// gatewayWriteMaximum bounds one that packets extend, for an endpoint that
	// sends but never reads. Peer sessions give up on a path as slow as that.
	gatewayWriteMaximum = time.Minute
)

var heartbeatEpoch = time.Now()

// markReceived records a packet from the endpoint, other than a heartbeat echo.
func (c *connection) markReceived() { c.received.Store(int64(time.Since(heartbeatEpoch))) }

func (c *connection) sinceReceived() time.Duration {
	return time.Since(heartbeatEpoch) - time.Duration(c.received.Load())
}

// echoed delivers a heartbeat echo and reports whether it answers the
// outstanding challenge.
func (c *connection) echoed(nonce string) bool {
	select {
	case c.pong <- nonce:
	default:
	}
	want := c.challenge.Load()
	return want != nil && *want == nonce && c.challenge.CompareAndSwap(want, nil)
}

// socketWrite is the write in progress. The writer cannot judge liveness while
// it waits for a full socket, so its timer and reconnect requests do.
type socketWrite struct {
	mu      sync.Mutex
	timer   *time.Timer
	cancel  context.CancelFunc // Nil between writes.
	started time.Time
	// strict is the deadline of a check for a reconnecting identity, which only
	// the echo answers. It is zero for an ordinary check. The writer sets it.
	strict time.Time
}

func (w *socketWrite) setStrict(deadline time.Time) {
	w.mu.Lock()
	w.strict = deadline
	w.mu.Unlock()
}

// beginWrite returns the context for one write and a function to call after it.
func (c *connection) beginWrite(ctx context.Context) (context.Context, func()) {
	write, cancel := context.WithCancel(ctx)
	w := &c.writing
	w.mu.Lock()
	w.cancel, w.started = cancel, time.Now()
	if w.timer == nil {
		w.timer = time.AfterFunc(gatewayWriteTimeout, c.judgeWrite)
	}
	w.mu.Unlock()
	c.judgeWrite()
	return write, func() {
		w.mu.Lock()
		w.cancel = nil
		w.timer.Stop()
		w.mu.Unlock()
		cancel()
	}
}

// judgeWrite ends the write in progress, and with it the connection, once its
// deadline has passed. A slow endpoint can take long to make room in the
// socket, so packets from it extend the deadline as they do for a heartbeat.
// They do not once an identity waits to reconnect. The write then has as long
// as the check that it holds up, so a busy live connection survives.
func (c *connection) judgeWrite() {
	w := &c.writing
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel == nil {
		return
	}
	now := time.Now()
	left := max(gatewayWriteTimeout-now.Sub(w.started), gatewayWriteTimeout-c.sinceReceived())
	left = min(left, gatewayWriteMaximum-now.Sub(w.started))
	if len(c.probe) != 0 {
		left = min(left, gatewayProbeTimeout-now.Sub(w.started))
	}
	if !w.strict.IsZero() && c.challenge.Load() != nil {
		left = min(left, w.strict.Sub(now))
	}
	if left <= 0 {
		w.cancel()
		return
	}
	w.timer.Reset(left)
}

// WebSocket proxies can answer transport-level pings without reaching a node.
// Application challenges must reach its packet reader. Waiting for their echo
// must not pause relay traffic on this socket.
func (c *connection) writePackets(ctx context.Context) {
	interval := 20 * time.Second
	if c.heartbeat {
		interval = gatewayHeartbeatInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	timer := time.NewTimer(gatewayHeartbeatTimeout)
	timer.Stop()
	defer timer.Stop()
	var deadline <-chan time.Time
	var pending string
	var timerDeadline time.Time
	priorityBurst := 0
	var relayReady <-chan struct{}
	if c.relay != nil {
		relayReady = c.relay.ready
	}
	// An echo the read loop already delivered proves liveness even when the
	// deadline is due, so consume it before judging the deadline.
	answered := func(pong string) {
		if pending != "" && pong == pending {
			timer.Stop()
			deadline, pending = nil, ""
			c.writing.setStrict(time.Time{})
		}
	}
	drainPongs := func() {
		for {
			select {
			case pong := <-c.pong:
				answered(pong)
			default:
				return
			}
		}
	}
	arm := func(timeout time.Duration) {
		timer.Reset(timeout)
		timerDeadline = time.Now().Add(timeout)
		deadline = timer.C
	}
	// The challenge waits behind data already on its way to a slow endpoint,
	// and the echo behind data the endpoint sends. When a path slows sharply,
	// that can outlast the timeout although packets still arrive, so an
	// ordinary check fails only after the endpoint was silent for that long.
	expired := func() bool {
		if drainPongs(); pending == "" {
			return false
		}
		left := gatewayHeartbeatTimeout - c.sinceReceived()
		if !c.writing.strict.IsZero() || left <= 0 {
			return true
		}
		arm(left)
		return false
	}
	// checkReconnect starts the check that a reconnecting identity waits for. An
	// outstanding challenge also proves liveness; only shorten its wait.
	checkReconnect := func() bool {
		drainPongs() // An echo from before the request proves nothing about now.
		until := time.Now().Add(gatewayProbeTimeout)
		if pending != "" && timerDeadline.Before(until) {
			until = timerDeadline
		}
		c.writing.setStrict(until)
		if pending == "" && !c.checkLiveness(ctx, &pending, gatewayProbeTimeout) {
			return false
		}
		if pending != "" {
			arm(time.Until(until))
		}
		return true
	}
	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case <-c.probe: // Before more data, which could hold it up.
			if !checkReconnect() {
				return
			}
		default:
		}
		// Liveness must not starve behind a continuous signaling backlog.
		if pending != "" && !timerDeadline.IsZero() && !time.Now().Before(timerDeadline) && expired() {
			return
		}
		// Ready signaling always writes before further bulk relay data.
		if priorityBurst < 8 {
			select {
			case packet := <-c.out:
				if err := c.writeQueuedPacket(ctx, packet); err != nil {
					return
				}
				priorityBurst++
				continue
			default:
			}
		}
		priorityBurst = 0
		select {
		case <-ctx.Done():
			return
		case <-deadline:
			if expired() {
				return
			}
		case pong := <-c.pong:
			answered(pong)
		case packet := <-c.out:
			if err := c.writeQueuedPacket(ctx, packet); err != nil {
				return
			}
		case packet := <-c.outData:
			if err := c.writeQueuedPacket(ctx, packet); err != nil {
				return
			}
		case <-relayReady:
			packet := c.relay.pop()
			if packet == nil {
				continue
			}
			if err := c.writeQueuedPacket(ctx, packet); err != nil {
				return
			}
		case <-ticker.C:
			if pending != "" {
				continue
			}
			c.writing.setStrict(time.Time{})
			if !c.checkLiveness(ctx, &pending, gatewayHeartbeatTimeout) {
				return
			}
			if pending != "" {
				arm(gatewayHeartbeatTimeout)
			}
		case <-c.probe:
			if !checkReconnect() {
				return
			}
		}
	}
}

// checkLiveness sends an application challenge and records it in pending; the
// read loop delivers its echo through pong. Older nodes without application
// heartbeats get a synchronous WebSocket ping and leave pending empty. It
// returns false when the write or ping fails.
func (c *connection) checkLiveness(ctx context.Context, pending *string, timeout time.Duration) bool {
	if !c.heartbeat {
		ping, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.ws.Ping(ping) == nil
	}
	nonce := identity.NewID()
	*pending = nonce
	c.challenge.Store(&nonce)
	return c.writePacket(ctx, &protocol.Packet{Kind: "gateway.ping", From: update.GatewaySender, Session: nonce}) == nil
}

// maxRetainedWriteBytes matches wsio's ordinary relay packet storage.
const maxRetainedWriteBytes = 128 << 10

// writePacket reuses ordinary marshal storage. Write completes synchronously,
// so oversized storage is released here instead of waiting for the next packet.
func (c *connection) writePacket(ctx context.Context, packet *protocol.Packet) error {
	data, err := proto.MarshalOptions{}.MarshalAppend(c.writeBuffer[:0], packet)
	if err != nil {
		return err
	}
	write, done := c.beginWrite(ctx)
	defer done()
	err = c.ws.Write(write, websocket.MessageBinary, data)
	if cap(data) <= maxRetainedWriteBytes {
		c.writeBuffer = data
	} else {
		c.writeBuffer = nil
	}
	return err
}
