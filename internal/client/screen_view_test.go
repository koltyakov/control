package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
	"github.com/koltyakov/control/internal/screen"
	"github.com/koltyakov/control/internal/transport/transporttest"
	"github.com/pion/webrtc/v4"
)

const screenStatusFile = "CONTROL_TEST_TAILREMOTE_STATUS"

// This test executable stands in for the TailRemote CLI. No test shares a
// screen or needs TailRemote.
func init() {
	if path := os.Getenv(screenStatusFile); path != "" && len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-test.") {
		status, _ := os.ReadFile(path)
		_, _ = os.Stdout.Write(status)
		os.Exit(0)
	}
}

// fakeTailRemote implements the parts of the Direct listener that Control uses:
// sign-in by code, session cookies, origin checks and WebRTC signaling.
type fakeTailRemote struct {
	t      *testing.T
	server *httptest.Server
	status string

	mu      sync.Mutex
	code    string
	session string
	signIns int
	offers  []string
	peers   []*webrtc.PeerConnection
}

func newFakeTailRemote(t *testing.T) *fakeTailRemote {
	f := &fakeTailRemote{t: t, status: t.TempDir() + "/status"}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		f.server.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, peer := range f.peers {
			_ = peer.Close()
		}
	})
	t.Setenv(screenStatusFile, f.status)
	f.rotate("first-code")
	return f
}

func (f *fakeTailRemote) port() int { return f.server.Listener.Addr().(*net.TCPAddr).Port }

// rotate changes the code and ends all sessions, as a restart would.
func (f *fakeTailRemote) rotate(code string) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.code, f.session = code, ""
	if err := os.WriteFile(f.status, fmt.Appendf(nil, "Status: Running\nDirect: http://192.0.2.7:%d/t/%s\n", f.port(), code), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeTailRemote) counts() (signIns int, offers []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.signIns, append([]string{}, f.offers...)
}

