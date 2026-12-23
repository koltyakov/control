package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
	"github.com/koltyakov/control/internal/transport"
	"github.com/koltyakov/control/internal/transport/transporttest"
)

// eventCluster runs real nodes behind a gateway, which can be made to look like
// one without event hints.
type eventCluster struct {
	ctx     context.Context
	c       Client
	gateway string
	workers map[string]*node.Node
}

func newEventCluster(t *testing.T, hints bool, names ...string) *eventCluster {
	t.Helper()
	return newEventClusterWithTimeout(t, 90*time.Second, hints, names...)
}

func newEventClusterWithTimeout(t *testing.T, timeout time.Duration, hints bool, names ...string) *eventCluster {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	const common, account = "events-worker-key-1234567890123", "events-account-key-1234567890123456"
	g, err := gateway.New(t.TempDir(), common, gateway.Options{SuperuserKey: account})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	handler := g.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hints || r.URL.Path != "/v1/auth" {
			handler.ServeHTTP(w, r)
			return
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(bytes.Replace(recorder.Body.Bytes(), []byte(`"eventHints":true`), []byte(`"eventHints":false`), 1))
	}))
	t.Cleanup(server.Close)
	cluster := &eventCluster{ctx: ctx, gateway: server.URL, workers: map[string]*node.Node{}}
	for _, name := range names {
		cluster.start(t, node.Config{Name: name, Gateway: server.URL, Token: common, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true})
	}
	cluster.c = (Client{}).WithStandalone(ctx, StandaloneConfig{
		Gateway: Admin{URL: server.URL, Key: account}, StateDir: t.TempDir(), RelayOnly: true, AccountRouting: true,
		PeerOptions: []transport.Options{transporttest.Loopback()},
	})
	t.Cleanup(func() { _ = cluster.c.Close() })
	return cluster
}

func (cluster *eventCluster) start(t *testing.T, cfg node.Config) *node.Node {
	t.Helper()
	worker, err := node.New(cfg, transporttest.Loopback())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Close() })
	if err := worker.Start(cluster.ctx); err != nil {
		t.Fatal(err)
	}
	cluster.workers[cfg.Name] = worker
	return worker
}

func (cluster *eventCluster) emit(t *testing.T, name, typ string, n int) model.Event {
	t.Helper()
	event, err := cluster.c.Events().Emit(cluster.ctx, name, model.EventEmitRequest{Type: typ, Data: model.JSON(map[string]int{"n": n})})
	if err != nil {
		t.Fatal(err)
	}
	return event
}

// followed is one EventsFollow running in the background.
type followed struct {
	t       *testing.T
	updates chan EventUpdate
	cursors chan string // The position after each update, in the same order.
	cancel  context.CancelFunc
	done    chan struct{}
	cursor  string
	err     error
}

func follow(t *testing.T, ctx context.Context, c Client, q EventFollowQuery) *followed {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	f := &followed{t: t, updates: make(chan EventUpdate, 1024), cursors: make(chan string, 1024), cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(f.done)
		f.cursor, f.err = c.EventsFollow(ctx, q, func(u EventUpdate) error {
			f.cursors <- u.Cursor()
			f.updates <- u
			return nil
		})
	}()
	t.Cleanup(f.stop)
	return f
}

func (f *followed) stop() {
	f.cancel()
	select {
	case <-f.done:
	case <-time.After(10 * time.Second):
		f.t.Error("follow did not end")
	}
}

func (f *followed) next(kind EventUpdateKind, within time.Duration) (EventUpdate, string) {
	f.t.Helper()
	select {
	case u := <-f.updates:
		cursor := <-f.cursors
		if u.Kind != kind {
			f.t.Fatalf("update %+v, want kind %d", u, kind)
		}
		return u, cursor
	case <-f.done:
		f.t.Fatal("follow ended:", f.err)
	case <-time.After(within):
		f.t.Fatalf("no update of kind %d within %s", kind, within)
	}
	return EventUpdate{}, ""
}

func (f *followed) event(want model.Event, within time.Duration) string {
	f.t.Helper()
	u, cursor := f.next(EventReceived, within)
	if u.Event.Seq != want.Seq || u.Event.Source != want.Source || u.Event.ID != want.ID || u.NodeID != want.Source || u.NodeName == "" {
		f.t.Fatalf("received %+v, want %+v", u, want)
	}
	return cursor
}

func (f *followed) quiet(d time.Duration) {
	f.t.Helper()
	select {
	case u := <-f.updates:
		f.t.Fatalf("unexpected update %+v", u)
	case <-f.done:
		f.t.Fatal("follow ended:", f.err)
	case <-time.After(d):
	}
}

// Well below the reconcile interval, so only a hint or a held read explains it.
const promptly = 8 * time.Second

