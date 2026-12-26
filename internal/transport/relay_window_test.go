package transport

import (
	"bufio"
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
	"sync/atomic"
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
	return f.peerOver(name, bitsPerSecond, 0, handler)
}

// peerOver limits what the peer receives and sends, in bits per second.
func (f *relayFleet) peerOver(name string, down, up int, handler func(string, net.Conn)) *Peer {
	f.t.Helper()
	address := f.server.Listener.Addr().String()
	if down > 0 || up > 0 {
		address = slowPath(f.t, address, down, up)
	}
	return f.peerAt(name, address, handler)
}

// peerAt connects to the gateway through the given address.
func (f *relayFleet) peerAt(name, address string, handler func(string, net.Conn)) *Peer {
	f.t.Helper()
	id, err := identity.Generate()
	if err != nil {
		f.t.Fatal(err)
	}
	url := "http://" + address
	p := New(Config{Gateway: url, Token: relayFleetToken, Identity: id, RelayOnly: true, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}}, handler)
	p.networkSnapshot = func() (string, error) { return "unchanged", nil }
	if err := p.Start(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = p.Close() })
	return p
}

// slowPath forwards TCP and limits what the connecting side receives and sends.
// Zero does not limit.
func slowPath(t *testing.T, target string, downRate, upRate int) string {
	t.Helper()
	return pathTo(t, target, func(to, from net.Conn) { copyAt(to, from, downRate) }, func(to, from net.Conn) { copyAt(to, from, upRate) })
}

// pathTo forwards TCP with a copy function for each direction, named from the
// connecting side.
func pathTo(t *testing.T, target string, copyDown, copyUp func(to, from net.Conn)) string {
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
			go copyUp(up, down)
			go copyDown(down, up)
		}
	}()
	return listener.Addr().String()
}

func copyAt(to, from net.Conn, bitsPerSecond int) {
	defer func() { _ = to.Close() }()
	if bitsPerSecond == 0 {
		_, _ = io.Copy(to, from)
		return
	}
	b := make([]byte, 64<<10)
	next := time.Now()
	for {
		n, err := from.Read(b)
		if err != nil {
			return
		}
		if now := time.Now(); next.Before(now) {
			next = now
		}
		next = next.Add(time.Duration(n) * 8 * time.Second / time.Duration(bitsPerSecond))
		time.Sleep(time.Until(next))
		if _, err := to.Write(b[:n]); err != nil {
			return
		}
	}
}

