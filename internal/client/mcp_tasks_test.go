package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeTaskWorker stands behind the regular MCP server as a local API and behind
// the Vault server as a broker, so one test covers both.
type fakeTaskWorker struct {
	t      *testing.T
	answer func(ctx context.Context, call model.APICall) (any, error)

	mu    sync.Mutex
	calls []model.APICall
}

func (f *fakeTaskWorker) call(ctx context.Context, call model.APICall) (json.RawMessage, error) {
	if call.Method == "node.describe" {
		return model.JSON(map[string]string{"id": testWorkerID}), nil
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	value, err := f.answer(ctx, call)
	if err != nil {
		return nil, err
	}
	return model.JSON(value), nil
}

func (f *fakeTaskWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var call model.APICall
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		f.t.Error(err)
		return
	}
	result, err := f.call(r.Context(), call)
	response := model.Response{Result: result}
	if err != nil {
		response = model.ErrorResponse(err)
	}
	_ = json.NewEncoder(w).Encode(response)
}

func (f *fakeTaskWorker) Do(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, error) {
	switch op {
	case VaultOpCheck:
		return json.RawMessage(`{"granted":true}`), nil
	case VaultOpMachines:
		return model.JSON([]map[string]string{{"id": testWorkerID, "name": "worker"}}), nil
	case VaultOpCall:
		var call VaultCall
		if err := json.Unmarshal(params, &call); err != nil {
			f.t.Error(err)
		}
		return f.call(ctx, model.APICall{Target: call.Target, Method: call.Method, Params: call.Params})
	}
	return nil, fmt.Errorf("unexpected operation %s", op)
}