func TestEventsFollowByHintAndLongPoll(t *testing.T) {
	t.Parallel()
	for _, hints := range []bool{true, false} {
		t.Run(fmt.Sprintf("hints=%v", hints), func(t *testing.T) {
			t.Parallel()
			cluster := newEventCluster(t, hints, "first", "second")
			cluster.emit(t, "first", "before.follow", 0)
			f := follow(t, cluster.ctx, cluster.c, EventFollowQuery{Types: []string{"vpn.*", "backup.done"}})
			if u, _ := f.next(EventsReady, 20*time.Second); u.Truncated {
				t.Fatal("a new follow reported a gap")
			}
			session := cluster.c.eventSessions.current
			if peer := session.client.routing.peer; peer == nil || peer.EventHints() != hints || peer == cluster.c.routing.peer {
				t.Fatal("following does not use a hint session of its own")
			}
			one := cluster.emit(t, "first", "vpn.up", 1)
			position := f.event(one, promptly)
			cluster.emit(t, "second", "vpn", 2) // vpn.* does not select vpn.
			two := cluster.emit(t, "second", "backup.done", 3)
			f.event(two, promptly)
			f.quiet(300 * time.Millisecond)
			f.stop()
			if !errors.Is(f.err, context.Canceled) || f.cursor == "" {
				t.Fatal("end of follow", f.cursor, f.err)
			}
			if cluster.c.eventSessions.current != nil || session.client.routing.peer.Prepare(t.Context(), one.Source, transport.ControlLane) == nil {
				t.Fatal("the hint session outlived its last follower")
			}

			// Both positions continue exactly, including over a missed event.
			three := cluster.emit(t, "first", "vpn.down", 4)
			f = follow(t, cluster.ctx, cluster.c, EventFollowQuery{Types: []string{"vpn.*", "backup.done"}, Cursor: f.cursor})
			f.next(EventsReady, 20*time.Second)
			f.event(three, promptly)
			f.stop()
			f = follow(t, cluster.ctx, cluster.c, EventFollowQuery{Types: []string{"vpn.*", "backup.done"}, Cursor: position})
			f.next(EventsReady, 20*time.Second)
			got := map[string]bool{}
			for range 2 {
				u, _ := f.next(EventReceived, promptly)
				got[u.Event.ID] = true
			}
			if !got[two.ID] || !got[three.ID] {
				t.Fatal("resumed from an earlier event", got)
			}
			f.quiet(300 * time.Millisecond)
		})
	}
}

func TestEventsFollowersShareOneSession(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first")
	a := follow(t, cluster.ctx, cluster.c, EventFollowQuery{})
	b := follow(t, cluster.ctx, cluster.c, EventFollowQuery{Nodes: []string{"first", cluster.workers["first"].Identity.ID}})
	a.next(EventsReady, 20*time.Second)
	b.next(EventsReady, 20*time.Second)
	session := cluster.c.eventSessions.current
	if session.refs != 2 {
		t.Fatal("sessions are not shared", session.refs)
	}
	event := cluster.emit(t, "first", "a", 1)
	a.event(event, promptly)
	b.event(event, promptly)
	a.stop()
	if cluster.c.eventSessions.current != session {
		t.Fatal("the remaining follower lost its session")
	}
	b.event(cluster.emit(t, "first", "a", 2), promptly)
	if err := cluster.c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-b.done:
	case <-time.After(10 * time.Second):
		t.Fatal("closing the client left a follower running")
	}
}

// A machine that is away keeps its place, whether it was read before or not.
func TestEventsFollowCatchesUpWithReturningMachines(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first", "second", "third")
	restart := func(name string) *node.Node {
		return cluster.start(t, cluster.workers[name].Config)
	}
	for _, name := range []string{"second", "third"} {
		if err := cluster.workers[name].Close(); err != nil {
			t.Fatal(err)
		}
	}
	restart("second")
	f := follow(t, cluster.ctx, cluster.c, EventFollowQuery{})
	f.next(EventsReady, 20*time.Second)
	f.event(cluster.emit(t, "first", "a", 1), promptly)

	// third was offline from the start. Its first event must not be taken for
	// its starting position.
	third := restart("third")
	var local Client
	local.URL, local.Token = localEventAPI(t, third), third.Config.Token
	one, err := local.Events().Emit(cluster.ctx, "", model.EventEmitRequest{Type: "a"})
	if err != nil {
		t.Fatal(err)
	}
	f.event(one, 20*time.Second)

	second := cluster.workers["second"]
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	second = restart("second")
	local.URL, local.Token = localEventAPI(t, second), second.Config.Token
	two, err := local.Events().Emit(cluster.ctx, "", model.EventEmitRequest{Type: "a"})
	if err != nil {
		t.Fatal(err)
	}
	for {
		// The disconnect itself may be reported first.
		select {
		case u := <-f.updates:
			<-f.cursors
			if u.Kind == EventsUnavailable {
				continue
			}
			if u.Kind != EventReceived || u.Event.ID != two.ID {
				t.Fatalf("after reconnect: %+v", u)
			}
		case <-time.After(45 * time.Second):
			t.Fatal("no event from the returned machine")
		}
		break
	}
	// A machine that enrolls later is followed too.
	fourth := cluster.start(t, node.Config{Name: "fourth", Gateway: cluster.gateway, Token: second.Config.Token, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true})
	local.URL, local.Token = localEventAPI(t, fourth), fourth.Config.Token
	three, err := local.Events().Emit(cluster.ctx, "", model.EventEmitRequest{Type: "a"})
	if err != nil {
		t.Fatal(err)
	}
	f.event(three, 20*time.Second)
}

func localEventAPI(t *testing.T, worker *node.Node) string {
	t.Helper()
	server := httptest.NewServer(worker.Handler())
	t.Cleanup(server.Close)
	return server.URL
}

func TestEventsFollowThroughLocalAPI(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first", "second")
	first := cluster.workers["first"]
	local := Client{URL: localEventAPI(t, first), Token: first.Config.Token}
	// A worker reads its own events, and another's only as far as it shares.
	if _, err := cluster.c.Events().Share(cluster.ctx, "second", model.EventShare{ID: "seen", Types: []string{"vpn.*"}, Readers: []string{"first"}}); err != nil {
		t.Fatal(err)
	}
	f := follow(t, cluster.ctx, local, EventFollowQuery{})
	f.next(EventsReady, 20*time.Second)
	f.event(cluster.emit(t, "first", "backup.done", 1), promptly)
	cluster.emit(t, "second", "backup.done", 2)
	f.event(cluster.emit(t, "second", "vpn.up", 3), promptly)
	f.stop()

	named := follow(t, cluster.ctx, local, EventFollowQuery{Nodes: []string{"second"}})
	named.next(EventsReady, 20*time.Second)
	if removed, err := cluster.c.Events().Unshare(cluster.ctx, "second", "seen"); err != nil || !removed.Removed {
		t.Fatal(removed, err)
	}
	select {
	case <-named.done:
		var failed *eventReadError
		if !errors.As(named.err, &failed) || !failed.notShared || !failed.definitive() || !strings.Contains(named.err.Error(), "second") {
			t.Fatal("end after the share was removed", named.err)
		}
	case <-time.After(promptly):
		t.Fatal("following continued without permission")
	}
}

