package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// muxPair returns both ends of one stream between two multiplexers. Yamux pools
// timers globally, so these tests cannot use synctest.
func muxPair(t *testing.T, closeTimeout time.Duration, wrap func(net.Conn) net.Conn) (opened, accepted net.Conn) {
	t.Helper()
	config := func(lane Lane) *yamux.Config {
		cfg := muxConfig(lane)
		if closeTimeout != 0 {
			cfg.StreamCloseTimeout = closeTimeout
		}
		return cfg
	}
	left, right := net.Pipe()
	client, err := yamux.Client(left, config(InteractiveLane))
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(wrap(right), config(IncomingLane))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	if opened, err = client.Open(); err != nil {
		t.Fatal(err)
	}
	if accepted, err = server.Accept(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	if err := errors.Join(opened.SetDeadline(deadline), accepted.SetDeadline(deadline)); err != nil {
		t.Fatal(err)
	}
	return opened, accepted
}

func unwrapped(conn net.Conn) net.Conn { return conn }

// A client that half-closes and then reads slowly must still get the whole
// response. Before Settle, the worker's close timeout discarded the rest.
func TestBridgeWaitsForSlowHalfClosedReader(t *testing.T) {
	const closeTimeout = 50 * time.Millisecond
	stream, workerStream := muxPair(t, closeTimeout, unwrapped)
	client := NewDuplexConn(stream)
	socket, application := tcpPair(t)
	response := bytes.Repeat([]byte("0123456789abcdef"), 32<<10) // Fits the stream window.
	go func() {
		_, _ = io.ReadAll(application)
		_, _ = application.Write(response)
		_ = application.Close()
	}()
	bridged := make(chan struct{})
	go func() { defer close(bridged); Bridge(t.Context(), NewDuplexConn(workerStream), socket) }()
	if _, err := client.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bridged:
		t.Fatal("bridge ended before its peer received everything")
	case <-time.After(10 * closeTimeout):
	}
	data, err := io.ReadAll(client)
	if err != nil || !bytes.Equal(data, response) {
		t.Fatalf("got %d of %d bytes: %v", len(data), len(response), err)
	}
	_ = client.Close() // Older clients close without the final record.
	<-bridged
}

// Both sides settle at once without waiting for each other, even if neither
// connection buffers writes.
func TestDuplexSettle(t *testing.T) {
	left, right := net.Pipe()
	opened, accepted := muxPair(t, 0, unwrapped)
	for name, ends := range map[string][2]net.Conn{"unbuffered": {left, right}, "stream": {opened, accepted}} {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		var wg sync.WaitGroup
		for _, end := range ends {
			wg.Go(func() {
				conn := NewDuplexConn(end)
				var closing sync.WaitGroup
				closing.Go(func() {
					if err := conn.CloseWrite(); err != nil {
						t.Error(name, err)
					}
				})
				if _, err := io.ReadAll(conn); err != nil {
					t.Error(name, err)
				}
				closing.Wait()
				conn.Settle(ctx)
				_ = conn.Close()
			})
		}
		wg.Wait()
		if ctx.Err() != nil {
			t.Error(name, "settling waited for a timeout")
		}
		cancel()
	}
}

func TestDuplexSettleEndsWithContext(t *testing.T) {
	left, right := net.Pipe()
	defer func() { _ = left.Close(); _ = right.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	NewDuplexConn(left).Settle(ctx) // The peer never answers.
	if ctx.Err() == nil {
		t.Fatal("settling did not wait for the peer")
	}
}

// tcpPair returns a socket and the connection that an application holds.
func tcpPair(t *testing.T) (socket, application net.Conn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if application, err = net.Dial("tcp", l.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if socket, err = l.Accept(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.Close(); _ = application.Close() })
	_ = application.SetDeadline(time.Now().Add(10 * time.Second))
	return socket, application
}

// A tunnel that breaks must not look like a complete response.
func TestBridgeResetsIncompleteSocket(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		left, right := net.Pipe()
		remote := NewDuplexConn(right)
		socket, application := tcpPair(t)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); Bridge(ctx, socket, NewDuplexConn(left)) }()
		if _, err := remote.Write([]byte("partial")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(application, make([]byte, 7)); err != nil {
			t.Fatal(err)
		}
		if cancelled {
			cancel()
		} else {
			_ = remote.Close() // No EOF record.
		}
		<-done
		cancel()
		if n, err := application.Read(make([]byte, 1)); err == nil || errors.Is(err, io.EOF) {
			t.Errorf("cancelled=%v: a broken tunnel read as the regular end: %d, %v", cancelled, n, err)
		}
	}
}

// A socket that got everything still ends regularly when the other direction
// fails, for example because a server answers without reading the whole request.
func TestBridgeKeepsCompleteDirectionOnError(t *testing.T) {
	left, right := net.Pipe()
	remote := NewDuplexConn(right)
	socket, application := tcpPair(t)
	done := make(chan struct{})
	go func() { defer close(done); Bridge(t.Context(), socket, NewDuplexConn(left)) }()
	if _, err := remote.Write([]byte("complete")); err != nil {
		t.Fatal(err)
	}
	if err := remote.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(application)
	if err != nil || string(data) != "complete" {
		t.Fatal(string(data), err)
	}
	_ = remote.Close()
	if _, err := application.Write([]byte("unwanted")); err != nil {
		t.Fatal(err)
	}
	<-done
	if _, err := application.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatal("a complete direction was reset", err)
	}
}

// stallConn delivers everything written during a stall at once, as SCTP does
// when it finally recovers a lost packet.
type stallConn struct {
	net.Conn
	mu    sync.Mutex
	stall bool
	held  []byte
}

func (s *stallConn) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stall {
		s.held = append(s.held, b...)
		return len(b), nil
	}
	return s.Conn.Write(b)
}

func (s *stallConn) set(stall bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stall = stall
	if !stall {
		_, _ = s.Conn.Write(s.held)
		s.held = nil
	}
}

// A finished operation's reply must survive a stall that the path recovers from,
// or the caller cannot tell whether the operation ran. ICE keeps a silent path
// for about eight seconds.
func TestReplySurvivesPathStall(t *testing.T) {
	t.Parallel()
	var path *stallConn
	opened, accepted := muxPair(t, 0, func(conn net.Conn) net.Conn { path = &stallConn{Conn: conn}; return path })
	if _, err := opened.Write([]byte("work")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(accepted, make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	path.set(true)
	if _, err := accepted.Write([]byte("published")); err != nil {
		t.Fatal(err)
	}
	abortStream(accepted)
	time.Sleep(8 * time.Second)
	path.set(false)
	time.Sleep(100 * time.Millisecond) // The caller reads after everything arrived.
	reply := make([]byte, 9)
	if _, err := io.ReadFull(opened, reply); err != nil || string(reply) != "published" {
		t.Fatalf("reply %q: %v", reply, err)
	}
}
