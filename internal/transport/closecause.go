package transport

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"time"
)

// Close causes name why a peer session ended while it was still wanted. They
// are fixed words: a close packet carries one to the other side, and stats
// count by it. A session that its owner closes normally has no cause.
const (
	closeRelayQueueFull   = "relay-queue-full"
	closeReceiveQueueFull = "receive-queue-full"
	closeRelayRefused     = "relay-refused"
	closePeerOffline      = "peer-offline"
	closeRemote           = "remote-closed"
	closeGatewayLost      = "gateway-lost"
	closeNetworkChanged   = "network-changed"
	closeICELost          = "ice-disconnected"
	closeKeepalive        = "keepalive-timeout"
	closeOpenTimeout      = "stream-open-timeout"
)

// sharedCloseCauses are the causes one side detects and reports to the other.
var sharedCloseCauses = []string{closeReceiveQueueFull, closeKeepalive, closeOpenTimeout}

// remoteCloseCause classifies the payload of a received close packet. The
// gateway explains its own closes in prose, and peers report shared causes.
// Anything else, including an older peer's empty payload, is a plain close.
func remoteCloseCause(data []byte) string {
	switch text := string(data); {
	case text == "relay queue full":
		return closeRelayQueueFull
	case text == "peer offline":
		return closePeerOffline
	case text == "gateway relay maintenance or session limit":
		return closeRelayRefused
	case slices.Contains(sharedCloseCauses, text):
		return text
	}
	return closeRemote
}

// sessionClosedError reports a stream that its peer session took down with it.
type sessionClosedError struct {
	cause string
	err   error
}

func (e *sessionClosedError) Error() string { return "peer session closed: " + e.cause }
func (e *sessionClosedError) Unwrap() error { return e.err }

// fail closes the connection and records why. The first cause wins, and a
// connection its owner already closed keeps none.
func (c *packetConn) fail(cause string) {
	c.mu.Lock()
	if c.cause == "" && c.ctx.Err() == nil {
		c.cause = cause
	}
	c.mu.Unlock()
	_ = c.Close()
}

// sharedCause is the payload of this side's close packet.
func (c *packetConn) sharedCause() []byte {
	if cause := c.closeCause(); slices.Contains(sharedCloseCauses, cause) {
		return []byte(cause)
	}
	return nil
}

func (c *packetConn) closeCause() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cause
}

// muxLog receives yamux's log lines, which are otherwise discarded. Yamux
// closes the connection itself when a keepalive or stream open times out, and
// reports the reason only here, before it closes.
type muxLog struct{ conn *packetConn }

func (l muxLog) Write(b []byte) (int, error) {
	switch {
	case bytes.Contains(b, []byte("keepalive failed")):
		l.conn.fail(closeKeepalive)
	case bytes.Contains(b, []byte("aborted stream open (")):
		l.conn.fail(closeOpenTimeout)
	}
	return len(b), nil
}

// streamError adds the session's close cause to an error from one of its streams.
// The multiplexer reports a lost session as EOF, which looks like a complete
// stream, so it becomes io.ErrUnexpectedEOF. EOF stays when the other side
// closed or left, because it may have finished the stream before that.
func (s *peerSession) streamError(err error) error {
	if err == nil || s == nil || s.link == nil || !s.mux.IsClosed() {
		return err
	}
	cause := s.link.conn.closeCause()
	if cause == "" {
		return err
	}
	if errors.Is(err, io.EOF) {
		if cause == closeRemote || cause == closePeerOffline {
			return err
		}
		err = io.ErrUnexpectedEOF
	}
	return &sessionClosedError{cause: cause, err: err}
}

func (s *sessionStream) Read(b []byte) (int, error) {
	n, err := s.Conn.Read(b)
	return n, s.session.streamError(err)
}

func (s *sessionStream) Write(b []byte) (int, error) {
	n, err := s.Conn.Write(b)
	return n, s.session.streamError(err)
}

// sessionEnded counts a session that closed under active streams, by cause.
// Peers come and go in normal operation, so only causes that point to load or
// a dead path are logged above debug level, and those at a limited rate.
func (p *Peer) sessionEnded(s *peerSession) {
	if s.link == nil {
		return
	}
	cause, streams := s.link.conn.closeCause(), s.mux.NumStreams()
	if cause == "" || streams == 0 {
		return
	}
	p.stats.closesMu.Lock()
	if p.stats.closes == nil {
		p.stats.closes = map[string]int64{}
	}
	p.stats.closes[cause]++
	logged := false
	switch cause {
	case closeRelayQueueFull, closeReceiveQueueFull, closeKeepalive, closeOpenTimeout:
		if now := time.Now(); now.Sub(p.stats.lastCloseLog) > 10*time.Second {
			p.stats.lastCloseLog, logged = now, true
		}
	}
	p.stats.closesMu.Unlock()
	log := p.log.Debug
	if logged {
		log = p.log.Warn
	}
	log("peer session closed with active streams", "peer", s.remote, "lane", s.lane, "mode", s.mode, "cause", cause, "streams", streams)
}
