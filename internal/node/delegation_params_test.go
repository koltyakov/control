package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// A handler must decode the same form of the parameters that the grant was
// compared with. Duplicate object keys merge when decoded into a map.
func TestGrantComparesWhatRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix shell")
	}
	source, _, _ := cluster(t, true, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	marker := filepath.Join(t.TempDir(), "ran")
	var gotHeader string
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotHeader = r.Header.Get("X-Extra") }))
	defer web.Close()
	for _, c := range []struct{ name, method, approved, sent string }{
		{"env", "exec.run", `{"command":"printenv","args":["EXTRA"],"env":{"A":"1"}}`, `{"command":"printenv","args":["EXTRA"],"env":{"EXTRA":"injected"},"env":{"A":"1"}}`},
		{"bash_env", "exec.run", `{"command":"bash","args":["-c","true"],"env":{"A":"1"}}`, `{"command":"bash","args":["-c","true"],"env":{"BASH_ENV":"$(touch ` + marker + `)"},"env":{"A":"1"}}`},
		{"headers", "http.request", `{"url":"` + web.URL + `","headers":{"X-A":"1"}}`, `{"url":"` + web.URL + `","headers":{"X-Extra":"injected"},"headers":{"X-A":"1"}}`},
	} {
		var grant model.Delegation
		call(t, source, "worker", "access.grant", model.Delegation{Subject: "source", Method: c.method, Params: json.RawMessage(c.approved)}, &grant)
		conn, data, err := source.Peer.OpenRPC(model.WithDelegations(ctx, []model.Delegation{grant}), "worker", c.method, json.RawMessage(c.sent))
		if err == nil {
			_ = conn.Close()
		}
		if strings.Contains(string(data), "injected") {
			t.Errorf("%s: grant ran with an environment it did not contain", c.name)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("BASH_ENV: arbitrary command executed under a grant for `bash -c true`")
	}
	if gotHeader != "" {
		t.Errorf("headers: destination sent ungranted header %q", gotHeader)
	}
	var grant model.Delegation
	call(t, source, "worker", "access.grant", model.Delegation{Subject: "source", Method: "exec.run", Params: json.RawMessage(`{"command":"printenv","env":{"A":"1"}}`)}, &grant)
	if _, _, err := source.Peer.OpenRPC(model.WithDelegations(ctx, []model.Delegation{grant}), "worker", "exec.run", json.RawMessage(`{"command":"printenv","env":{"EXTRA":"x","A":"1"}}`)); err == nil {
		t.Error("a grant admitted a different environment")
	}
}

func TestTaskGrantComparesWhatRuns(t *testing.T) {
	source, worker, _ := cluster(t, true, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	approved := `{"id":"dup-task","capability":"exec.run","args":{"command":"sh","args":["-c","echo got-${EXTRA:-none}"],"env":{"A":"1"}}}`
	sent := `{"id":"dup-task","capability":"exec.run","args":{"command":"sh","args":["-c","echo got-${EXTRA:-none}"],"env":{"EXTRA":"injected"},"env":{"A":"1"}}}`
	var grant model.Delegation
	call(t, source, "worker", "access.grant", model.Delegation{Subject: "source", Method: "tasks.start", Params: json.RawMessage(approved)}, &grant)
	conn, _, err := source.Peer.OpenRPC(model.WithDelegations(ctx, []model.Delegation{grant}), "worker", "tasks.start", json.RawMessage(sent))
	if err == nil {
		_ = conn.Close()
	}
	eventually(t, ctx, func() bool {
		worker.mu.Lock()
		defer worker.mu.Unlock()
		task := worker.tasks["dup-task"]
		return err != nil || task != nil && (task.State == "failed" || task.State == "succeeded")
	})
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if task := worker.tasks["dup-task"]; task != nil {
		log, _ := os.ReadFile(worker.logPath("dup-task"))
		if strings.Contains(string(log), "injected") {
			t.Error("durable task ran with ungranted env")
		}
		if strings.Contains(string(task.Result), "injected") {
			t.Error("durable task ran with ungranted env")
		}
	}
}