func TestEventsFollowRefusesWhatCannotWork(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first")
	update := func(EventUpdate) error { t.Error("update before the refusal"); return nil }
	for _, q := range []EventFollowQuery{{Nodes: []string{"nowhere"}}, {Types: []string{"NO"}}, {Cursor: "epoch:1\x1b[2J"}} {
		// A cursor that was not understood must not come back for printing.
		if cursor, err := cluster.c.EventsFollow(cluster.ctx, q, update); err == nil || cursor != "" || cluster.c.eventSessions.current != nil {
			t.Fatal(q, cursor, err)
		}
	}
	// A failed callback ends the follow at the last event it accepted.
	stop := errors.New("stop")
	accepted := 0
	ready := make(chan struct{})
	result := make(chan error, 1)
	var cursor string
	go func() {
		var err error
		cursor, err = cluster.c.EventsFollow(cluster.ctx, EventFollowQuery{}, func(u EventUpdate) error {
			if u.Kind == EventsReady {
				close(ready)
			}
			if u.Kind != EventReceived {
				return nil
			}
			if accepted == 1 {
				return stop
			}
			accepted++
			return nil
		})
		result <- err
	}()
	<-ready
	cluster.emit(t, "first", "a", 1)
	second := cluster.emit(t, "first", "a", 2)
	if err := <-result; !errors.Is(err, stop) {
		t.Fatal(err)
	}
	polled, err := cluster.c.EventsPoll(cluster.ctx, EventPollQuery{Cursor: cursor})
	if err != nil || len(polled.Events) != 1 || polled.Events[0].ID != second.ID {
		t.Fatal("the refused event was lost", polled, err)
	}
}

func TestEventsPoll(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first", "second")
	cluster.emit(t, "first", "a.old", 0)
	start, err := cluster.c.EventsPoll(cluster.ctx, EventPollQuery{})
	if err != nil || len(start.Events) != 0 || start.Truncated || start.HasMore || start.Cursor == "" {
		t.Fatal("first poll", start, err)
	}
	var want []string
	for i := range 5 {
		want = append(want, cluster.emit(t, []string{"first", "second"}[i%2], "a.new", i).ID)
	}
	cluster.emit(t, "first", "b", 9)
	// Page by page, every event comes once and each machine's in order.
	var got []string
	seq := map[string]uint64{}
	cursor := start.Cursor
	for page := 0; ; page++ {
		polled, err := cluster.c.EventsPoll(cluster.ctx, EventPollQuery{Cursor: cursor, Types: []string{"a.*"}, Limit: 2})
		if err != nil || len(polled.Events) > 2 || polled.Truncated || page > 6 {
			t.Fatal(polled, err, page)
		}
		for _, event := range polled.Events {
			if event.Seq <= seq[event.Source] || event.SourceName == "" || event.Epoch == "" {
				t.Fatal("order within a machine", event)
			}
			seq[event.Source] = event.Seq
			got = append(got, event.ID)
		}
		cursor = polled.Cursor
		if !polled.HasMore {
			break
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatal("events", got, want)
	}
	// Polling keeps no session of its own.
	if cluster.c.eventSessions.current != nil {
		t.Fatal("a poll opened a hint session")
	}
	// Polls are repeatable from any earlier cursor.
	if polled, err := cluster.c.EventsPoll(cluster.ctx, EventPollQuery{Nodes: []string{"second"}, Cursor: start.Cursor}); err != nil || len(polled.Events) != 2 {
		t.Fatal("poll of one machine", polled, err)
	}
	// maxAge moves the start forward and says so.
	time.Sleep(1100 * time.Millisecond)
	recent := 0
	for {
		began := time.Now()
		last := cluster.emit(t, "second", "a.new", 10+recent)
		recent++
		polled, err := cluster.c.EventsPoll(cluster.ctx, EventPollQuery{Nodes: []string{"second"}, Cursor: start.Cursor, MaxAge: time.Second})
		if err == nil && polled.Truncated && len(polled.Events) == 0 && time.Since(began) > time.Second && recent < 10 {
			continue // On a busy machine the new event was too old by then as well.
		}
		if err != nil || !polled.Truncated || len(polled.Events) != 1 || polled.Events[0].ID != last.ID {
			t.Fatal("poll with an age limit", polled, err)
		}
		break
	}
	if polled, err := cluster.c.EventsPoll(cluster.ctx, EventPollQuery{Nodes: []string{"second"}, Cursor: start.Cursor, MaxAge: time.Hour}); err != nil || polled.Truncated || len(polled.Events) != 2+recent {
		t.Fatal("poll within the age limit", polled, err)
	}

	// The whole fleet stays readable while one machine is away, and that
	// machine's position stays in the cursor.
	if err := cluster.workers["second"].Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.c.EventsPoll(cluster.ctx, EventPollQuery{Nodes: []string{"second"}, Cursor: start.Cursor}); err == nil {
		t.Fatal("polling a named machine that is offline succeeded")
	}
	waitFor(t, func() bool {
		var nodes []model.Node
		return cluster.c.Call(cluster.ctx, "", "nodes.list", map[string]any{}, &nodes) == nil && slices.ContainsFunc(nodes, func(n model.Node) bool { return !n.Online })
	})
	polled, err := cluster.c.EventsPoll(cluster.ctx, EventPollQuery{Cursor: cursor})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := decodeEventPositions(cursor)
	now, _ := decodeEventPositions(polled.Cursor)
	second := cluster.workers["second"].Identity.ID
	if now.nodes[second] != before.nodes[second] || now.nodes[second].Epoch == "" {
		t.Fatal("the missing machine lost its position", before, now)
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !condition(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
	}
}

// eventStub is a local node API in front of machines that answer as told.
type eventStub struct {
	mu       sync.Mutex
	machines []model.Node
	// answer returns a result or an error for a call. Nil results fall back to
	// a description with event support.
	answer func(node, method string, q model.EventReadRequest) (any, error)
	calls  map[string]int // By "node method".
}

func (s *eventStub) client(t *testing.T) Client {
	t.Helper()
	s.calls = map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call model.APICall
		var q model.EventReadRequest
		_ = json.NewDecoder(r.Body).Decode(&call)
		_ = json.Unmarshal(call.Params, &q)
		s.mu.Lock()
		machines := slices.Clone(s.machines)
		s.mu.Unlock()
		if call.Method == "nodes.list" {
			_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON(machines)})
			return
		}
		name := call.Target
		for _, machine := range machines {
			if machine.ID == call.Target {
				name = machine.Name
			}
		}
		s.mu.Lock()
		s.calls[name+" "+call.Method]++
		s.mu.Unlock()
		result, err := s.answer(name, call.Method, q)
		if err != nil {
			_ = json.NewEncoder(w).Encode(model.ErrorResponse(err))
			return
		}
		if result == nil {
			result = json.RawMessage(`{"events":{"protocol":1,"methods":["events.read"]}}`)
		}
		_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON(result)})
	}))
	t.Cleanup(api.Close)
	return (Client{URL: api.URL}).WithLifetime(t.Context())
}

