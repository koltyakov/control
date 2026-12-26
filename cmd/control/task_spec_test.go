package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/model"
)

// eachCLI runs a command of the regular and the Vault CLI against the same
// answers. run returns the worker calls that it caused, without grant checks.
func eachCLI(t *testing.T, answer func(call model.APICall) (any, error), test func(t *testing.T, run func(args ...string) (stdout, stderr string, calls []model.APICall, err error))) {
	t.Helper()
	t.Run("regular", func(t *testing.T) {
		t.Setenv("CONTROL_HOME", t.TempDir())
		var calls []model.APICall
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var call model.APICall
			if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
				t.Error(err)
			}
			calls = append(calls, call)
			result, err := answer(call)
			response := model.Response{Result: model.JSON(result)}
			if err != nil {
				response = model.ErrorResponse(err)
			}
			_ = json.NewEncoder(w).Encode(response)
		}))
		t.Cleanup(server.Close)
		test(t, func(args ...string) (string, string, []model.APICall, error) {
			calls = nil
			stderr := captureTaskStderr(t)
			stdout, err := captureUpdatePushOutput(t, func() error {
				return run(context.Background(), append([]string{"--api", server.URL}, args...))
			})
			printed, readErr := os.ReadFile(stderr.Name())
			if readErr != nil {
				t.Fatal(readErr)
			}
			return stdout, string(printed), calls, err
		})
	})
	t.Run("vault", func(t *testing.T) {
		test(t, func(args ...string) (string, string, []model.APICall, error) {
			var calls []model.APICall
			peer := &frontPeer{respond: func(op string, params json.RawMessage) (json.RawMessage, error) {
				if op != client.VaultOpCall {
					return json.RawMessage(`{}`), nil
				}
				var call client.VaultCall
				if err := json.Unmarshal(params, &call); err != nil {
					t.Error(err)
				}
				calls = append(calls, model.APICall{Target: call.Target, Method: call.Method, Params: call.Params})
				result, err := answer(calls[len(calls)-1])
				return model.JSON(result), err
			}}
			stdout, stderr, err := runFront(t, peer, args...)
			return stdout, stderr, calls, err
		})
	})
}

func TestTaskStartRefusesUnknownFields(t *testing.T) {
	eachCLI(t, func(model.APICall) (any, error) { return nil, errors.New("reached the worker") }, func(t *testing.T, run func(args ...string) (string, string, []model.APICall, error)) {
		for _, tc := range []struct{ spec, field string }{
			{`{"capability":"exec.run","timeoutSecond":5}`, "timeoutSecond"},
			{`{"capability":"exec.run","output":["result.json"]}`, "output"},
		} {
			path := filepath.Join(t.TempDir(), "spec.json")
			if err := os.WriteFile(path, []byte(tc.spec), 0600); err != nil {
				t.Fatal(err)
			}
			for _, value := range []string{tc.spec, "@" + path} {
				for _, args := range [][]string{
					{"task", "start", "worker", value},
					{"task", "start", "worker", value, "--wait"},
					{"task", "start", "worker", "--check", value},
					{"call", "worker", "tasks.start", value},
				} {
					_, _, calls, err := run(args...)
					if err == nil || !strings.Contains(err.Error(), `"`+tc.field+`"`) || len(calls) != 0 {
						t.Errorf("%v: %v, sent %+v", args, err, calls)
					}
				}
			}
		}
	})
}

func TestCallTaskStartPrintsItsID(t *testing.T) {
	var lose bool
	eachCLI(t, func(call model.APICall) (any, error) {
		var spec model.TaskSpec
		if err := json.Unmarshal(call.Params, &spec); err != nil || call.Method != "tasks.start" || call.Target != "worker" {
			t.Errorf("unexpected call %+v, %v", call, err)
		}
		if lose {
			return nil, errors.New("stream closed")
		}
		return model.Task{ID: spec.ID, Spec: spec, State: "queued"}, nil
	}, func(t *testing.T, run func(args ...string) (string, string, []model.APICall, error)) {
		const spec = `{"capability":"exec.run","args":{"command":"true","free":"form"}}`
		sentID := func(calls []model.APICall) string {
			t.Helper()
			var sent model.TaskSpec
			if len(calls) != 1 || json.Unmarshal(calls[0].Params, &sent) != nil || sent.ID == "" || !strings.Contains(string(sent.Args), "form") {
				t.Fatalf("want one submission with an ID, got %+v", calls)
			}
			return sent.ID
		}
		lose = false
		stdout, stderr, calls, err := run("call", "worker", "tasks.start", spec)
		id := sentID(calls)
		var task model.Task
		if err != nil || json.Unmarshal([]byte(stdout), &task) != nil || task.ID != id || task.Spec.Capability != "exec.run" {
			t.Fatalf("the call did not print the worker's answer: %v, %s", err, stdout)
		}
		if stderr != "task "+id+"\n" {
			t.Fatalf("stderr %q does not name task %s", stderr, id)
		}
		lose = true
		_, stderr, calls, err = run("call", "worker", "tasks.start", spec)
		id = sentID(calls)
		var submit *client.TaskSubmitError
		if !errors.As(err, &submit) || submit.ID != id || !strings.Contains(err.Error(), id) || !strings.Contains(stderr, id) {
			t.Fatalf("a lost acceptance does not name task %s: %v, %q", id, err, stderr)
		}
		_, stderr, calls, err = run("call", "worker", "tasks.start", `{"id":"bad id","capability":"exec.run"}`)
		if err == nil || !strings.Contains(err.Error(), "nothing was submitted") || len(calls) != 0 || strings.Contains(stderr, "task ") {
			t.Fatalf("invalid ID: %v, sent %+v, %q", err, calls, stderr)
		}
	})
}