func (f *fakeTailRemote) serve(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); r.Host != fmt.Sprintf("127.0.0.1:%d", f.port()) || origin != "" && origin != "http://"+r.Host {
		http.Error(w, `{"error":"wrong origin"}`, http.StatusForbidden)
		return
	}
	body, _ := io.ReadAll(r.Body)
	if r.URL.Path == "/api/auth" {
		var q struct{ Method, Code string }
		_ = json.Unmarshal(body, &q)
		f.mu.Lock()
		defer f.mu.Unlock()
		if q.Method != "code" || q.Code != f.code {
			http.Error(w, `{"error":"wrong code"}`, http.StatusUnauthorized)
			return
		}
		f.signIns++
		f.session = fmt.Sprintf("session-%d", f.signIns)
		http.SetCookie(w, &http.Cookie{Name: screen.SessionCookie, Value: f.session, HttpOnly: true})
		_, _ = io.WriteString(w, `{"ok":true}`)
		return
	}
	f.mu.Lock()
	want := screen.SessionCookie + "=" + f.session
	authorized := f.session != "" && r.Header.Get("Cookie") == want
	f.mu.Unlock()
	if !authorized {
		http.Error(w, `{"error":"Authentication required."}`, http.StatusUnauthorized)
		return
	}
	// The listener must not have to trust the view with its session.
	http.SetCookie(w, &http.Cookie{Name: screen.SessionCookie, Value: "refreshed"})
	switch r.URL.Path {
	case "/":
		_, _ = io.WriteString(w, "live-screen-page")
	case "/api/upload":
		_, _ = fmt.Fprint(w, len(body))
	case "/api/offer":
		var q map[string]any
		_ = json.Unmarshal(body, &q)
		offer, _ := q["sdp"].(string)
		answer, err := f.answer(offer)
		if err != nil || q["displayID"] != "main" {
			http.Error(w, `{"error":"bad offer"}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write(model.JSON(map[string]string{"sessionID": "one", "sdp": answer}))
	case "/api/forwarded":
		_, _ = io.WriteString(w, r.Header.Get("Forwarded"))
	default:
		http.NotFound(w, r)
	}
}

// answer starts a host session that echoes a data channel.
func (f *fakeTailRemote) answer(offer string) (string, error) {
	// One port for the address that the worker selects, as with TailRemote.
	socket, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(screen.MediaAddress(context.Background()), 0)))
	if err != nil {
		return "", err
	}
	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetICEUDPMux(webrtc.NewICEUDPMux(nil, socket))
	peer, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		_ = socket.Close()
		return "", err
	}
	f.t.Cleanup(func() { _ = socket.Close() })
	f.mu.Lock()
	f.offers = append(f.offers, offer)
	f.peers = append(f.peers, peer)
	f.mu.Unlock()
	peer.OnDataChannel(func(channel *webrtc.DataChannel) {
		channel.OnMessage(func(message webrtc.DataChannelMessage) { _ = channel.Send(message.Data) })
	})
	if err := peer.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", err
	}
	answer, err := peer.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(peer)
	if err := peer.SetLocalDescription(answer); err != nil {
		return "", err
	}
	<-gathered
	return peer.LocalDescription().SDP, nil
}

// loopbackPeer has no route to the host other than the relay.
func loopbackPeer() (*webrtc.PeerConnection, error) {
	settings := webrtc.SettingEngine{}
	transporttest.Loopback().ConfigureWebRTC(&settings)
	return webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
}

// screenWorker adds a worker that opts into the fake TailRemote.
func screenWorker(t *testing.T, relay bool, port int, configure ...func(*node.Config)) (context.Context, Client, *node.Node) {
	t.Helper()
	ctx, c, _, admin := delegationClusterWithTransport(t, relay, time.Minute, transporttest.Loopback())
	cli, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := node.Config{
		Name: "screen", Gateway: admin.URL, Token: "delegation-worker-key-1234567890", DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: relay,
		Screen: &node.ScreenConfig{CLI: cli, Port: port, Backend: "tailremote"},
	}
	for _, change := range configure {
		change(&cfg)
	}
	worker, err := node.New(cfg, transporttest.Loopback())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Close() })
	if err := worker.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return ctx, c, worker
}

type screenBrowser struct {
	t      *testing.T
	client *http.Client
	origin string
}

// openScreenBrowser follows the printed link, as a browser does.
func openScreenBrowser(t *testing.T, link string) screenBrowser {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(transport.CloseIdleConnections)
	b := screenBrowser{t: t, client: &http.Client{Timeout: 20 * time.Second, Jar: jar, Transport: transport}}
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	b.origin = "http://" + parsed.Host
	status, body, _ := b.do(http.MethodGet, strings.TrimPrefix(link, b.origin), "", nil)
	if status != http.StatusOK || body != "live-screen-page" {
		t.Fatalf("screen page = %d %q", status, body)
	}
	return b
}

func (b screenBrowser) do(method, path, body string, headers map[string]string) (int, string, http.Header) {
	b.t.Helper()
	r, err := http.NewRequestWithContext(b.t.Context(), method, b.origin+path, strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	if method != http.MethodGet {
		r.Header.Set("Origin", b.origin)
	}
	for name, value := range headers {
		if name == "Host" {
			r.Host = value
		}
		r.Header.Set(name, value)
	}
	response, err := b.client.Do(r)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	text, err := io.ReadAll(response.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return response.StatusCode, string(text), response.Header
}

// Real WebRTC runs between a viewer and a host that can reach each other only
// through the relay sockets that Control puts into the answer.
func TestScreenViewCarriesPageAndMedia(t *testing.T) {
	for _, relay := range []bool{false, true} {
		t.Run(fmt.Sprintf("relay=%v", relay), func(t *testing.T) {
			host := newFakeTailRemote(t)
			ctx, c, worker := screenWorker(t, relay, host.port())
			setup, done := context.WithCancel(ctx)
			forward, err := c.StartScreenView(setup, ScreenViewSpec{Node: "screen"})
			done()
			if err != nil {
				t.Fatal(err)
			}
			info := forward.Info()
			if info.NodeID != worker.Identity.ID || !info.Screen || !strings.HasPrefix(info.URL, "http://"+info.Listen+"/open/") {
				t.Fatalf("screen view = %+v", info)
			}
			browser := openScreenBrowser(t, info.URL)
			if status, body, _ := browser.do(http.MethodPost, "/api/upload", strings.Repeat("x", 3<<20), nil); status != http.StatusOK || body != fmt.Sprint(3<<20) {
				t.Fatalf("upload = %d %q", status, body)
			}

			viewer, err := loopbackPeer()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = viewer.Close() }()
			channel, err := viewer.CreateDataChannel("input", nil)
			if err != nil {
				t.Fatal(err)
			}
			const messages = 400
			payload := strings.Repeat("frame", 3000)
			echoed := make(chan string, messages)
			channel.OnMessage(func(message webrtc.DataChannelMessage) { echoed <- string(message.Data) })
			channel.OnOpen(func() {
				for range messages {
					_ = channel.SendText(payload)
				}
			})
			offer, err := viewer.CreateOffer(nil)
			if err != nil {
				t.Fatal(err)
			}
			gathered := webrtc.GatheringCompletePromise(viewer)
			if err := viewer.SetLocalDescription(offer); err != nil {
				t.Fatal(err)
			}
			<-gathered
			status, body, headers := browser.do(http.MethodPost, "/api/offer", string(model.JSON(map[string]any{"sdp": viewer.LocalDescription().SDP, "displayID": "main"})), nil)
			var answer struct{ SessionID, SDP string }
			if status != http.StatusOK || json.Unmarshal([]byte(body), &answer) != nil || answer.SessionID != "one" {
				t.Fatalf("offer = %d %q", status, body)
			}
			if headers.Get("Set-Cookie") != "" || headers.Get("X-Frame-Options") != "DENY" {
				t.Errorf("answer headers = %v", headers)
			}
			if _, offers := host.counts(); len(offers) != 1 || strings.Contains(offers[0], "a=candidate:") {
				t.Fatalf("the host received the viewer's addresses: %q", offers)
			}
			if err := viewer.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.SDP}); err != nil {
				t.Fatal(err)
			}
			for i := range messages {
				select {
				case got := <-echoed:
					if got != payload {
						t.Fatalf("message %d changed", i)
					}
				case <-ctx.Done():
					t.Fatalf("received %d of %d messages, viewer is %s, forward %+v", i, messages, viewer.ConnectionState(), forward.Info())
				}
			}
			mode := "webrtc"
			if relay {
				mode = "relay"
			}
			if got := c.routing.peer.Connections()[worker.Identity.ID]; got != mode {
				t.Fatalf("screen used %s, want %s", got, mode)
			}

			stopped := make(chan error, 1)
			go func() { stopped <- c.StopForward(info.ID) }()
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("stopping an active screen view hangs")
			}
			if conn, err := net.DialTimeout("tcp", info.Listen, time.Second); err == nil {
				_ = conn.Close()
				t.Fatal("screen view listener survived stop")
			}
		})
	}
}

func TestScreenViewAdmission(t *testing.T) {
	host := newFakeTailRemote(t)
	ctx, c, _ := screenWorker(t, true, host.port())
	forward, err := c.StartScreenView(ctx, ScreenViewSpec{Node: "screen"})
	if err != nil {
		t.Fatal(err)
	}
	defer forward.Close()
	info := forward.Info()
	stranger := screenBrowser{t: t, client: &http.Client{Timeout: 10 * time.Second}, origin: "http://" + info.Listen}
	for _, path := range []string{"/", "/api/upload", "/open/", "/open/guess"} {
		if status, body, _ := stranger.do(http.MethodGet, path, "", nil); status != http.StatusForbidden || strings.Contains(body, "live-screen") {
			t.Errorf("without the link, %s = %d %q", path, status, body)
		}
	}
	browser := openScreenBrowser(t, info.URL)
	for _, tc := range []struct {
		name, method, path string
		headers            map[string]string
		want               int
	}{
		{"own page", http.MethodGet, "/", map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusOK},
		{"link from another site", http.MethodGet, "/", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, http.StatusOK},
		{"rebound name", http.MethodGet, "/", map[string]string{"Host": "attacker.example"}, http.StatusForbidden},
		{"page on another port", http.MethodGet, "/", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors"}, http.StatusForbidden},
		{"frame", http.MethodGet, "/", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}, http.StatusForbidden},
		{"write from another port", http.MethodPost, "/api/upload", map[string]string{"Origin": "http://127.0.0.1:1"}, http.StatusForbidden},
		{"write without origin", http.MethodPost, "/api/upload", map[string]string{"Origin": ""}, http.StatusForbidden},
		{"own write", http.MethodPost, "/api/upload", nil, http.StatusOK},
		{"invalid offer", http.MethodPost, "/api/offer", nil, http.StatusBadRequest},
	} {
		if status, body, headers := browser.do(tc.method, tc.path, "", tc.headers); status != tc.want || headers.Get("Set-Cookie") != "" {
			t.Errorf("%s = %d %q, want %d; headers %v", tc.name, status, body, tc.want, headers)
		}
	}

	if _, body, _ := browser.do(http.MethodGet, "/api/forwarded", "", nil); body == "" {
		t.Error("a standalone host would take the view for its own user")
	}

	// A restarted or rotated TailRemote needs a new sign-in, not a new view.
	host.rotate("second-code")
	if status, body, _ := browser.do(http.MethodGet, "/", "", nil); status != http.StatusOK || body != "live-screen-page" {
		t.Fatalf("after rotation = %d %q", status, body)
	}
	if signIns, _ := host.counts(); signIns != 2 {
		t.Errorf("signed in %d times, want 2", signIns)
	}
	// Raw output with the code never leaves the worker.
	var result json.RawMessage
	if err := c.Call(ctx, "screen", "screen.run", screen.Request{Args: []string{"status"}}, &result); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(result), "second-code") || !strings.Contains(string(result), "[REDACTED]") {
		t.Errorf("screen.run result = %s", result)
	}
}

// Such a worker needs a grant for every stream, and a page opens several.
func TestScreenViewOnInstructionOnlyWorker(t *testing.T) {
	host := newFakeTailRemote(t)
	ctx, c, _ := screenWorker(t, true, host.port(), func(cfg *node.Config) { cfg.InstructionOnly = true })
	forward, err := c.StartScreenView(ctx, ScreenViewSpec{Node: "screen"})
	if err != nil {
		t.Fatal(err)
	}
	defer forward.Close()
	browser := openScreenBrowser(t, forward.Info().URL)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if status, body, _ := browser.do(http.MethodPost, "/api/upload", "data", nil); status != http.StatusOK || body != "4" {
				t.Errorf("upload = %d %q", status, body)
			}
		})
	}
	wg.Wait()
}

func TestScreenViewRecordsFailures(t *testing.T) {
	host := newFakeTailRemote(t)
	ctx, c, _ := screenWorker(t, true, host.port())
	forward, err := c.StartScreenView(ctx, ScreenViewSpec{Node: "screen"})
	if err != nil {
		t.Fatal(err)
	}
	defer forward.Close()
	browser := openScreenBrowser(t, forward.Info().URL)
	if message := forward.Info().LastError; message != "" {
		t.Fatalf("a working view reports %q", message)
	}
	host.server.Close()
	if status, _, _ := browser.do(http.MethodGet, "/", "", nil); status != http.StatusBadGateway {
		t.Fatalf("page of a stopped host = %d", status)
	}
	if message := forward.Info().LastError; !strings.Contains(message, "does not accept connections") {
		t.Errorf("lastError = %q", message)
	}
}

// pipeScreenView has no worker. Each stream it opens appears in streams.
func pipeScreenView(t *testing.T, before func(context.Context)) (v *screenView, cancel context.CancelFunc, streams chan net.Conn) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	streams = make(chan net.Conn, 8)
	v = newScreenView(ctx, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}, func(ctx context.Context, _ screen.OpenRequest) (net.Conn, json.RawMessage, error) {
		if before != nil {
			before(ctx)
		}
		local, remote := net.Pipe()
		streams <- remote
		return local, nil, nil
	})
	return v, cancel, streams
}

func TestScreenViewJoinsDials(t *testing.T) {
	dialing, finish := make(chan struct{}), make(chan struct{})
	v, cancel, _ := pipeScreenView(t, func(ctx context.Context) { close(dialing); <-ctx.Done(); <-finish })
	go func() {
		if conn, err := v.dial(t.Context(), "", ""); err == nil {
			_ = conn.Close()
		}
	}()
	<-dialing
	cancel()
	v.close()
	joined := make(chan struct{})
	go func() { v.wait(); close(joined) }()
	select {
	case <-joined:
		t.Error("the view ended before its dial")
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	select {
	case <-joined:
	case <-time.After(10 * time.Second):
		t.Fatal("the view did not end")
	}
	if _, err := v.dial(t.Context(), "", ""); err == nil {
		t.Error("a closed view dialed")
	}
}

type slowCloseConn struct {
	net.Conn
	closing chan struct{}
	finish  chan struct{}
	once    sync.Once
}

func (c *slowCloseConn) Close() error {
	c.once.Do(func() { close(c.closing); <-c.finish })
	return c.Conn.Close()
}

// Closing a stream can revoke its grant on the worker, which takes a call.
func TestScreenViewJoinsClosingStreams(t *testing.T) {
	for _, channel := range []string{screen.ChannelHTTP, screen.ChannelMedia} {
		t.Run(channel, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			local, remote := net.Pipe()
			defer func() { _ = remote.Close() }()
			slow := &slowCloseConn{Conn: local, closing: make(chan struct{}), finish: make(chan struct{})}
			v := newScreenView(ctx, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}, func(context.Context, screen.OpenRequest) (net.Conn, json.RawMessage, error) {
				return slow, nil, nil
			})
			var err error
			if channel == screen.ChannelHTTP {
				_, err = v.dial(ctx, "", "")
			} else {
				_, err = v.relay(ctx, 50000, true)
			}
			if err != nil {
				t.Fatal(err)
			}
			cancel()
			v.close()
			joined := make(chan struct{})
			go func() { v.wait(); close(joined) }()
			<-slow.closing
			select {
			case <-joined:
				t.Error("the view ended before its stream was closed")
			case <-time.After(100 * time.Millisecond):
			}
			close(slow.finish)
			select {
			case <-joined:
			case <-time.After(10 * time.Second):
				t.Fatal("the view did not end")
			}
		})
	}
}

func TestScreenRelayBelongsToOneSession(t *testing.T) {
	v, cancel, streams := pipeScreenView(t, nil)
	failures := make(chan error, 8)
	v.failed = func(err error) { failures <- err }
	defer v.wait()
	defer cancel()
	relay := func(newSession bool) []netip.AddrPort {
		t.Helper()
		if !v.admit() {
			t.Fatal("view is closed")
		}
		defer v.wg.Done()
		addresses, err := v.relay(t.Context(), 50000, newSession)
		if err != nil {
			t.Fatal(err)
		}
		return addresses
	}
	first := relay(true)
	stream := <-streams
	if audio := relay(false); audio[0] != first[0] || len(streams) != 0 {
		t.Errorf("an audio change moved the session from %v to %v", first, audio)
	}
	relay(true)
	var next net.Conn
	select {
	case next = <-streams:
	default:
		t.Fatal("a new session inherited the relay of an earlier one")
	}
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := stream.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("the earlier relay is still open: %v", err)
	}
	if len(failures) != 0 {
		t.Errorf("replacing a relay reported %v", <-failures)
	}
	_ = next.Close()
	select {
	case <-failures:
	case <-time.After(10 * time.Second):
		t.Error("a lost media stream was not reported")
	}
}

func TestScreenViewReportsUnavailableHost(t *testing.T) {
	host := newFakeTailRemote(t)
	ctx, c, _ := screenWorker(t, true, host.port())
	for name, status := range map[string]string{
		"screen host":   "Status: Not running\n",
		"uses port 999": "Direct: http://192.0.2.7:9999/t/code\n",
		"HTTP 401":      fmt.Sprintf("Direct: http://192.0.2.7:%d/t/wrong-code\n", host.port()),
	} {
		if err := os.WriteFile(host.status, []byte(status), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StartScreenView(ctx, ScreenViewSpec{Node: "screen"}); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "wrong-code") {
			t.Errorf("%q: error = %v", name, err)
		}
	}
	if _, err := c.StartScreenView(ctx, ScreenViewSpec{Node: "first"}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("worker without TailRemote: %v", err)
	}
	for _, invalid := range []ForwardSpec{
		{Screen: true}, {Node: "screen", Screen: true, Listen: "0.0.0.0:0"}, {Node: "screen", Screen: true, Listen: ":0"},
		{Node: "screen", Screen: true, Address: "127.0.0.1:22"}, {Node: "screen", Screen: true, Reverse: true},
		{Node: "screen", Screen: true, SOCKS: true}, {Node: "screen", Screen: true, HTTPSProxy: true},
		{Node: "screen", Screen: true, AllowNonLoopback: true}, {Node: "screen", Screen: true, MaxConnections: 3},
	} {
		if forward, err := c.StartForward(ctx, invalid); err == nil {
			forward.Close()
			t.Errorf("accepted %+v", invalid)
		}
	}
	if len(c.Forwards()) != 0 {
		t.Error("a refused view left a forward behind")
	}
	if signIns, _ := host.counts(); signIns != 0 {
		t.Errorf("invalid views signed in %d times", signIns)
	}
}

func TestScreenViewRequiresAccount(t *testing.T) {
	c := (Client{URL: "http://127.0.0.1:1", Token: "test"}).WithLifetime(t.Context())
	defer func() { _ = c.Close() }()
	if _, err := c.StartScreenView(t.Context(), ScreenViewSpec{Node: "worker"}); err == nil || !strings.Contains(err.Error(), "account login") {
		t.Fatalf("local API routing: %v", err)
	}
	if err := validatePersistentTunnel(PersistentTunnelSpec{ID: "x", ForwardSpec: ForwardSpec{Node: "worker", Screen: true}}); err == nil || !strings.Contains(err.Error(), "screen") {
		t.Fatalf("retained screen view: %v", err)
	}
}
