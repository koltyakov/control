package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
)

// relayFleet runs a gateway with relay-only peers. A slow peer receives at the
// given rate, as over a narrow downlink.
type relayFleet struct {
	t       *testing.T
	gateway *gateway.Gateway
	server  *httptest.Server
}

const relayFleetToken = "relay-window-test-token-1234567890"

func newRelayFleet(t *testing.T, wrap func(http.Handler) http.Handler) *relayFleet {
	t.Helper()
	g, err := gateway.New(t.TempDir(), relayFleetToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	handler := g.Handler()
	if wrap != nil {
		handler = wrap(handler)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &relayFleet{t: t, gateway: g, server: server}
}

func (f *relayFleet) peer(name string, bitsPerSecond int, handler func(string, net.Conn)) *Peer {
	f.t.Helper()
	id, err := identity.Generate()
	if err != nil {
		f.t.Fatal(err)
	}
	url := f.server.URL
	if bitsPerSecond > 0 {
		url = "http://" + slowDownlink(f.t, f.server.Listener.Addr().String(), bitsPerSecond)
	}
	p := New(Config{Gateway: url, Token: relayFleetToken, Identity: id, RelayOnly: true, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}}, handler)
	p.networkSnapshot = func() (string, error) { return "unchanged", nil }
	if err := p.Start(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = p.Close() })
	return p
}

// slowDownlink forwards TCP and limits what the connecting side receives.
func slowDownlink(t *testing.T, target string, bitsPerSecond int) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			down, err := listener.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				_ = down.Close()
				continue
			}
			go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
			go func() {
				defer func() { _ = down.Close() }()
				b := make([]byte, 64<<10)
				next := time.Now()
				for {
					n, err := up.Read(b)
					if err != nil {
						return
					}
					if now := time.Now(); next.Before(now) {
						next = now
					}
					next = next.Add(time.Duration(n) * 8 * time.Second / time.Duration(bitsPerSecond))
					time.Sleep(time.Until(next))
					if _, err := down.Write(b[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	return listener.Addr().String()
}

// sendForever writes until the stream closes.
func sendForever(_ string, conn net.Conn) {
	b := make([]byte, 32<<10)
	for {
		if _, err := conn.Write(b); err != nil {
			return
		}
	}
}

// download reads each stream until the deadline and fails if one ends early.
func download(t *testing.T, client *Peer, targets []string, lane Lane, period time.Duration) {
	t.Helper()
	deadline := time.Now().Add(period)
	results := make(chan error, len(targets))
	for _, target := range targets {
		conn, err := client.OpenLane(t.Context(), target, lane)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		go func() {
			if _, err := conn.Write([]byte{1}); err != nil {
				results <- err
				return
			}
			_ = conn.SetReadDeadline(deadline)
			n, err := io.Copy(io.Discard, conn)
			var timeout net.Error
			if errors.As(err, &timeout) && timeout.Timeout() && n > 0 {
				err = nil
			} else {
				err = fmt.Errorf("%s stream ended after %d bytes: %v", target, n, err)
			}
			results <- err
		}()
	}
	for range targets {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

// Concurrent downloads used to fill the gateway queue of a slower receiver,
// which closed the relay session and every stream on it.
func TestConcurrentRelayDownloadsFitTheGatewayQueue(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		targets []string
	}{
		{"one worker", []string{"a", "a", "a", "a"}},
		{"several workers", []string{"a", "b", "c", "a", "b", "c"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fleet := newRelayFleet(t, nil)
			workers := map[string]*Peer{}
			for _, name := range test.targets {
				if workers[name] == nil {
					workers[name] = fleet.peer(name, 0, sendForever)
				}
			}
			client := fleet.peer("client", 60_000_000, nil)
			download(t, client, test.targets, BulkLane, 4*time.Second)
			stats := client.Stats()
			if len(stats.SessionCloses) != 0 || stats.LinkOverflows != 0 || stats.GatewayReconnects != 0 {
				t.Errorf("relay sessions did not survive: %+v", stats)
			}
		})
	}
}

// A gateway that does not advertise relay windows disconnects a peer that
// sends an unknown packet kind, so peers must not announce them there.
func TestRelayWindowsNeedGatewaySupport(t *testing.T) {
	t.Parallel()
	fleet := newRelayFleet(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/auth" {
				next.ServeHTTP(w, r)
				return
			}
			recorder := httptest.NewRecorder()
			next.ServeHTTP(recorder, r)
			var scope map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &scope); err != nil || scope["relayWindow"] != true {
				t.Errorf("gateway does not advertise relay windows: %v %v", scope["relayWindow"], err)
			}
			delete(scope, "relayWindow")
			w.WriteHeader(recorder.Code)
			_ = json.NewEncoder(w).Encode(scope)
		})
	})
	worker := fleet.peer("worker", 0, sendForever)
	client := fleet.peer("client", 0, nil)
	download(t, client, []string{"worker"}, BulkLane, time.Second)
	for _, p := range []*Peer{worker, client} {
		p.mu.Lock()
		for _, l := range p.links {
			l.flow.mu.Lock()
			if l.flow.limited || l.flow.announced != (relayAmount{}) {
				t.Errorf("link used relay windows without gateway support")
			}
			l.flow.mu.Unlock()
		}
		p.mu.Unlock()
	}
}

