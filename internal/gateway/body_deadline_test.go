package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/update"
)

type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error   { close(l.done); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// pipeServer serves h over in-memory connections, so a test inside a synctest
// bubble can wait out production timeouts. It has the gateway's server limits:
// a header timeout and no request-wide one.
func pipeServer(t *testing.T, h http.Handler) func() net.Conn {
	l := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	s := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	served := make(chan struct{})
	go func() { defer close(served); _ = s.Serve(l) }()
	t.Cleanup(func() {
		_ = s.Close()
		<-served
		// Connection goroutines linger briefly after refusing a body.
		time.Sleep(time.Second)
	})
	return func() net.Conn {
		client, server := net.Pipe()
		l.conns <- server
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
}

func activeRequests(g *Gateway) int {
	g.maintenance.mu.Lock()
	defer g.maintenance.mu.Unlock()
	return g.maintenance.httpActive
}

// An unauthenticated request that never finishes its small body must not hold
// the restart fence, whether it stalls or trickles.
func TestStalledAnonymousBodyReleasesRestartFence(t *testing.T) {
	for name, test := range map[string]struct {
		request string
		drip    bool
	}{
		"stalled":  {"POST /v1/node/state HTTP/1.1\r\nHost: gateway\r\nContent-Length: 1000\r\n\r\n{", false},
		"trickled": {"POST /v1/node/state HTTP/1.1\r\nHost: gateway\r\nContent-Length: 1000\r\n\r\n{", true},
		"chunked":  {"POST /v1/node/proxy HTTP/1.1\r\nHost: gateway\r\nTransfer-Encoding: chunked\r\n\r\n1\r\n{\r\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			g, _ := limitedGateway(t, DefaultLimits())
			synctest.Test(t, func(t *testing.T) {
				c := pipeServer(t, g.Handler())()
				if _, err := io.WriteString(c, test.request); err != nil {
					t.Fatal(err)
				}
				status := make(chan int, 1)
				go func() {
					r, err := http.ReadResponse(bufio.NewReader(c), nil)
					if err == nil {
						status <- r.StatusCode
					}
				}()
				for range 7 {
					time.Sleep(2 * time.Second)
					if test.drip {
						_, _ = io.WriteString(c, " ")
					}
				}
				synctest.Wait()
				if activeRequests(g) != 1 {
					t.Fatal("request ended before its body deadline")
				}
				time.Sleep(bodyReadTimeout - 14*time.Second)
				synctest.Wait()
				if active := activeRequests(g); active != 0 {
					t.Fatalf("%d stalled requests still block a gateway restart", active)
				}
				if got := <-status; got != http.StatusUnauthorized {
					t.Fatalf("stalled request answered HTTP %d", got)
				}
			})
		})
	}
}

// The deadline covers reading only. Work that outlasts it keeps its context
// and its response, even when the handler left part of the body unread.
func TestBodyDeadlineDoesNotCancelLongHandlers(t *testing.T) {
	const head = "POST /v1/admin/updates/check HTTP/1.1\r\nHost: gateway\r\n"
	for name, test := range map[string]struct {
		request, rest string
		ignoreBody    bool
		reused        bool
	}{
		"GET with unread body": {"GET /v1/console HTTP/1.1\r\nHost: gateway\r\nContent-Length: 2\r\n\r\n", "", true, false},
		"complete":             {head + "Content-Length: 2\r\n\r\n{}", "", false, true},
		"complete chunked":     {head + "Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n0\r\n\r\n", "", false, true},
		"no body":              {head + "Content-Length: 0\r\n\r\n", "", true, true},
		"unread trailer":       {head + "Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n", "0\r\n\r\n", false, false},
		"unread body":          {head + "Content-Length: 2\r\n\r\n", "{}", true, false},
		"unfinished chunked":   {head + "Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n", "", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := &Gateway{}
				// Larger than the server's response buffer: the server discards
				// the unread body while this handler still counts as active.
				large := bytes.Repeat([]byte("x"), 8<<10)
				c := pipeServer(t, g.maintenanceHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var q struct{}
					if !test.ignoreBody && json.NewDecoder(r.Body).Decode(&q) != nil {
						t.Error("complete JSON value rejected")
					}
					select {
					case <-r.Context().Done():
						t.Error("body deadline cancelled the handler")
					case <-time.After(4 * bodyReadTimeout):
					}
					_, _ = w.Write(large)
				})))()
				responses := bufio.NewReader(c)
				for range 2 {
					go func() { _, _ = io.WriteString(c, test.request+test.rest) }()
					r, err := http.ReadResponse(responses, nil)
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(body, large) {
						t.Fatal("long request lost its response", len(body), err)
					}
					synctest.Wait()
					if activeRequests(g) != 0 {
						t.Fatal("finished request still counts as active")
					}
					if !test.reused {
						break
					}
				}
			})
		})
	}
}