// take returns the calls since the last take, without name resolution.
func (f *fakeTaskWorker) take() []model.APICall {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

func callMethods(calls []model.APICall) string {
	methods := make([]string, len(calls))
	for i, call := range calls {
		methods[i] = call.Method
	}
	return strings.Join(methods, " ")
}

// eachMCPServer runs a test against the regular and the Vault server.
func eachMCPServer(t *testing.T, answer func(ctx context.Context, call model.APICall) (any, error), run func(t *testing.T, worker *fakeTaskWorker, session *mcp.ClientSession)) {
	t.Helper()
	t.Run("regular", func(t *testing.T) {
		worker := &fakeTaskWorker{t: t, answer: answer}
		session, _ := connectProgress(t, t.Context(), worker, nil)
		run(t, worker, session)
	})
	t.Run("vault", func(t *testing.T) {
		worker := &fakeTaskWorker{t: t, answer: answer}
		run(t, worker, vaultSession(t, worker))
	})
}

type waitFailure struct {
	model.RPCError
	Result model.Task `json:"result"`
}

func toolFailure(t *testing.T, text string, isError bool) waitFailure {
	t.Helper()
	var failure waitFailure
	if err := json.Unmarshal([]byte(text), &failure); err != nil || !isError {
		t.Fatalf("expected a tool error, got %s: %v", text, err)
	}
	return failure
}

func TestMCPGenericTaskStartKeepsAReconcilableID(t *testing.T) {
	var lose bool
	eachMCPServer(t, func(_ context.Context, call model.APICall) (any, error) {
		var spec model.TaskSpec
		if err := json.Unmarshal(call.Params, &spec); err != nil {
			t.Error(err)
		}
		if lose && call.Method == "tasks.start" {
			return nil, errors.New("stream closed")
		}
		return model.Task{ID: spec.ID, Spec: spec, State: "queued"}, nil
	}, func(t *testing.T, worker *fakeTaskWorker, session *mcp.ClientSession) {
		start := func(params map[string]any) (string, bool, string) {
			t.Helper()
			text, isError := callVaultTool(t, session, "control_call", map[string]any{"node": "worker", "method": "tasks.start", "params": params})
			calls := worker.take()
			if len(calls) == 0 {
				return text, isError, ""
			}
			var spec model.TaskSpec
			if err := json.Unmarshal(calls[0].Params, &spec); err != nil || len(calls) != 1 || spec.ID == "" {
				t.Fatalf("want one submission with an ID, got %+v, %v", calls, err)
			}
			return text, isError, spec.ID
		}
		command := map[string]any{"command": "true", "unknownToControl": 1}
		lose = false
		text, isError, id := start(map[string]any{"capability": "exec.run", "args": command})
		var task model.Task
		if err := json.Unmarshal([]byte(text), &task); err != nil || isError || task.ID != id {
			t.Fatalf("accepted task: %s, %v", text, err)
		}
		// A generic call returns what the worker returned, and args are free-form.
		if task.Spec.Capability != "exec.run" || !strings.Contains(string(task.Spec.Args), "unknownToControl") {
			t.Fatalf("the result lost its specification: %s", text)
		}
		lose = true
		text, isError, id = start(map[string]any{"capability": "exec.run", "args": command})
		if failure := toolFailure(t, text, isError); failure.Outcome != "unknown" || !strings.Contains(failure.Message, id) {
			t.Fatalf("a lost acceptance does not name task %s: %s", id, text)
		}
		text, isError, id = start(map[string]any{"capability": "exec.run", "timeoutSecond": 5})
		if failure := toolFailure(t, text, isError); id != "" || failure.Outcome != "not_sent" || !strings.Contains(failure.Message, "timeoutSecond") {
			t.Fatalf("a misspelled field was submitted: %s", text)
		}
	})
}

func TestMCPTaskStartWaits(t *testing.T) {
	spec := map[string]any{"capability": "exec.run", "args": map[string]any{"command": "make"}}
	running := func(call model.APICall, state string) model.Task {
		var q model.TaskSpec
		_ = json.Unmarshal(call.Params, &q)
		return model.Task{ID: q.ID, State: state, Spec: model.TaskSpec{ID: q.ID, Capability: "exec.run"}}
	}
	for _, tc := range []struct {
		name      string
		wait      any
		accepted  string // State in the acceptance reply; "" loses it.
		observed  string // State in the tasks.get reply; "" fails it.
		methods   string
		wantState string
		target    string
	}{
		{name: "finished", wait: 20, accepted: "queued", observed: "succeeded", methods: "tasks.start tasks.get", wantState: "succeeded", target: testWorkerID},
		{name: "failed", wait: 60, accepted: "queued", observed: "failed", methods: "tasks.start tasks.get", wantState: "failed", target: testWorkerID},
		{name: "elapsed", wait: 1, accepted: "queued", observed: "running", methods: "tasks.start tasks.get", wantState: "running", target: testWorkerID},
		{name: "terminal acceptance", wait: 20, accepted: "succeeded", methods: "tasks.start", wantState: "succeeded", target: testWorkerID},
		{name: "omitted", accepted: "queued", methods: "tasks.start", wantState: "queued", target: "worker"},
		{name: "zero", wait: 0, accepted: "queued", methods: "tasks.start", wantState: "queued", target: "worker"},
		{name: "lost acceptance", wait: 20, methods: "tasks.start", target: testWorkerID},
		{name: "lost observation", wait: 20, accepted: "queued", methods: "tasks.start tasks.get", target: testWorkerID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachMCPServer(t, func(_ context.Context, call model.APICall) (any, error) {
				if call.Target != tc.target {
					t.Errorf("%s was sent to %q", call.Method, call.Target)
				}
				state := tc.accepted
				if call.Method == "tasks.get" {
					state = tc.observed
					var q struct{ WaitSeconds int }
					if err := json.Unmarshal(call.Params, &q); err != nil || q.WaitSeconds != tc.wait {
						t.Errorf("waited with %s", call.Params)
					}
				}
				if state == "" && call.Method == "tasks.start" {
					return nil, errors.New("stream closed")
				}
				if state == "" {
					// Never sent, which must not be read as a task never submitted.
					return nil, model.OperationError(errors.New("no route"), "not_sent")
				}
				return running(call, state), nil
			}, func(t *testing.T, worker *fakeTaskWorker, session *mcp.ClientSession) {
				args := map[string]any{"node": "worker", "task": spec}
				if tc.wait != nil {
					args["waitSeconds"] = tc.wait
				}
				text, isError := callVaultTool(t, session, "control_task_start", args)
				calls := worker.take()
				if callMethods(calls) != tc.methods {
					t.Fatalf("calls %q, want %q", callMethods(calls), tc.methods)
				}
				var sent model.TaskSpec
				if err := json.Unmarshal(calls[0].Params, &sent); err != nil || strings.Contains(string(calls[0].Params), "waitSeconds") {
					t.Fatalf("submitted %s, %v", calls[0].Params, err)
				}
				if tc.wantState != "" {
					var task model.Task
					if err := json.Unmarshal([]byte(text), &task); err != nil || isError || task.State != tc.wantState || task.ID != sent.ID {
						t.Fatalf("got %s, %v", text, err)
					}
					if strings.Contains(text, `"spec"`) {
						t.Fatalf("the result repeats the specification: %s", text)
					}
					return
				}
				failure := toolFailure(t, text, isError)
				if !strings.Contains(failure.Message, sent.ID) {
					t.Fatalf("the error does not name task %s: %s", sent.ID, text)
				}
				if tc.accepted != "" && (failure.Outcome != "unknown" || failure.Result.State != tc.accepted || failure.Result.ID != sent.ID) {
					t.Fatalf("the error lost the accepted task: %s", text)
				}
			})
		})
	}
}