func (s *eventStub) count(call string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[call]
}

func stubMachines(names ...string) []model.Node {
	var nodes []model.Node
	for i, name := range names {
		nodes = append(nodes, model.Node{ID: fmt.Sprintf("%064x", i+1), Name: name, Online: true})
	}
	return nodes
}

func stubPage(seq uint64) model.EventReadResult {
	return model.EventReadResult{Events: []model.Event{}, Epoch: "e", Cursor: model.EventCursor{Epoch: "e", Seq: seq}.String(), Head: seq}
}

// An older machine would run a provider that happens to be called events.read,
// so an observation must not ask it for that.
func TestEventReadOnlyCallsNodesWithEvents(t *testing.T) {
	t.Parallel()
	machines := stubMachines("old", "new", "later")
	stub := &eventStub{machines: machines, answer: func(node, method string, _ model.EventReadRequest) (any, error) {
		if method == model.EventsRead {
			return stubPage(1), nil
		}
		if node == "new" {
			return nil, nil
		}
		return map[string]any{"capabilities": []string{}}, nil
	}}
	c := stub.client(t)
	poll, err := c.EventsPoll(t.Context(), EventPollQuery{})
	if err != nil || poll.Coverage != (EventCoverage{Read: 1, Unsupported: 2}) {
		t.Fatal(poll, err)
	}
	for _, nodes := range [][]string{{"old"}, {"new", "old"}} {
		var failed *eventReadError
		if _, err := c.EventsPoll(t.Context(), EventPollQuery{Nodes: nodes}); !errors.As(err, &failed) || !failed.unsupported || !strings.Contains(err.Error(), "old does not support events") {
			t.Fatal(nodes, err)
		}
		if _, err := c.EventsFollow(t.Context(), EventFollowQuery{Nodes: nodes}, func(EventUpdate) error { return nil }); !errors.As(err, &failed) || !failed.unsupported {
			t.Fatal(nodes, err)
		}
	}
	if stub.count("old events.read")+stub.count("later events.read") != 0 || stub.count("old node.describe") != 1 || stub.count("new node.describe") != 1 {
		t.Fatal("calls", stub.calls)
	}
	// Other software on a machine is looked at again.
	stub.mu.Lock()
	stub.machines[2].Software.Version = "next"
	stub.mu.Unlock()
	if _, err := c.EventsPoll(t.Context(), EventPollQuery{}); err != nil || stub.count("later node.describe") != 2 || stub.count("old node.describe") != 1 {
		t.Fatal("calls after an upgrade", stub.calls, err)
	}
}

func TestEventReadErrorsAreDefinitiveOrNot(t *testing.T) {
	t.Parallel()
	refused := func(code string) error {
		return &model.RPCError{Code: code, Outcome: model.OutcomeNotAccepted, Message: code}
	}
	for name, test := range map[string]struct {
		err    error
		denied bool
		code   int64
	}{
		"fleet lock":             {refused(model.FleetVaultDenied), true, mcpEventsForbidden},
		"fleet lock unavailable": {refused(model.FleetVaultUnavailable), false, -32603},
		"not shared":             {refused(model.EventsNotShared), true, mcpEventsForbidden},
		"allow":                  {refused(model.EventNotAuthorized), true, mcpEventsForbidden},
		"grant refused":          {errors.New("caller is not authorized for access.grant"), true, mcpEventsForbidden},
		"offline":                {errors.New("node first is offline"), false, -32603},
		"timeout":                {context.DeadlineExceeded, false, -32603},
		"closing":                {errors.New("node is closing"), false, -32603},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stub := &eventStub{machines: stubMachines("first", "second"), answer: func(_, method string, _ model.EventReadRequest) (any, error) {
				if method == model.EventsRead {
					return nil, test.err
				}
				return nil, nil
			}}
			c := stub.client(t)
			// Named or not, a poll that reads nothing says so.
			for _, nodes := range [][]string{{"first"}, nil} {
				poll, err := c.EventsPoll(t.Context(), EventPollQuery{Nodes: nodes})
				if nodes == nil && test.err.Error() == model.EventsNotShared {
					// A worker simply does not see machines that share nothing.
					if err != nil || poll.Coverage.NotShared != 2 {
						t.Fatal(poll, err)
					}
					continue
				}
				var failed *eventReadError
				if !errors.As(err, &failed) || failed.definitive() != test.denied || mcpEventsFailure(err).Code != test.code {
					t.Fatalf("%v: %v, %+v", nodes, err, mcpEventsFailure(err))
				}
				if len(poll.Events) != 0 || poll.Cursor != "" {
					t.Fatal("failed poll returned a position", poll)
				}
			}
			// Nor may a strict follower start.
			_, err := c.EventsFollow(t.Context(), EventFollowQuery{Nodes: []string{"first"}, Strict: true}, func(u EventUpdate) error {
				t.Errorf("update before a successful read: %+v", u)
				return nil
			})
			if err == nil || mcpEventsFailure(err).Code != test.code {
				t.Fatal(err)
			}
		})
	}
}