func TestRelayFlowBlocksAtTheLatestLimit(t *testing.T) {
	flow := newRelayFlow(nil, nil)
	limit := func(bytes, packets byte) []byte {
		return []byte{0, 0, 0, 0, 0, 0, 0, bytes, 0, 0, 0, 0, 0, 0, 0, packets}
	}
	blocked := func(n int) bool {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		return flow.acquire(ctx, n) != nil
	}
	if blocked(1 << 20) {
		t.Fatal("a sender without a limit was blocked")
	}
	flow = newRelayFlow(nil, nil)
	flow.allow([]byte("malformed"))
	if flow.limited {
		t.Fatal("a malformed limit was applied")
	}
	flow.allow(limit(100, 2))
	if blocked(60) || !blocked(41) || blocked(40) {
		t.Fatal("the byte limit was not exact")
	}
	flow.allow(limit(200, 2))
	if !blocked(1) {
		t.Fatal("the packet limit was ignored")
	}
	// The receiver may take back what the sender has not used.
	flow.allow(limit(200, 9))
	flow.allow(limit(100, 9))
	if !blocked(1) {
		t.Fatal("a reduced limit was ignored")
	}
	released := make(chan error, 1)
	go func() { released <- flow.acquire(t.Context(), 10) }()
	flow.allow(limit(110, 9))
	if err := <-released; err != nil {
		t.Fatal(err)
	}
}

// Links of one receiver share one gateway queue, whichever order they consume in.
func TestRelaySharesStayWithinTheBudget(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		var shares relayShares
		type sender struct {
			flow        *relayFlow
			outstanding uint64 // Allowed and not yet consumed.
		}
		senders := make([]*sender, 1+random.IntN(6))
		for i := range senders {
			lane := []Lane{BulkLane, ControlLane, InteractiveLane, IncomingLane}[random.IntN(4)]
			full, _ := relayWindows(lane)
			senders[i] = &sender{flow: &relayFlow{full: full}}
		}
		for range 300 {
			s := senders[random.IntN(len(senders))]
			consumed := uint64(0)
			if s.outstanding > 0 {
				consumed = random.Uint64N(s.outstanding + 1)
			}
			window := shares.claim(s.flow, relayAmount{bytes: consumed, packets: consumed >> 16})
			// The limit moves to the consumed position plus the window, but
			// data sent under the previous limit is still on its way.
			s.outstanding = max(s.outstanding-consumed, window.bytes)
			var total uint64
			for _, s := range senders {
				total += s.outstanding
			}
			if limit := relayBudget.bytes + uint64(len(senders))*relayMinimum.bytes; total > limit {
				t.Fatalf("%d senders may have %d bytes outstanding, more than %d", len(senders), total, limit)
			}
			if window.bytes < relayMinimum.bytes || window.packets < relayMinimum.packets {
				t.Fatalf("window %+v does not let a link progress", window)
			}
		}
		for _, s := range senders {
			shares.release(s.flow)
		}
		full, _ := relayWindows(BulkLane)
		if window := shares.claim(&relayFlow{full: full}, relayAmount{}); window != full {
			t.Fatalf("a link alone gets %+v, want %+v", window, full)
		}
	}
}