// A grant can end between acceptance and the wait. Its refusal concerns the read
// and must not hide the accepted task.
func TestVaultTaskStartWaitKeepsTheTaskWhenItsGrantEnds(t *testing.T) {
	worker := &fakeTaskWorker{t: t, answer: func(_ context.Context, call model.APICall) (any, error) {
		if call.Method == "tasks.start" {
			return model.Task{ID: "kept", State: "queued"}, nil
		}
		return nil, &model.RPCError{Code: VaultApprovalRequired, Outcome: "not_sent", Message: "grant this connection (code WXYZ-1234)"}
	}}
	text, isError := callVaultTool(t, vaultSession(t, worker), "control_task_start", map[string]any{
		"node": "worker", "task": map[string]any{"id": "kept", "capability": "exec.run"}, "waitSeconds": 5,
	})
	failure := toolFailure(t, text, isError)
	if failure.Code != VaultApprovalRequired || failure.Outcome != "unknown" || failure.Result.State != "queued" || !strings.Contains(failure.Message, "kept") || !strings.Contains(failure.Message, "WXYZ-1234") || strings.Contains(text, "Nothing was sent") {
		t.Fatal(text)
	}
}

func TestMCPTaskStartRefusesInvalidWaits(t *testing.T) {
	eachMCPServer(t, func(_ context.Context, call model.APICall) (any, error) {
		return nil, fmt.Errorf("unexpected %s", call.Method)
	}, func(t *testing.T, worker *fakeTaskWorker, session *mcp.ClientSession) {
		task := map[string]any{"capability": "exec.run"}
		for _, args := range []map[string]any{
			{"node": "worker", "task": task, "waitSeconds": 61},
			{"node": "worker", "task": task, "waitSeconds": -1},
			{"node": "worker", "task": task, "waitSeconds": 1.5},
			{"node": "worker", "task": task, "waitSeconds": "5"},
			{"node": "worker", "task": map[string]any{"capability": "exec.run", "waitSeconds": 5}},
		} {
			text, isError := callVaultTool(t, session, "control_task_start", args)
			if failure := toolFailure(t, text, isError); failure.Outcome != "not_sent" {
				t.Errorf("%v: %s", args, text)
			}
		}
		if calls := worker.take(); len(calls) != 0 {
			t.Fatalf("invalid waits were sent: %+v", calls)
		}
	})
}

// Ending the MCP request ends the wait. The accepted task is left alone.
func TestMCPTaskStartWaitCancellation(t *testing.T) {
	waiting, ended := make(chan struct{}, 1), make(chan struct{}, 1)
	eachMCPServer(t, func(ctx context.Context, call model.APICall) (any, error) {
		if call.Method == "tasks.start" {
			return model.Task{ID: "kept", State: "queued"}, nil
		}
		waiting <- struct{}{}
		<-ctx.Done()
		ended <- struct{}{}
		return nil, ctx.Err()
	}, func(t *testing.T, worker *fakeTaskWorker, session *mcp.ClientSession) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			<-waiting
			cancel()
		}()
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "control_task_start", Arguments: map[string]any{
			"node": "worker", "task": map[string]any{"id": "kept", "capability": "exec.run"}, "waitSeconds": 60,
		}})
		if !errors.Is(err, context.Canceled) {
			t.Fatal("the call did not end with its caller", err)
		}
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatal("the wait outlived its caller")
		}
		time.Sleep(50 * time.Millisecond)
		if methods := callMethods(worker.take()); methods != "tasks.start tasks.get" {
			t.Fatalf("cancelling the wait sent %q", methods)
		}
	})
}