func TestEventsFollowEndsWhenEverythingIsDenied(t *testing.T) {
	t.Parallel()
	var denied atomic.Bool
	stub := &eventStub{machines: stubMachines("first", "second", "old"), answer: func(node, method string, _ model.EventReadRequest) (any, error) {
		switch {
		case method != model.EventsRead && node == "old":
			return map[string]any{}, nil
		case method != model.EventsRead:
			return nil, nil
		case denied.Load():
			return nil, &model.RPCError{Code: model.FleetVaultDenied, Outcome: model.OutcomeNotAccepted, Message: "locked"}
		}
		return stubPage(1), nil
	}}
	f := follow(t, t.Context(), stub.client(t), EventFollowQuery{})
	if u, _ := f.next(EventsReady, promptly); u.Coverage != (EventCoverage{Read: 2, Unsupported: 1}) || !strings.Contains(u.Coverage.String(), "2 of 3 machines, 1 without event support") {
		t.Fatal(u.Coverage)
	}
	denied.Store(true)
	select {
	case <-f.done:
		if !eventDenied(f.err) {
			t.Fatal(f.err)
		}
	case <-time.After(promptly):
		t.Fatal("following went on without any permission")
	}
}

// Events may be missing when a source gives its first position late and no
// longer holds everything since following began.
func TestEventReadReportsGapsAtTheStart(t *testing.T) {
	t.Parallel()
	const beyondRetention = (model.MaxEventReadAgeSeconds + 3600) * time.Second
	sourceNow := time.Now().UTC()
	event := func(seq uint64, age time.Duration) model.Event {
		return model.Event{Seq: seq, ID: fmt.Sprint(seq), Type: "a", Time: sourceNow.Add(-age), Source: fmt.Sprintf("%064x", 1), Origin: "api"}
	}
	for name, test := range map[string]struct {
		retained  []model.Event
		head      uint64
		since     time.Duration
		maxAge    time.Duration
		position  string
		events    int
		truncated bool
	}{
		"never emitted":           {since: time.Hour},
		"whole log":               {retained: []model.Event{event(1, time.Minute), event(2, 0)}, head: 2, since: time.Hour, events: 2},
		"older event retained":    {retained: []model.Event{event(7, 2*time.Hour), event(8, 0)}, head: 8, since: time.Hour, events: 1},
		"older events evicted":    {retained: []model.Event{event(7, time.Minute), event(8, 0)}, head: 8, since: time.Hour, events: 2, truncated: true},
		"away beyond retention":   {retained: []model.Event{event(7, time.Minute)}, head: 7, since: beyondRetention, events: 1, truncated: true},
		"emptied by age":          {head: 7, since: beyondRetention, truncated: true},
		"empty but within age":    {head: 7, since: time.Hour},
		"age limit":               {retained: []model.Event{event(7, time.Minute), event(8, 5*time.Second)}, head: 8, since: time.Hour, position: "e:6", maxAge: 30 * time.Second, events: 1, truncated: true},
		"age limit not reached":   {retained: []model.Event{event(7, time.Minute), event(8, 5*time.Second)}, head: 8, since: time.Hour, position: "e:6", maxAge: 2 * time.Minute, events: 2},
		"fraction rounds down":    {retained: []model.Event{event(7, 1800*time.Millisecond)}, head: 7, since: time.Hour, position: "e:6", maxAge: 1900 * time.Millisecond, truncated: true},
		"less than a second":      {retained: []model.Event{event(7, 0)}, head: 7, since: time.Hour, position: "e:6", maxAge: 999 * time.Millisecond, truncated: true},
		"no age at all":           {retained: []model.Event{event(7, 0)}, head: 7, since: time.Hour, position: "e:6", maxAge: time.Nanosecond, truncated: true},
		"no age, nothing skipped": {retained: []model.Event{event(7, 0)}, head: 7, since: time.Hour, position: "e:7", maxAge: time.Nanosecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stub := &eventStub{machines: stubMachines("first"), answer: func(_, method string, q model.EventReadRequest) (any, error) {
				if method != model.EventsRead {
					return nil, nil
				}
				page := stubPage(test.head)
				position, _ := model.ParseEventCursor(q.Cursor)
				if q.Cursor == "" && q.MaxAgeSeconds == 0 {
					return page, nil
				}
				for _, event := range test.retained {
					if event.Seq <= position.Seq || q.MaxAgeSeconds != 0 && sourceNow.Sub(event.Time) > time.Duration(q.MaxAgeSeconds)*time.Second {
						continue
					}
					if len(page.Events) == q.Limit {
						page.HasMore, page.Cursor = true, model.EventCursor{Epoch: "e", Seq: page.Events[q.Limit-1].Seq}.String()
						break
					}
					page.Events = append(page.Events, event)
				}
				return page, nil
			}}
			positions := eventPositions{since: time.Now().Add(-test.since), nodes: map[string]model.EventCursor{}}
			if test.position != "" {
				positions.nodes[stub.machines[0].ID], _ = model.ParseEventCursor(test.position)
			}
			c := stub.client(t)
			poll, err := c.EventsPoll(t.Context(), EventPollQuery{Nodes: []string{"first"}, Cursor: positions.encode(), MaxAge: test.maxAge})
			if err != nil || len(poll.Events) != test.events || poll.Truncated != test.truncated {
				t.Fatalf("%d events, truncated %v, %v", len(poll.Events), poll.Truncated, err)
			}
			// Continuing from the result finds nothing it left out.
			again, err := c.EventsPoll(t.Context(), EventPollQuery{Nodes: []string{"first"}, Cursor: poll.Cursor})
			if err != nil || len(again.Events) != 0 || again.Truncated {
				t.Fatal("second poll", again, err)
			}
		})
	}
}