// The server waits for a declared body even if no handler reads it, so a body
// that never arrives must end the connection on every route.
func TestStalledBodyClosesConnection(t *testing.T) {
	blob := "PUT /v1/admin/updates/blobs/" + strings.Repeat("a", 64)
	for name, test := range map[string]struct {
		request, headers string
		switching        bool
		status           int
		within           time.Duration
	}{
		"public GET":             {request: "GET /healthz", status: http.StatusOK},
		"public HEAD":            {request: "HEAD /healthz", status: http.StatusOK},
		"unauthenticated GET":    {request: "GET /v1/nodes", status: http.StatusUnauthorized},
		"unauthenticated peer":   {request: "GET /v1/connect", status: http.StatusUnauthorized},
		"unknown route":          {request: "GET /missing", status: http.StatusNotFound},
		"unauthenticated upload": {request: blob, status: http.StatusForbidden},
		"wrong upload path":      {request: "PUT /v1/admin/updates/blobs/x", headers: "Authorization: Bearer " + superKey + "\r\n", status: http.StatusBadRequest},
		"small body":             {request: "POST /v1/node/state", status: http.StatusUnauthorized},
		"during a restart":       {request: "GET /healthz", switching: true, status: http.StatusServiceUnavailable},
		"authenticated upload":   {request: blob, headers: "Authorization: Bearer " + superKey + "\r\n", status: http.StatusBadRequest, within: uploadStallTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			g, _ := limitedGateway(t, DefaultLimits())
			g.maintenance.switching = test.switching
			synctest.Test(t, func(t *testing.T) {
				c := pipeServer(t, g.Handler())()
				start := time.Now()
				if _, err := io.WriteString(c, test.request+" HTTP/1.1\r\nHost: gateway\r\n"+test.headers+"Content-Length: 10\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				timeout := time.AfterFunc(10*time.Minute, func() { _ = c.Close() })
				defer timeout.Stop()
				responses := bufio.NewReader(c)
				r, err := http.ReadResponse(responses, &http.Request{Method: strings.Fields(test.request)[0]})
				if err != nil {
					t.Fatal("no response:", err)
				}
				if _, err := io.Copy(io.Discard, responses); err != nil {
					t.Fatalf("connection still open after %s", time.Since(start))
				}
				// The server lingers for half a second before it closes.
				if took, limit := time.Since(start), max(test.within, bodyReadTimeout)+time.Second; took > limit || r.StatusCode != test.status {
					t.Fatalf("HTTP %d after %s, want %d within %s", r.StatusCode, took, test.status, limit)
				}
			})
		})
	}
}

// Binaries take as long as the link needs, but only for the superuser and only
// while more of them arrives.
func TestBinaryUploadOnlyNeedsProgress(t *testing.T) {
	g, _ := limitedGateway(t, DefaultLimits())
	data := []byte("0123456789")
	synctest.Test(t, func(t *testing.T) {
		c := pipeServer(t, g.Handler())()
		if _, err := io.WriteString(c, "PUT /v1/admin/updates/blobs/"+tokenHash(string(data))+" HTTP/1.1\r\nHost: gateway\r\nAuthorization: Bearer "+superKey+"\r\nContent-Length: 10\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		for _, b := range data {
			time.Sleep(uploadStallTimeout - time.Second)
			if _, err := c.Write([]byte{b}); err != nil {
				t.Fatal("slow upload was cut off:", err)
			}
		}
		responses := bufio.NewReader(c)
		r, err := http.ReadResponse(responses, nil)
		if err != nil || r.StatusCode != http.StatusNoContent {
			t.Fatal("slow upload failed", r, err)
		}
		// Nothing of the upload's deadline remains on a reused connection.
		time.Sleep(uploadStallTimeout + time.Second)
		if _, err := io.WriteString(c, "GET /healthz HTTP/1.1\r\nHost: gateway\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		if r, err = http.ReadResponse(responses, nil); err != nil || r.StatusCode != http.StatusOK {
			t.Fatal("connection was not reusable after the upload", err)
		}
	})
	if err := update.Verify(g.updates.Blob(tokenHash(string(data))), update.Asset{Size: int64(len(data)), SHA256: tokenHash(string(data))}); err != nil {
		t.Fatal(err)
	}
}

// The end of the body must also end the upload's deadline, or the server would
// mistake it for a disconnect while the handler still works.
func TestUploadDeadlineEndsWithBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := pipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := &uploadBody{ReadCloser: r.Body, conn: http.NewResponseController(w)}
			if n, err := io.Copy(io.Discard, body); n != 2 || err != nil {
				t.Error("upload not read", n, err)
			}
			_, _ = body.Read(make([]byte, 1))
			select {
			case <-r.Context().Done():
				t.Error("upload deadline cancelled the handler")
			case <-time.After(4 * uploadStallTimeout):
			}
		}))()
		if _, err := io.WriteString(c, "PUT / HTTP/1.1\r\nHost: gateway\r\nContent-Length: 2\r\n\r\n{}"); err != nil {
			t.Fatal(err)
		}
		if r, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil || r.StatusCode != http.StatusOK {
			t.Fatal("long upload handler lost its response", err)
		}
	})
}

// A WebSocket takes over the connection. The deadline of its handshake request
// must not end it later.
func TestBodyDeadlineDoesNotReachWebSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &Gateway{}
		c := pipeServer(t, g.maintenanceHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = ws.CloseNow() }()
			time.Sleep(4 * bodyReadTimeout)
			if err := ws.Write(t.Context(), websocket.MessageText, []byte("late")); err != nil {
				t.Error("WebSocket ended with its handshake deadline:", err)
			}
			if _, _, err := ws.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				t.Error("WebSocket read failed:", err)
			}
		})))()
		if _, err := io.WriteString(c, "GET /v1/connect HTTP/1.1\r\nHost: gateway\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==\r\nContent-Length: 1\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		frames := bufio.NewReader(c)
		r, err := http.ReadResponse(frames, nil)
		if err != nil || r.StatusCode != http.StatusSwitchingProtocols {
			t.Fatal("no WebSocket", r, err)
		}
		message := make([]byte, 6)
		if _, err := io.ReadFull(frames, message); err != nil || string(message[2:]) != "late" {
			t.Fatalf("message %q: %v", message, err)
		}
		// A masked close frame with status 1000 and an all-zero mask.
		if _, err := c.Write([]byte{0x88, 0x82, 0, 0, 0, 0, 0x03, 0xe8}); err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, frames)
	})
}