func TestMCPTaskStartWaitReportsProgress(t *testing.T) {
	var ignoreWait bool
	var observed int
	worker := &fakeTaskWorker{t: t, answer: func(_ context.Context, call model.APICall) (any, error) {
		if call.Method == "tasks.start" {
			return model.Task{ID: "job", State: "queued"}, nil
		}
		var q struct{ WaitSeconds int }
		_ = json.Unmarshal(call.Params, &q)
		if observed++; observed > 1 {
			return model.Task{ID: "job", State: "succeeded"}, nil
		}
		if !ignoreWait {
			time.Sleep(time.Duration(q.WaitSeconds) * progressUnit)
		}
		return model.Task{ID: "job", State: "running", Phase: "executing"}, nil
	}}
	session, recorder := connectProgress(t, t.Context(), worker, nil)
	start := func(token string) model.Task {
		params := &mcp.CallToolParams{Name: "control_task_start", Arguments: map[string]any{
			"node": "worker", "task": map[string]any{"id": "job", "capability": "exec.run"}, "waitSeconds": 30,
		}}
		params.SetProgressToken(token)
		return toolTask(t, t.Context(), session, params)
	}
	if task := start("current"); task.State != "succeeded" {
		t.Fatal("unexpected task", task)
	}
	if methods := callMethods(worker.take()); methods != "tasks.start tasks.get tasks.get" {
		t.Fatal("unexpected polls", methods)
	}
	// The notifier may drop a message when the call ends first.
	for _, message := range recorder.messages() {
		if message != "running: executing" {
			t.Fatal("unexpected notification", message)
		}
	}
	// An older worker that answers at once is not polled in a loop.
	ignoreWait, observed, progressSecond = true, 0, 10*time.Second
	if task := start("older"); task.State != "running" {
		t.Fatal("unexpected task", task)
	}
	if methods := callMethods(worker.take()); methods != "tasks.start tasks.get" {
		t.Fatal("unexpected polls", methods)
	}
}

// The caller does not hold the machines chosen for a plan, so a wait returns
// the resolved specification as an acceptance does.
func TestMCPTaskStartWaitReturnsTheResolvedPlan(t *testing.T) {
	var submitted model.TaskSpec
	worker := &fakeTaskWorker{t: t, answer: func(_ context.Context, call model.APICall) (any, error) {
		switch call.Method {
		case "nodes.select":
			return model.NodeSelection{ID: "chosen", Name: "builder"}, nil
		case "tasks.start":
			if err := json.Unmarshal(call.Params, &submitted); err != nil {
				t.Error(err)
			}
			return model.Task{ID: submitted.ID, Spec: submitted, State: "queued"}, nil
		case "tasks.get":
			if submitted.ID == "" {
				return nil, errors.New("task not found")
			}
			return model.Task{ID: submitted.ID, Spec: submitted, State: "succeeded"}, nil
		}
		return nil, fmt.Errorf("unexpected %s", call.Method)
	}}
	session, _ := connectProgress(t, t.Context(), worker, nil)
	task := toolTask(t, t.Context(), session, &mcp.CallToolParams{Name: "control_task_start", Arguments: map[string]any{
		"node": "worker", "waitSeconds": 5, "task": map[string]any{"id": "plan", "capability": "workflow.run", "args": map[string]any{
			"steps": []any{map[string]any{"name": "build", "target": map[string]any{"select": map[string]any{"capability": "exec.run"}}, "task": map[string]any{"capability": "exec.run"}}},
		}},
	}})
	if task.State != "succeeded" || !strings.Contains(string(task.Spec.Args), `"chosen"`) {
		t.Fatalf("the resolved plan is missing: %+v %s", task, task.Spec.Args)
	}
	starts := 0
	for _, call := range worker.take() {
		if call.Method == "tasks.start" {
			starts++
		}
	}
	if starts != 1 {
		t.Fatalf("submitted %d times", starts)
	}
}

func TestFollowSubmittedDoesNotReadAKnownOutcome(t *testing.T) {
	worker := &fakeTaskWorker{t: t, answer: func(_ context.Context, call model.APICall) (any, error) {
		if call.Method != "tasks.logs" {
			return nil, fmt.Errorf("unexpected %s", call.Method)
		}
		var q struct{ Offset int64 }
		_ = json.Unmarshal(call.Params, &q)
		return map[string]any{"text": "output"[q.Offset:], "offset": 6, "terminal": true}, nil
	}}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/call" {
			http.NotFound(w, r) // Follow by polling.
			return
		}
		worker.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)
	accepted := model.Task{ID: "done", State: "failed", Error: "exit status 3"}
	var out strings.Builder
	task, omitted, err := Client{URL: api.URL}.FollowSubmitted(t.Context(), "worker", accepted, &out)
	if err != nil || omitted != 0 || task.Error != accepted.Error || out.String() != "output" {
		t.Fatalf("followed %+v, %d omitted, %q: %v", task, omitted, out.String(), err)
	}
	if methods := strings.Fields(callMethods(worker.take())); slices.Contains(methods, "tasks.get") {
		t.Fatalf("read the known outcome again: %v", methods)
	}
}