// lockEventFleet turns the fleet lock on through the console, as its owner does
// in a browser, and returns a function that adds an allowance for the account.
func lockEventFleet(t *testing.T, cluster *eventCluster) func(machines ...string) {
	t.Helper()
	account := cluster.c.routing.cfg.Gateway.Key
	var cookie *http.Cookie
	csrf, revision := "", 0
	do := func(method, path string, body map[string]any, result any) {
		t.Helper()
		request, err := http.NewRequestWithContext(cluster.ctx, method, cluster.gateway+path, bytes.NewReader(model.JSON(body)))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Origin", cluster.gateway)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-CSRF-Token", csrf)
		if cookie != nil {
			request.AddCookie(cookie)
		} else {
			request.Header.Set("Authorization", "Bearer "+account)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode >= 300 {
			t.Fatal(method, path, response.Status)
		}
		if result != nil {
			if err := json.NewDecoder(response.Body).Decode(result); err != nil {
				t.Fatal(err)
			}
		}
		if cookies := response.Cookies(); cookie == nil && len(cookies) != 0 {
			cookie = cookies[0]
		}
	}
	const password = "a separate browser password"
	do("PUT", "/v1/console/password", map[string]any{"password": password}, nil)
	var session struct{ CSRF string }
	do("POST", "/console/api/login", map[string]any{"username": "@operator", "password": password}, &session)
	csrf = session.CSRF
	policy := func(method, path string, body map[string]any) {
		t.Helper()
		body["revision"] = revision
		revision++
		do(method, "/console/api/fleet/vault"+path, body, nil)
	}
	policy("PUT", "", map[string]any{"enabled": true})
	return func(machines ...string) {
		t.Helper()
		policy("POST", "/allowances", map[string]any{"keyId": "superuser", "machineIds": machines})
	}
}

// Nobody answers for a worker's own discovery while the fleet is locked, so the
// share has to be enough for a follow and a poll through a worker's local API.
func TestEventsThroughLocalAPIInLockedFleet(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "source", "consumer", "silent")
	source, consumer := cluster.workers["source"], cluster.workers["consumer"]
	allow := lockEventFleet(t, cluster)
	allow(source.Identity.ID, consumer.Identity.ID)
	if _, err := cluster.c.Events().Share(cluster.ctx, "source", model.EventShare{ID: "vpn", Types: []string{"vpn.*"}, Readers: []string{"consumer"}}); err != nil {
		t.Fatal(err)
	}
	local := (Client{URL: localEventAPI(t, consumer), Token: consumer.Config.Token}).WithLifetime(cluster.ctx)
	if err := local.Call(cluster.ctx, "source", "node.describe", map[string]any{}, nil); !eventDenied(err) {
		t.Fatal("the lock does not cover discovery, so this test shows nothing", err)
	}
	start, err := local.EventsPoll(cluster.ctx, EventPollQuery{Nodes: []string{"source"}})
	if err != nil {
		t.Fatal("fresh poll", err)
	}
	f := follow(t, cluster.ctx, local, EventFollowQuery{Nodes: []string{"source"}, Strict: true})
	f.next(EventsReady, 20*time.Second)
	cluster.emit(t, "source", "backup.done", 1)
	event := cluster.emit(t, "source", "vpn.up", 2)
	f.event(event, promptly)
	if poll, err := local.EventsPoll(cluster.ctx, EventPollQuery{Nodes: []string{"source"}, Cursor: start.Cursor}); err != nil || len(poll.Events) != 1 || poll.Events[0].ID != event.ID {
		t.Fatal("poll", poll, err)
	}
	// The fleet's other machine is refused by the lock, and that is all.
	if poll, err := local.EventsPoll(cluster.ctx, EventPollQuery{}); err != nil || poll.Coverage != (EventCoverage{Read: 2, Unreadable: 1}) {
		t.Fatal("fleet poll", poll, err)
	}
	if _, err := local.EventsPoll(cluster.ctx, EventPollQuery{Nodes: []string{"silent"}}); !eventDenied(err) {
		t.Fatal("machine outside the allowance", err)
	}
	// What a worker had to assume is no evidence for an account client, whose
	// requests an older node would run.
	local.eventSupport.mu.Lock()
	record := local.eventSupport.nodes[source.Identity.ID]
	local.eventSupport.mu.Unlock()
	if !record.supported || !record.assumed {
		t.Fatal("the decision was not cached as an assumption", record)
	}
	node := eventNode{id: source.Identity.ID, software: record.software}
	if _, known := local.eventSupport.get(node, false); known {
		t.Fatal("an assumption counts for the account route")
	}
	if supported, known := local.eventSupport.get(node, true); !supported || !known {
		t.Fatal("a worker asks again for every read")
	}
}

// The account route has nothing to fall back on when a node does not describe
// itself.
func TestEventReadNeedsADescriptionFromTheAccountRoute(t *testing.T) {
	t.Parallel()
	stub := &eventStub{machines: stubMachines("first"), answer: func(_, method string, _ model.EventReadRequest) (any, error) {
		if method == model.EventsRead {
			return stubPage(1), nil
		}
		return nil, &model.RPCError{Code: model.FleetVaultDenied, Outcome: model.OutcomeNotAccepted, Message: "locked"}
	}}
	c := stub.client(t)
	node := newEventNode(stub.machines[0])
	if _, err := c.newEventReader(false, nil, time.Now()).now(t.Context(), node); !eventDenied(err) || stub.count("first events.read") != 0 {
		t.Fatal(err, stub.calls)
	}
	if _, err := c.newEventReader(true, nil, time.Now()).now(t.Context(), node); err != nil || stub.count("first events.read") != 1 {
		t.Fatal(err, stub.calls)
	}
	if _, err := c.newEventReader(false, nil, time.Now()).now(t.Context(), node); !eventDenied(err) || stub.count("first events.read") != 1 {
		t.Fatal("relied on a worker's assumption", err, stub.calls)
	}
}

