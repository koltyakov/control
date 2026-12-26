package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
	"github.com/koltyakov/control/internal/transport"
)

// cutProxy forwards TCP. Cutting it drops every connection and refuses new
// ones until it is restored, like a gateway that restarts.
type cutProxy struct {
	listener net.Listener
	mu       sync.Mutex
	cut      bool
	conns    []net.Conn
}

func newCutProxy(t *testing.T, target string) *cutProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutProxy{listener: listener}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			down, err := listener.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			p.mu.Lock()
			if err != nil || p.cut {
				p.mu.Unlock()
				_ = down.Close()
				if up != nil {
					_ = up.Close()
				}
				continue
			}
			p.conns = append(p.conns, down, up)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
			go func() { _, _ = io.Copy(down, up); _ = down.Close() }()
		}
	}()
	return p
}

func (p *cutProxy) set(cut bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut = cut
	for _, conn := range p.conns {
		_ = conn.Close()
	}
	p.conns = nil
}

type countingWriter struct {
	mu     sync.Mutex
	b      bytes.Buffer
	notify chan struct{}
}

func (w *countingWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.b.Write(b)
	if n > 0 {
		select {
		case w.notify <- struct{}{}:
		default:
		}
	}
	return n, err
}

// An accepted task runs on when the client loses its gateway, so waiting and
// following continue once the connection is back, without losing output.
func TestWaitingForATaskOutlastsALostConnection(t *testing.T) {
	const token, account = "task-wait-test-token-1234567890", "task-wait-account-key-1234567890"
	g, err := gateway.New(t.TempDir(), token, gateway.Options{SuperuserKey: account})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	s := httptest.NewServer(g.Handler())
	t.Cleanup(s.Close)
	w, err := node.New(node.Config{Name: "worker", Gateway: s.URL, Token: token, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	feed := make(chan []byte)
	if err := w.Register(logFeedProvider{chunks: feed}); err != nil {
		t.Fatal(err)
	}
	if err := w.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	proxy := newCutProxy(t, s.Listener.Addr().String())
	c := (Client{}).WithStandalone(t.Context(), StandaloneConfig{Gateway: Admin{URL: "http://" + proxy.listener.Addr().String(), Key: account}, StateDir: t.TempDir(), RelayOnly: true, AccountRouting: true})
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	var task model.Task
	if err := c.Call(ctx, "worker", "tasks.start", model.TaskSpec{ID: "outlasts", Capability: "test.logfeed"}, &task); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		task model.Task
		err  error
	}
	waited, followed := make(chan outcome, 1), make(chan outcome, 1)
	observed, printed := make(chan outcome, 1), make(chan outcome, 1)
	log, plainLog := &countingWriter{notify: make(chan struct{}, 1)}, &countingWriter{notify: make(chan struct{}, 1)}
	go func() {
		task, err := c.WaitSubmitted(ctx, "worker", task)
		waited <- outcome{task, err}
	}()
	go func() {
		task, _, err := c.FollowSubmitted(ctx, "worker", task, log)
		followed <- outcome{task, err}
	}()
	// The same without a submission, as task wait and task logs --follow do. The
	// drop comes long before a blocking read would have been answered.
	go func() {
		task, err := c.Wait(ctx, "worker", "outlasts")
		observed <- outcome{task, err}
	}()
	go func() {
		printed <- outcome{model.Task{State: "succeeded"}, c.FollowLogs(ctx, "worker", "outlasts", 0, plainLog)}
	}()
	feed <- []byte("before ")
	<-log.notify
	<-plainLog.notify
	time.Sleep(250 * time.Millisecond) // Lets Wait reach its blocking read.
	proxy.set(true)
	feed <- []byte("during ") // The task does not notice.
	time.Sleep(500 * time.Millisecond)
	proxy.set(false)
	feed <- []byte("after")
	close(feed)
	for name, results := range map[string]chan outcome{"wait": waited, "follow": followed, "task wait": observed, "task logs --follow": printed} {
		if r := <-results; r.err != nil || r.task.State != "succeeded" {
			t.Fatalf("%s ended with state %q: %v", name, r.task.State, r.err)
		}
	}
	for _, log := range []*countingWriter{log, plainLog} {
		if got := log.b.String(); got != "before during after" {
			t.Fatalf("followed log is %q", got)
		}
	}

	// An unknown task or an offline worker is reported at once.
	started := time.Now()
	if _, err := c.Wait(ctx, "worker", "never-submitted"); err == nil {
		t.Fatal("waited for an unknown task")
	}
	if err := c.FollowLogs(ctx, "worker", "never-submitted", 0, io.Discard); err == nil {
		t.Fatal("followed an unknown task")
	}
	_ = w.Close()
	if _, err := c.Wait(ctx, "worker", "outlasts"); err == nil {
		t.Fatal("waited for an offline worker")
	}
	if err := c.FollowLogs(ctx, "worker", "outlasts", 0, io.Discard); err == nil {
		t.Fatal("followed the log of an offline worker")
	}
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatalf("permanent failures took %v", elapsed)
	}
}

