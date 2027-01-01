package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
)

// namedFeedProvider ends with its own name, which shows whose task was read.
type namedFeedProvider struct {
	logFeedProvider
	name string
}

func (p namedFeedProvider) Run(ctx context.Context, args json.RawMessage, e node.Execution) (any, error) {
	if _, err := p.logFeedProvider.Run(ctx, args, e); err != nil {
		return nil, err
	}
	return p.name, nil
}

// Two machines hold a task with the same ID, and during the wait the name of the
// first one passes to the second. Every reader stays with the first machine, also
// when it has to connect again.
func TestObservingATaskSurvivesARename(t *testing.T) {
	t.Parallel()
	const token, account = "pin-test-token-1234567890123", "pin-test-account-key-12345678901234567890"
	g, err := gateway.New(t.TempDir(), token, gateway.Options{SuperuserKey: account})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	s := httptest.NewServer(g.Handler())
	t.Cleanup(s.Close)
	feeds := map[string]chan []byte{"first": make(chan []byte), "second": make(chan []byte)}
	ids := map[string]string{}
	for name, feed := range feeds {
		w, err := node.New(node.Config{Name: name, Gateway: s.URL, Token: token, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = w.Close() })
		if err := w.Register(namedFeedProvider{logFeedProvider{chunks: feed}, name}); err != nil {
			t.Fatal(err)
		}
		if err := w.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		ids[name] = w.Identity.ID
	}
	proxy := newCutProxy(t, s.Listener.Addr().String())
	c := (Client{}).WithStandalone(t.Context(), StandaloneConfig{Gateway: Admin{URL: "http://" + proxy.listener.Addr().String(), Key: account}, StateDir: t.TempDir(), RelayOnly: true, AccountRouting: true})
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	spec := model.TaskSpec{ID: "shared", Capability: "test.logfeed"}
	if _, err := c.StartTask(ctx, "second", spec, nil); err != nil {
		t.Fatal(err)
	}
	submission, err := c.PinSubmission(ctx, "first")
	if err != nil {
		t.Fatal(err)
	}
	var accepted model.Task
	if _, err := c.StartTask(submission, "first", spec, &accepted); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		result string
		err    error
	}
	resultOf := func(task model.Task, err error) outcome { return outcome{string(task.Result), err} }
	submitted, plain := &countingWriter{notify: make(chan struct{}, 1)}, &countingWriter{notify: make(chan struct{}, 1)}
	readers := map[string]func() outcome{
		"wait after submission": func() outcome { return resultOf(c.WaitSubmitted(submission, "first", accepted)) },
		"follow after submission": func() outcome {
			task, _, err := c.FollowSubmitted(submission, "first", accepted, submitted)
			return resultOf(task, err)
		},
		"wait":   func() outcome { return resultOf(c.Wait(ctx, "first", "shared")) },
		"follow": func() outcome { return outcome{`"first"`, c.FollowLogs(ctx, "first", "shared", 0, plain)} },
	}
	results := map[string]chan outcome{}
	for name, read := range readers {
		result := make(chan outcome, 1)
		results[name] = result
		go func() { result <- read() }()
	}
	feeds["first"] <- []byte("before ")
	<-submitted.notify
	<-plain.notify
	time.Sleep(250 * time.Millisecond) // Lets the waits reach their blocking reads.

	admin := Admin{URL: s.URL, Key: account}
	if err := admin.RenameMachine(ctx, ids["first"], "retired"); err != nil {
		t.Fatal(err)
	}
	if err := admin.RenameMachine(ctx, ids["second"], "first"); err != nil {
		t.Fatal(err)
	}
	// Whoever asks the machine now called "first" gets a finished task.
	close(feeds["second"])
	for {
		var task model.Task
		err := c.Call(ctx, "first", "tasks.get", map[string]any{"id": "shared", "waitSeconds": 1}, &task)
		if err == nil && string(task.Result) == `"second"` {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("the name still means the first machine: %+v, %v", task, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	proxy.set(true)
	time.Sleep(200 * time.Millisecond)
	proxy.set(false)
	feeds["first"] <- []byte("after")
	close(feeds["first"])
	for name, result := range results {
		if got := <-result; got.err != nil || got.result != `"first"` {
			t.Errorf("%s ended with %s: %v", name, got.result, got.err)
		}
	}
	for _, log := range []*countingWriter{submitted, plain} {
		if got := log.b.String(); got != "before after" {
			t.Errorf("followed log is %q", got)
		}
	}
	// Errors show the name that the caller used.
	if err := c.Call(withTargetPin(ctx, "gone", strings.Repeat("0", machineIDLength)), "gone", "tasks.get", map[string]any{"id": "shared"}, nil); err == nil || !strings.Contains(err.Error(), `"gone"`) {
		t.Errorf("the error hides the name: %v", err)
	}
}

func TestPinTarget(t *testing.T) {
	t.Parallel()
	described := 0
	var refuse error
	worker := &fakeTaskWorker{t: t, answer: func(_ context.Context, call model.APICall) (any, error) {
		return map[string]string{"target": call.Target}, nil
	}}
	peer := vaultPeerFunc(func(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, error) {
		if op == VaultOpMachines {
			described++
			if refuse != nil {
				return nil, refuse
			}
		}
		return worker.Do(ctx, op, params)
	})
	v, err := NewVault(peer)
	if err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context, target string) string {
		t.Helper()
		var got struct{ Target string }
		if err := v.Call(ctx, target, "tasks.get", nil, &got); err != nil {
			t.Fatal(err)
		}
		return got.Target
	}
	ctx, err := v.PinTarget(t.Context(), "worker")
	if err != nil || read(ctx, "worker") != testWorkerID || read(ctx, "other") != "other" || read(t.Context(), "worker") != "worker" {
		t.Fatal("the pin applies to the wrong calls", err)
	}
	if _, err := v.PinTarget(ctx, "worker"); err != nil || described != 1 {
		t.Fatalf("resolved a pinned name %d times, %v", described, err)
	}
	for _, target := range []string{"", testWorkerID} {
		if ctx, err := v.PinTarget(t.Context(), target); err != nil || read(ctx, target) != target || described != 1 {
			t.Fatalf("%q: resolved %d times, %v", target, described, err)
		}
	}
	// Nothing was submitted, whatever became of the lookup.
	refuse = errors.New("connection lost")
	_, err = v.PinSubmission(t.Context(), "worker")
	if rpc := model.OperationError(err, "unknown"); err == nil || rpc.Outcome != "not_sent" || !strings.Contains(rpc.Message, "nothing was submitted") {
		t.Fatalf("lookup failure: %v", err)
	}
	refuse = &model.RPCError{Code: VaultApprovalRequired, Outcome: "not_sent", Message: "code WXYZ-1234"}
	if _, err = v.PinSubmission(t.Context(), "worker"); !VaultAuthorizationError(err) {
		t.Fatalf("lost the approval request: %v", err)
	}
}

type vaultPeerFunc func(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, error)

func (f vaultPeerFunc) Do(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, error) {
	return f(ctx, op, params)
}

// The local API has no directory call for one name, so the machine is asked. A
// machine that refuses is still reached by its name.
func TestPinTargetThroughTheLocalAPI(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, description, want string }{
		{"current", `{"id":"` + testWorkerID + `"}`, testWorkerID},
		{"without an ID", `{}`, "worker"},
		{"unknown ID format", `{"id":"worker-1"}`, "worker"},
	} {
		c := describedBy(t, tc.description)
		ctx, err := c.PinTarget(t.Context(), "worker")
		if err != nil || pinnedTarget(ctx, "worker") != tc.want {
			t.Errorf("%s: pinned %q, %v", tc.name, pinnedTarget(ctx, "worker"), err)
		}
	}
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(model.Response{Error: "access denied"})
	}))
	t.Cleanup(refusing.Close)
	ctx, err := Client{URL: refusing.URL}.PinTarget(t.Context(), "worker")
	if err != nil || pinnedTarget(ctx, "worker") != "worker" {
		t.Errorf("refused: pinned %q, %v", pinnedTarget(ctx, "worker"), err)
	}
	api := httptest.NewServer(http.NotFoundHandler())
	api.Close()
	ctx, err = Client{URL: api.URL}.PinSubmission(t.Context(), "worker")
	if err == nil || targetPinned(ctx, "worker") || model.OperationError(err, "unknown").Outcome != "not_sent" {
		t.Errorf("unreachable local API: %v", err)
	}
}

func TestDecodeTaskSpec(t *testing.T) {
	t.Parallel()
	spec, err := DecodeTaskSpec(json.RawMessage(`{"capability":"exec.run","timeoutSeconds":5,"args":{"command":"x","timeoutSecond":1},"outputs":["a"]} ` + "\n"))
	if err != nil || spec.TimeoutSeconds != 5 || !bytes.Contains(spec.Args, []byte("timeoutSecond")) {
		t.Fatalf("%+v, %v", spec, err)
	}
	for _, tc := range []struct{ raw, want string }{
		{`{"capability":"exec.run","timeoutSecond":5}`, "timeoutSecond"},
		{`{"capability":"exec.run","output":["a"]}`, "output"},
		{`{"capability":"exec.run","inputs":[{"artefact":{}}]}`, "artefact"},
		{`{"capability":"exec.run"} {"capability":"exec.run"}`, "follows"},
		{`{"capability":"exec.run"}}`, "follows"},
		{`[]`, "invalid task"},
		{``, "invalid task"},
	} {
		if _, err := DecodeTaskSpec(json.RawMessage(tc.raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.raw, err)
		}
	}
}