// The limit counts machines whose events are read, not the size of the fleet.
func TestEventMachineLimit(t *testing.T) {
	t.Parallel()
	for _, extra := range []int{0, 1} {
		var names []string
		for i := range MaxFollowedEventNodes + extra {
			names = append(names, fmt.Sprintf("new-%d", i))
		}
		for i := range 40 {
			names = append(names, fmt.Sprintf("old-%d", i), fmt.Sprintf("off-%d", i), fmt.Sprintf("system-%d", i))
		}
		stub := &eventStub{machines: stubMachines(names...), answer: func(node, method string, _ model.EventReadRequest) (any, error) {
			if method == model.EventsRead {
				return stubPage(1), nil
			}
			if strings.HasPrefix(node, "old") {
				return map[string]any{}, nil
			}
			return nil, nil
		}}
		for i := range stub.machines {
			stub.machines[i].Online = !strings.HasPrefix(stub.machines[i].Name, "off")
			stub.machines[i].InstructionOnly = strings.HasPrefix(stub.machines[i].Name, "system")
		}
		c := stub.client(t)
		poll, err := c.EventsPoll(t.Context(), EventPollQuery{})
		if extra != 0 {
			failure := mcpEventsFailure(err)
			if !errors.Is(err, ErrTooManyEventNodes) || failure.Code != mcpEventsResourceExhausted || !strings.Contains(string(failure.Data), `"limit":"machines","max":256`) {
				t.Fatal(err, failure)
			}
			if _, err := c.EventsFollow(t.Context(), EventFollowQuery{}, func(EventUpdate) error { return errors.New("started") }); !errors.Is(err, ErrTooManyEventNodes) {
				t.Fatal(err)
			}
			continue
		}
		want := EventCoverage{Read: MaxFollowedEventNodes, Offline: 40, Unsupported: 40}
		if err != nil || poll.Coverage != want || !ValidEventCursor(poll.Cursor) {
			t.Fatal(poll.Coverage, err)
		}
		stop := errors.New("stop")
		if _, err := c.EventsFollow(t.Context(), EventFollowQuery{}, func(u EventUpdate) error {
			if u.Kind != EventsReady || u.Coverage != want {
				t.Error(u.Kind, u.Coverage)
			}
			return stop
		}); !errors.Is(err, stop) {
			t.Fatal(err)
		}
	}
}

func testEventFollow(types ...string) *eventFollow {
	return &eventFollow{
		fleet: true, q: EventFollowQuery{Types: types}, sources: map[string]*eventSource{}, retained: map[string]retainedPosition{},
		companions: map[string]bool{}, hints: newEventHints(), reader: eventReader{since: time.Now()},
	}
}

// A hint says that a machine has events, not that this client may now read
// them. Only a machine that came back or changed is tried before its time.
func TestEventHintsKeepRetryDeadlines(t *testing.T) {
	now := time.Now()
	machines := stubMachines("first", "system")
	machines[0].LastSeen, machines[1].InstructionOnly = now.Add(-time.Hour), true
	id := machines[0].ID
	for name, err := range map[string]*eventReadError{"denied": {denied: true}, "unsupported": {unsupported: true}, "failed": {}} {
		f := testEventFollow()
		f.ready, f.listed, f.directoryDue = true, now, now.Add(eventDirectoryInterval)
		f.update = func(EventUpdate) error { return nil }
		f.adopt(machines, now)
		source := f.sources[id]
		source.begun, source.started = true, now
		f.sources["other"] = &eventSource{} // One more, so that nothing ends.
		err.err = errors.New("refused")
		if err := f.fail(t.Context(), source, err, now); err != nil {
			t.Fatal(err)
		}
		due := source.due
		if due.Before(now.Add(eventBackoffMin)) {
			t.Fatal(name, "retry", due.Sub(now))
		}
		for range 3 {
			f.hints.add(id, model.EventHint{Epoch: "e", Seq: 9})
			f.receiveHints(now)
		}
		if !source.due.Equal(due) || !f.directoryDue.Equal(now.Add(eventDirectoryRetry)) {
			t.Error(name, "a hint moved the retry, or did not ask the directory", source.due.Sub(due))
		}
		f.directoryDue = now.Add(eventDirectoryInterval)
		f.hints.add(id, model.EventHint{Epoch: "e", Seq: 10})
		f.hints.add(machines[1].ID, model.EventHint{Epoch: "e", Seq: 1})
		f.receiveHints(now)
		if !f.directoryDue.Equal(now.Add(eventDirectoryInterval)) {
			t.Error(name, "every hint lists the fleet again")
		}
		if f.adopt(machines, now); !source.due.Equal(due) {
			t.Error(name, "an unchanged listing moved the retry")
		}
		for _, change := range []func(*model.Node){
			func(n *model.Node) { n.LastSeen = now }, func(n *model.Node) { n.Software.Version = "next" },
		} {
			source.due = due
			changed := slices.Clone(machines)
			change(&changed[0])
			if f.adopt(changed, now); !source.due.Equal(now) {
				t.Error(name, "a machine that came back still waits")
			}
			f.adopt(machines, now)
		}
	}
}