// brokenWriter accepts part of a chunk and then fails like a closed pipe, which
// is also what a lost connection looks like.
type brokenWriter struct{ calls int }

func (w *brokenWriter) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	w.calls++
	return 1, io.ErrClosedPipe
}

func TestFollowingALogStopsWhenItsDestinationFails(t *testing.T) {
	reads := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/call" {
			http.NotFound(w, r)
			return
		}
		var call model.APICall
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Error(err)
		}
		if call.Method == "node.describe" {
			_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON(map[string]string{"id": testWorkerID})})
			return
		}
		reads++
		_ = json.NewEncoder(w).Encode(model.Response{Result: json.RawMessage(`{"text":"output","offset":6}`)})
	}))
	defer api.Close()
	dest := &brokenWriter{}
	err := Client{URL: api.URL}.FollowLogs(t.Context(), "worker", "task", 0, dest)
	if !errors.Is(err, io.ErrClosedPipe) || dest.calls != 1 || reads != 1 {
		t.Fatalf("repeated output after a partial write: %d writes, %d reads, %v", dest.calls, reads, err)
	}
}

func TestTaskRetryStopsForPermanentErrorsAndLongOutages(t *testing.T) {
	var r taskRetry
	if r.again(t.Context(), errors.New("task not found")) {
		t.Fatal("repeated a permanent error")
	}
	lost := transport.ErrTransientSetup
	if !r.again(t.Context(), lost) {
		t.Fatal("gave up on the first lost connection")
	}
	r.lost = time.Now().Add(-taskReconnectTime)
	if r.again(t.Context(), lost) {
		t.Fatal("outage exceeded its limit")
	}
	r.reset()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r.again(ctx, lost) {
		t.Fatal("repeated for a cancelled caller")
	}
}

func TestTaskFiltersNeedWorkerSupport(t *testing.T) {
	old := describedBy(t, `{"id":"old"}`)
	err := old.Call(t.Context(), "", "tasks.page", map[string]any{"states": []string{"running"}}, nil)
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Outcome != "not_sent" {
		t.Fatalf("filter sent to a worker that ignores it: %v", err)
	}
	if err := old.Call(t.Context(), "", "tasks.page", map[string]any{"limit": 5}, nil); err != nil {
		t.Fatal("unfiltered page refused", err)
	}
	current := describedBy(t, string(model.JSON(map[string]any{"taskFilters": model.TaskFiltersDescription()})))
	if err := current.Call(t.Context(), "", "tasks.page", map[string]any{"updatedSince": "2026-01-01T00:00:00Z"}, nil); err != nil {
		t.Fatal(err)
	}
}

// flakyListener fails like a process that ran out of descriptors.
type flakyListener struct {
	net.Listener
	mu       sync.Mutex
	failures int
}

func (l *flakyListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	fail := l.failures > 0
	if fail {
		l.failures--
	}
	l.mu.Unlock()
	if fail {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}
	}
	return l.Listener.Accept()
}

func TestForwardSurvivesFailedAccepts(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		inner, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		f := &Forward{listener: &flakyListener{Listener: inner, failures: 3}, ctx: ctx, cancel: cancel, connections: map[net.Conn]net.Conn{}, done: make(chan struct{}), info: ForwardInfo{Reverse: reverse}}
		f.wg.Add(1)
		served := make(chan struct{})
		go func() { f.serve(Client{}); close(served) }()
		if reverse {
			// Only a lost session makes a remote listener fail.
			<-served
			continue
		}
		conn, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		// The forward has no target here, so it accepts and closes.
		if _, err := conn.Read(make([]byte, 1)); errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("the forward stopped accepting")
		}
		_ = conn.Close()
		select {
		case <-served:
			t.Fatal("a failed accept ended the forward")
		default:
		}
		f.Close()
		<-served
	}
}

func describedBy(t *testing.T, description string) Client {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call model.APICall
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Error(err)
		}
		result := json.RawMessage(`{}`)
		if call.Method == "node.describe" {
			result = json.RawMessage(description)
		}
		_ = json.NewEncoder(w).Encode(model.Response{Result: result})
	}))
	t.Cleanup(api.Close)
	return Client{URL: api.URL}
}