// copyBuffered delivers at a rate that may change, but accepts data at once, as
// the buffers of a slow path do. Whatever is in flight then waits in the path.
func copyBuffered(to, from net.Conn, bitsPerSecond *atomic.Int64) {
	path := make(chan []byte, 4096)
	go func() {
		defer func() { _ = to.Close() }()
		next := time.Now()
		for b := range path {
			if now := time.Now(); next.Before(now) {
				next = now
			}
			next = next.Add(time.Duration(len(b)) * 8 * time.Second / time.Duration(bitsPerSecond.Load()))
			time.Sleep(time.Until(next))
			if _, err := to.Write(b); err != nil {
				_ = from.Close()
			}
		}
	}()
	defer close(path)
	for {
		b := make([]byte, 16<<10)
		n, err := from.Read(b)
		if err != nil {
			return
		}
		path <- b[:n]
	}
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

// The gateway drops a peer whose heartbeat answer takes longer than 10 seconds.
// The challenge waits behind data already on its way to a slow receiver, and
// the answer behind data from a slow sender.
func TestSlowRelayTransfersKeepTheHeartbeat(t *testing.T) {
	t.Parallel()
	const slow = 1_000_000
	for _, test := range []struct {
		name          string
		receive, send int // Bits per second.
		targets       []string
	}{
		{name: "slow receiver", receive: slow, targets: []string{"a"}},
		{name: "slow receiver of two", receive: slow, targets: []string{"a", "b"}},
		{name: "slow sender", send: slow, targets: []string{"a"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fleet := newRelayFleet(t, nil)
			peers := []*Peer{fleet.peer("client", test.receive, nil)}
			for _, name := range test.targets {
				peers = append(peers, fleet.peerOver(name, 0, test.send, sendForever))
			}
			// The first challenge is due after 5 seconds.
			download(t, peers[0], test.targets, BulkLane, 18*time.Second)
			for _, p := range peers {
				if stats := p.Stats(); len(stats.SessionCloses) != 0 || stats.GatewayReconnects != 0 {
					t.Errorf("%s lost its gateway or session: %+v", p.cfg.Node.Name, stats)
				}
			}
		})
	}
}

// When a path slows sharply, the heartbeat waits behind everything that was sent
// at the old rate. The gateway must not take that for a dead connection.
func TestRelayTransferSurvivesASuddenSlowdown(t *testing.T) {
	t.Parallel()
	const fast = 50_000_000
	for _, test := range []struct {
		slow   string
		sender bool
		rate   int64
	}{
		{"receiver", false, 2_000_000}, {"receiver", false, 1_000_000},
		{"sender", true, 2_000_000}, {"sender", true, 1_000_000},
	} {
		t.Run(fmt.Sprintf("%s to %d Mbps", test.slow, test.rate/1_000_000), func(t *testing.T) {
			t.Parallel()
			fleet := newRelayFleet(t, nil)
			var down, up atomic.Int64
			down.Store(fast)
			up.Store(fast)
			direct := fleet.server.Listener.Addr().String()
			changing := pathTo(t, direct, func(to, from net.Conn) { copyBuffered(to, from, &down) }, func(to, from net.Conn) { copyBuffered(to, from, &up) })
			clientPath, workerPath, rate := changing, direct, &down
			if test.sender {
				clientPath, workerPath, rate = direct, changing, &up
			}
			peers := []*Peer{fleet.peerAt("client", clientPath, nil), fleet.peerAt("worker", workerPath, sendForever)}
			time.AfterFunc(5*time.Second, func() { rate.Store(test.rate) })
			// The next challenge is due within 5 seconds, and used to fail 10 later.
			download(t, peers[0], []string{"worker"}, BulkLane, 28*time.Second)
			for _, p := range peers {
				if stats := p.Stats(); len(stats.SessionCloses) != 0 || stats.GatewayReconnects != 0 {
					t.Errorf("%s lost its gateway or session: %+v", p.cfg.Node.Name, stats)
				}
			}
		})
	}
}

// smallSendBuffer keeps the gateway's sockets from absorbing what the test needs
// to block. Linux would otherwise buffer up to 4 MiB.
type smallSendBuffer struct{ http.ResponseWriter }

func (w smallSendBuffer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffered, err := w.ResponseWriter.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.(*net.TCPConn).SetWriteBuffer(128 << 10)
	}
	return conn, buffered, err
}

// copyInSteps delivers at bitsPerSecond and makes room for more data only in
// large steps. Linux wakes a blocked writer like that: once a good part of its
// send buffer of up to 4 MiB has drained.
func copyInSteps(to, from net.Conn, bitsPerSecond *atomic.Int64) {
	defer func() { _ = to.Close() }()
	_ = from.(*net.TCPConn).SetReadBuffer(128 << 10)
	step := make([]byte, 2<<20)
	for {
		n, err := io.ReadAtLeast(from, step, 1)
		if err != nil {
			return
		}
		// Collect what is already waiting, up to a full step.
		_ = from.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		more, _ := io.ReadFull(from, step[n:])
		_ = from.SetReadDeadline(time.Time{})
		next := time.Now()
		for b := step[:n+more]; len(b) > 0; {
			part := b[:min(len(b), 16<<10)]
			b = b[len(part):]
			next = next.Add(time.Duration(len(part)) * 8 * time.Second / time.Duration(bitsPerSecond.Load()))
			time.Sleep(time.Until(next))
			if _, err := to.Write(part); err != nil {
				return
			}
		}
	}
}

