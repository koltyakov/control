package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/model"
)

func TestCancelTaskIDsAndTags(t *testing.T) {
	for _, tc := range []struct {
		args           []string
		method, params string
	}{
		{[]string{"-batch"}, "tasks.cancel", `{"id":"-batch"}`},
		{[]string{"--tagged"}, "tasks.cancel", `{"id":"--tagged"}`},
		{[]string{"--", "--tag", "--spec"}, "tasks.cancel", `{"id":"--tag"}`},
		{[]string{"--", "--spec"}, "tasks.cancel", `{"id":"--spec"}`},
		{[]string{"--", "-h"}, "tasks.cancel", `{"id":"-h"}`},
		{[]string{"--spec"}, "", ""},
		{[]string{"-spec"}, "", ""},
		{[]string{"--help"}, "", ""},
		{[]string{"-h"}, "", ""},
		{[]string{"--", "--"}, "tasks.cancel", `{"id":"--"}`},
		{[]string{"--tag", "batch"}, model.CancelTaggedTasks, `{"tag":"batch"}`},
		{[]string{"--tag=batch"}, model.CancelTaggedTasks, `{"tag":"batch"}`},
		{[]string{"-tag", "batch"}, model.CancelTaggedTasks, `{"tag":"batch"}`},
		{[]string{"--"}, "", ""},
		{[]string{"--tag"}, "", ""},
		{[]string{"--tag="}, "", ""},
		{[]string{"--", "--tag", "batch"}, "", ""},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			args := append([]string{"task", "cancel", "worker"}, tc.args...)
			check := func(route string, calls []model.APICall, err error) {
				t.Helper()
				if tc.method == "" {
					if err == nil || len(calls) != 0 {
						t.Fatalf("%s: invalid cancellation sent: %v, %v", route, calls, err)
					}
					return
				}
				if err != nil || len(calls) != 1 || calls[0].Target != "worker" || calls[0].Method != tc.method || string(calls[0].Params) != tc.params {
					t.Fatalf("%s: unexpected cancellation: %v, %v", route, calls, err)
				}
			}
			var calls []model.APICall
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var q model.APICall
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)
				}
				calls = append(calls, q)
				_ = json.NewEncoder(w).Encode(model.Response{Result: json.RawMessage(`{}`)})
			}))
			_, err := captureUpdatePushOutput(t, func() error {
				return run(t.Context(), append([]string{"--api", server.URL}, args...))
			})
			server.Close()
			check("regular", calls, err)

			peer := &frontPeer{}
			_, _, err = runFront(t, peer, args...)
			calls = nil
			for _, request := range peer.sent() {
				var call client.VaultCall
				if request.op != client.VaultOpCall || json.Unmarshal(request.params, &call) != nil {
					t.Fatalf("unexpected Vault request %v", request)
				}
				calls = append(calls, model.APICall{Target: call.Target, Method: call.Method, Params: call.Params})
			}
			check("Vault", calls, err)
		})
	}
}

func TestTaskTagCommands(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call model.APICall
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		calls = append(calls, call.Method+" "+string(call.Params))
		mu.Unlock()
		var result any
		switch call.Method {
		case "node.describe":
			result = map[string]any{"taskTags": model.TaskTagsDescription()}
		case "tasks.page":
			result = model.TaskPage{Tasks: []model.TaskSummary{{ID: "a", State: "running", Tags: []string{"batch"}}}}
		case model.CancelTaggedTasks:
			result = model.TaggedCancellation{Tag: "batch", Tasks: []model.TaggedCancelResult{{ID: "a", Outcome: model.TaggedCancelRequested, State: "running"}, {ID: "b", Outcome: model.TaggedCancelFailed, State: "queued", Error: "no handle"}}, AlreadyTerminal: 2}
		default:
			t.Errorf("unexpected call %s", call.Method)
		}
		_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON(result)})
	}))
	t.Cleanup(server.Close)
	ctx := context.Background()
	output, err := captureUpdatePushOutput(t, func() error {
		return run(ctx, []string{"--api", server.URL, "task", "list", "worker", "--tag", "batch", "--limit", "5"})
	})
	if err != nil || !strings.Contains(output, `"batch"`) {
		t.Fatal(output, err)
	}
	output, err = captureUpdatePushOutput(t, func() error {
		return run(ctx, []string{"--api", server.URL, "task", "cancel", "worker", "--tag", "batch"})
	})
	if err == nil || !strings.Contains(err.Error(), "1 of 2") || !strings.Contains(output, `"alreadyTerminal": 2`) {
		t.Fatal("failed outcomes must be printed and fail the command", output, err)
	}
	if err := run(ctx, []string{"--api", server.URL, "task", "cancel", "worker", "--tag", "bad tag"}); err == nil {
		t.Fatal("invalid tag sent")
	}
	want := []string{`node.describe {}`, `tasks.page {"cursor":"","limit":5,"tag":"batch"}`, `tasks.cancelTagged {"tag":"batch"}`}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(calls, want) {
		t.Fatalf("calls %q", calls)
	}
}
