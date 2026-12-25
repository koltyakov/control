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
		"complete":           {head + "Content-Length: 2\r\n\r\n{}", "", false, true},
		"complete chunked":   {head + "Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n0\r\n\r\n", "", false, true},
		"no body":            {head + "Content-Length: 0\r\n\r\n", "", true, true},
		"unread trailer":     {head + "Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n", "0\r\n\r\n", false, false},
		"unread body":        {head + "Content-Length: 2\r\n\r\n", "{}", true, false},
		"unfinished chunked": {head + "Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n", "", false, false},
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

// Binaries take as long as the link needs. Only the superuser reaches the
// upload handler's read; anyone else is refused before it.
func TestBinaryUploadHasNoBodyDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &Gateway{}
		received := make(chan int64, 1)
		c := pipeServer(t, g.maintenanceHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, _ := io.Copy(io.Discard, r.Body)
			received <- n
		})))()
		if _, err := io.WriteString(c, "PUT /v1/admin/updates/blobs/"+strings.Repeat("a", 64)+" HTTP/1.1\r\nHost: gateway\r\nContent-Length: 10\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, c) }()
		for range 10 {
			time.Sleep(bodyReadTimeout)
			if _, err := io.WriteString(c, "x"); err != nil {
				t.Fatal(err)
			}
		}
		if n := <-received; n != 10 {
			t.Fatalf("slow upload was cut off after %d bytes", n)
		}
	})
}