// Pings and stream opens wait behind queued data. The timeouts must outlast a
// full queue at the slowest supported rate, or a slow transfer ends itself.
func TestMultiplexerTimeoutsCoverAFullQueue(t *testing.T) {
	const slowest = 600_000 / 8 // Bytes per second.
	for _, lane := range []Lane{BulkLane, InteractiveLane, IncomingLane} {
		full, _ := relayWindows(lane)
		drain := time.Duration(max(full.bytes, channelBufferedMax)) * time.Second / slowest
		cfg := muxConfig(lane)
		if cfg.ConnectionWriteTimeout < drain-3*time.Second || cfg.StreamOpenTimeout < drain-3*time.Second {
			t.Errorf("%s lane times out after %v and %v, but a full queue drains in %v", lane, cfg.ConnectionWriteTimeout, cfg.StreamOpenTimeout, drain)
		}
	}
	if cfg := muxConfig(ControlLane); cfg.ConnectionWriteTimeout > 10*time.Second {
		t.Errorf("control lane detects a dead path only after %v", cfg.ConnectionWriteTimeout)
	}
}

func TestStreamErrorsNameTheCloseCause(t *testing.T) {
	t.Parallel()
	fleet := newRelayFleet(t, nil)
	served := make(chan net.Conn, 1)
	worker := fleet.peer("worker", 0, func(_ string, conn net.Conn) {
		served <- conn
		_, _ = io.Copy(io.Discard, conn)
	})
	client := fleet.peer("client", 0, nil)
	open := func() net.Conn {
		t.Helper()
		conn, err := client.OpenLane(t.Context(), "worker", ControlLane)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if _, err := conn.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	links := func(p *Peer) (connections []*packetConn) {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, l := range p.links {
			connections = append(connections, l.conn)
		}
		return connections
	}
	read := func(conn net.Conn) error {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, err := conn.Read(make([]byte, 1))
		return err
	}

	// The worker's receive queue overflows; its close packet tells the client.
	conn := open()
	remote := <-served
	for _, c := range links(worker) {
		c.fail(closeReceiveQueueFull)
	}
	for _, conn := range []net.Conn{conn, remote} {
		err := read(conn)
		if err == nil || !strings.Contains(err.Error(), closeReceiveQueueFull) || !errors.Is(err, io.ErrUnexpectedEOF) || !RetryableDelivery(err) {
			t.Fatalf("lost session reported as %v", err)
		}
	}

	// A path that dies under the client is named on the client only.
	conn = open()
	<-served
	client.mu.Lock()
	ws := client.ws
	client.mu.Unlock()
	_ = ws.CloseNow()
	if err := read(conn); err == nil || !strings.Contains(err.Error(), closeGatewayLost) || !RetryableDelivery(err) {
		t.Fatalf("lost gateway reported as %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		closes := client.Stats().SessionCloses
		if closes[closeReceiveQueueFull] == 1 && closes[closeGatewayLost] == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session closes were not counted: %v", closes)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A worker that finishes a reply and then exits must not turn the end of that
// reply into an error.
func TestRemoteCloseKeepsEndOfStream(t *testing.T) {
	for _, cause := range []string{closeRemote, closePeerOffline} {
		conn := newConn(t.Context(), func(context.Context, []byte) error { return nil }, nil)
		a, b := net.Pipe()
		mux, err := yamux.Client(a, muxConfig(ControlLane))
		if err != nil {
			t.Fatal(err)
		}
		_ = b.Close()
		conn.fail(cause)
		<-mux.CloseChan()
		s := &peerSession{mux: mux, link: &link{conn: conn}}
		if err := s.streamError(io.EOF); err != io.EOF {
			t.Errorf("%s turned the end of a stream into %v", cause, err)
		}
	}
}

func TestRemoteCloseCauses(t *testing.T) {
	for payload, want := range map[string]string{
		"":                 closeRemote,
		"unknown reason":   closeRemote,
		"relay queue full": closeRelayQueueFull,
		"peer offline":     closePeerOffline,
		"gateway relay maintenance or session limit": closeRelayRefused,
		closeKeepalive:      closeKeepalive,
		closeNetworkChanged: closeRemote, // Never reported by a peer.
	} {
		if got := remoteCloseCause([]byte(payload)); got != want {
			t.Errorf("%q classified as %q, want %q", payload, got, want)
		}
	}
	p := New(Config{}, nil)
	l := &link{id: "s", remote: "r", mode: "relay", conn: newConn(t.Context(), nil, nil)}
	p.links["s"] = l
	p.receive(&protocol.Packet{Kind: "close", From: "r", Session: "s", Data: []byte("relay queue full")})
	<-l.conn.ctx.Done()
	if got := l.conn.closeCause(); got != closeRelayQueueFull {
		t.Fatalf("close packet recorded %q", got)
	}
}