// Several senders keep more data waiting for a receiver than one does, so the
// gateway's write to it can block for longer than 10 seconds.
func TestSeveralRelayTransfersSurviveASlowdown(t *testing.T) {
	t.Parallel()
	fleet := newRelayFleet(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(smallSendBuffer{w}, r) })
	})
	targets := []string{"a", "b", "c", "d"}
	peers := []*Peer{}
	for _, name := range targets {
		peers = append(peers, fleet.peer(name, 0, sendForever))
	}
	var rate atomic.Int64
	rate.Store(50_000_000)
	client := fleet.peerAt("client", pathTo(t, fleet.server.Listener.Addr().String(),
		func(to, from net.Conn) { copyInSteps(to, from, &rate) },
		func(to, from net.Conn) { copyAt(to, from, 0) }), nil)
	time.AfterFunc(3*time.Second, func() { rate.Store(1_000_000) })
	download(t, client, targets, BulkLane, 45*time.Second)
	for _, peer := range append(peers, client) {
		if stats := peer.Stats(); len(stats.SessionCloses) != 0 || stats.GatewayReconnects != 0 {
			t.Errorf("a connection was lost: %+v", stats)
		}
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
		now := time.Now()
		type sender struct {
			flow        *relayFlow
			outstanding uint64 // Allowed and not yet consumed.
		}
		senders := make([]*sender, 1+random.IntN(6))
		for i := range senders {
			lane := []Lane{BulkLane, ControlLane, InteractiveLane, IncomingLane}[random.IntN(4)]
			full, idle := relayWindows(lane)
			senders[i] = &sender{flow: &relayFlow{full: full, idle: idle}}
		}
		for range 300 {
			s := senders[random.IntN(len(senders))]
			consumed := uint64(0)
			if s.outstanding > 0 {
				consumed = random.Uint64N(s.outstanding + 1)
			}
			window := shares.claim(s.flow, relayAmount{bytes: consumed, packets: consumed >> 16}, now)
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
		full, idle := relayWindows(BulkLane)
		if window := shares.claim(&relayFlow{full: full, idle: idle}, relayAmount{bytes: full.bytes}, now); window != full {
			t.Fatalf("a link alone gets %+v, want %+v", window, full)
		}
	}
}

// drain simulates a sender that always uses its whole window. It returns the
// time after which the window first reached half of its maximum, and the most
// bytes that were ever outstanding in the second half of the run.
func drain(bytesPerSecond uint64, roundTrip, period time.Duration) (ramp time.Duration, outstanding uint64) {
	const step = time.Millisecond
	var shares relayShares
	full, idle := relayWindows(BulkLane)
	flow := &relayFlow{full: full, idle: idle}
	start := time.Now()
	sent, consumed, announced, window := idle.bytes, uint64(0), uint64(0), idle.bytes
	limits := []uint64{} // Announced limits still on their way to the sender.
	for at := time.Duration(0); at < period; at += step {
		// Data reaches the receiver at the path's rate, half a round trip late.
		consumed = min(sent, consumed+bytesPerSecond/uint64(time.Second/step))
		if used := consumed - announced; used >= window/8 {
			window = shares.claim(flow, relayAmount{bytes: used}, start.Add(at)).bytes
			announced = consumed
		}
		limits = append(limits, announced+window)
		if len(limits) > int(roundTrip/step) {
			sent, limits = max(sent, limits[0]), limits[1:]
		}
		if ramp == 0 && window >= full.bytes/2 {
			ramp = at
		}
		if at > period/2 {
			outstanding = max(outstanding, sent-consumed)
		}
	}
	return ramp, outstanding
}

func TestRelayWindowFollowsThePath(t *testing.T) {
	_, idle := relayWindows(BulkLane)
	for _, rate := range []uint64{75_000, 250_000, 1_000_000} { // 0.6, 2 and 8 Mbps.
		_, outstanding := drain(rate, 100*time.Millisecond, 20*time.Second)
		if delay := time.Duration(outstanding) * time.Second / time.Duration(rate); delay > 7200*time.Millisecond || outstanding > idle.bytes && delay > 3500*time.Millisecond {
			t.Errorf("at %d bytes per second a heartbeat waits %v behind %d bytes", rate, delay, outstanding)
		}
	}
	// A fast path must not pay for that: a few round trips open the window.
	for _, roundTrip := range []time.Duration{20 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond} {
		if ramp, _ := drain(100_000_000, roundTrip, 5*time.Second); ramp == 0 || ramp > 4*roundTrip {
			t.Errorf("with a round trip of %v the window took %v to open", roundTrip, ramp)
		}
	}
}

func TestRelayRecentForgetsOldBytes(t *testing.T) {
	var recent relayRecent
	start := time.Now()
	if got := recent.add(start, 100); got != 100 {
		t.Fatal(got)
	}
	if got := recent.add(start.Add(relayRecentPeriod/2), 10); got != 110 {
		t.Fatal("dropped bytes within the period", got)
	}
	if got := recent.add(start.Add(relayRecentPeriod+relayRecentPeriod/4), 1); got != 11 {
		t.Fatal("kept bytes beyond the period", got)
	}
	if got := recent.add(start.Add(time.Hour), 5); got != 5 {
		t.Fatal("kept bytes across a pause", got)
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