func TestEventFollowBoundsRetainedPositions(t *testing.T) {
	f := testEventFollow()
	now := time.Now()
	// Machines come and go for as long as the follower lives.
	for i := range 3 * MaxFollowedEventNodes {
		machine := model.Node{ID: fmt.Sprintf("%064x", i+1), Name: fmt.Sprint(i), Online: true}
		at := now.Add(time.Duration(i) * time.Second)
		f.adopt([]model.Node{machine}, at)
		source := f.sources[machine.ID]
		source.begun, source.position, source.used = true, model.EventCursor{Epoch: "e", Seq: uint64(i + 1)}, at
	}
	last := 3 * MaxFollowedEventNodes
	if len(f.sources) != 1 || len(f.retained) != MaxFollowedEventNodes {
		t.Fatal("positions", len(f.sources), len(f.retained))
	}
	positions, err := decodeEventPositions(f.cursor())
	if err != nil || len(positions.nodes) != MaxFollowedEventNodes {
		t.Fatal(err, len(positions.nodes))
	}
	// The one being read and those missing for the shortest time are kept.
	for i := last; i > last-MaxFollowedEventNodes; i-- {
		if positions.nodes[fmt.Sprintf("%064x", i)].Seq != uint64(i) {
			t.Fatal("lost position", i)
		}
	}
	// One that returns takes its place again, a forgotten one starts without.
	kept, forgotten := fmt.Sprintf("%064x", last-5), fmt.Sprintf("%064x", 1)
	f.adopt([]model.Node{{ID: kept, Online: true}, {ID: forgotten, Online: true}}, now)
	if f.sources[kept].position.Seq != uint64(last-5) || f.sources[forgotten].position.Epoch != "" {
		t.Fatal(f.sources[kept].position, f.sources[forgotten].position)
	}
}

func TestEventHintsMergeWithoutLosingNews(t *testing.T) {
	h := newEventHints()
	h.add("a", model.EventHint{Epoch: "e", Seq: 5, Types: []string{"x"}})
	h.add("a", model.EventHint{Epoch: "e", Seq: 4, Types: []string{"y"}})
	h.add("b", model.EventHint{Epoch: "e", Seq: 1, Types: []string{"x"}})
	h.add("b", model.EventHint{Epoch: "f", Seq: 1})
	latest, all := h.take()
	if all || latest["a"].Seq != 5 || !slices.Equal(latest["a"].Types, []string{"x", "y"}) || latest["b"].Epoch != "" || latest["b"].Types != nil {
		t.Fatal(latest, all)
	}
	if (model.EventCursor{Epoch: "f", Seq: 9}).Reached(latest["b"].Epoch, latest["b"].Seq) {
		t.Fatal("hints of two logs look already read")
	}
	for i := range maxEventHintSources + 1 {
		h.add(fmt.Sprint(i), model.EventHint{Epoch: "e", Seq: 1})
	}
	if latest, all = h.take(); !all || len(latest) != maxEventHintSources {
		t.Fatal("unbounded hints", len(latest), all)
	}
}

// One machine that does not answer must not hold back the others, nor may its
// late answer hide what happened in between.
func TestEventsFollowStartsWithoutSlowMachine(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	release := make(chan struct{})
	requests := make(chan model.EventReadRequest, 64)
	event := func(source string, seq uint64) model.Event {
		return model.Event{Seq: seq, ID: fmt.Sprint(seq), Type: "a", Time: time.Now().UTC(), Source: source, Origin: "api"}
	}
	var slowReads, fastReads atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call model.APICall
		_ = json.NewDecoder(r.Body).Decode(&call)
		var q model.EventReadRequest
		_ = json.Unmarshal(call.Params, &q)
		var result any
		switch {
		case call.Method == "nodes.list":
			result = []model.Node{{ID: eventSourceID, Name: "slow", Online: true}, {ID: eventOtherID, Name: "fast", Online: true}}
		case call.Method == "node.describe":
			result = json.RawMessage(`{"events":{"protocol":1,"methods":["events.read"]}}`)
		case call.Target == eventSourceID && q.Limit == 1 && q.MaxAgeSeconds != 0 && slowReads.Load() >= 2:
			// Looks for what the source retains from before the follow.
			page := model.EventReadResult{Events: []model.Event{event(eventSourceID, 5)}, Epoch: "s", Cursor: "s:5", Head: 5}
			page.Events[0].Seq, page.Events[0].ID = 1, "1"
			result = page
		case call.Target == eventSourceID:
			requests <- q
			page := model.EventReadResult{Events: []model.Event{}, Epoch: "s", Cursor: "s:5", Head: 5}
			switch slowReads.Add(1) {
			case 1:
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			case 2:
				page.Events = append(page.Events, event(eventSourceID, 5))
			default:
				<-r.Context().Done()
				return
			}
			result = page
		default:
			page := model.EventReadResult{Events: []model.Event{}, Epoch: "f", Cursor: "f:1", Head: 1}
			switch fastReads.Add(1) {
			case 1:
			case 2:
				page.Events, page.Cursor, page.Head = append(page.Events, event(eventOtherID, 2)), "f:2", 2
			default:
				<-r.Context().Done()
				return
			}
			result = page
		}
		_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON(result)})
	}))
	t.Cleanup(api.Close)
	f := follow(t, ctx, Client{URL: api.URL}, EventFollowQuery{})
	f.next(EventsReady, eventReadyTimeout+5*time.Second)
	f.event(event(eventOtherID, 2), promptly)
	if first := <-requests; first.Cursor != "" || first.MaxAgeSeconds != 0 {
		t.Fatal("first read", first)
	}
	close(release)
	f.event(event(eventSourceID, 5), promptly)
	if second := <-requests; second.Cursor != "" || second.MaxAgeSeconds < int(eventReadyTimeout/time.Second) {
		t.Fatal("the late position replaced the start of the follow", second)
	}
	if third := <-requests; third.Cursor != "s:5" || third.WaitSeconds == 0 {
		t.Fatal("read after catching up", third)
	}
}
