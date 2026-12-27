package client

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
)

// A misspelled field of a task is refused wherever a request carries that task,
// as it is for a task submitted directly. Workers would ignore the field.
func TestNestedTaskFieldsAreChecked(t *testing.T) {
	const task = `{"capability":"exec.run","args":{"command":"true"},"FIELD":5}`
	requests := map[string]struct{ method, params string }{
		"direct":            {"tasks.start", task},
		"forwarded":         {"peers.call", `{"target":"second","method":"tasks.start","params":` + task + `}`},
		"queued forward":    {"tasks.start", `{"capability":"peers.call","args":{"target":"second","method":"tasks.start","params":` + task + `}}`},
		"workflow step":     {"workflow.run", `{"steps":[{"name":"build","target":"second","task":` + task + `}]}`},
		"queued workflow":   {"tasks.start", `{"capability":"workflow.run","args":{"steps":[{"name":"build","target":"second","task":` + task + `}]}}`},
		"selected target":   {"tasks.start", `{"capability":"workflow.run","args":{"steps":[{"name":"build","target":{"select":{}},"task":` + task + `}]}}`},
		"nested forward":    {"workflow.run", `{"steps":[{"name":"build","target":"second","task":{"capability":"peers.call","args":{"target":"first","method":"tasks.start","params":` + task + `}}}]}`},
		"check of workflow": {model.TaskCheckMethod, `{"capability":"workflow.run","args":{"steps":[{"name":"build","target":"second","task":` + task + `}]}}`},
	}
	refused := func(t *testing.T, err error) {
		t.Helper()
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Outcome != "not_sent" || !strings.Contains(err.Error(), `unknown field "timeoutSecond"`) {
			t.Fatalf("got %v", err)
		}
	}
	misspelled := func(params string) json.RawMessage {
		return json.RawMessage(strings.ReplaceAll(params, "FIELD", "timeoutSecond"))
	}
	t.Run("account", func(t *testing.T) {
		t.Parallel()
		f := newScriptedFleet(t)
		answer := func(request model.Request) model.Response {
			if request.Method == "access.grant" {
				var grant model.Delegation
				_ = json.Unmarshal(request.Params, &grant)
				grant.ID = "grant"
				return model.Response{Result: model.JSON(grant)}
			}
			return model.Response{Result: model.JSON(map[string]any{})}
		}
		build := buildinfo.Info{Version: "v1", SHA256: "a"}
		first, second := f.start(t, "first", nil, build, answer), f.start(t, "second", nil, build, answer)
		for name, q := range requests {
			t.Run(name, func(t *testing.T) {
				refused(t, f.c.Call(t.Context(), "first", q.method, misspelled(q.params), nil))
				if got := append(first.received(), second.received()...); len(got) != 0 {
					t.Fatal("something was sent before the refusal", got)
				}
			})
		}
		// The correct spelling still passes, with the value.
		q := requests["forwarded"]
		if err := f.c.Call(t.Context(), "first", q.method, json.RawMessage(strings.ReplaceAll(q.params, "FIELD", "timeoutSeconds")), nil); err != nil {
			t.Fatal(err)
		}
		if got := append(second.received(), first.received()...); !slices.Equal(got, []string{"access.grant", "peers.call"}) {
			t.Fatal(got)
		}
		got := toolOutcomes(t, f.c)("control_delegate", `{"node":"first","target":"second","method":"tasks.start","params":`+string(misspelled(task))+`}`)
		if got.Outcome != "not_sent" || !strings.Contains(got.Message, `unknown field "timeoutSecond"`) {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("local API", func(t *testing.T) {
		t.Parallel()
		c, calls := tagAPI(t)
		for name, q := range requests {
			t.Run(name, func(t *testing.T) {
				refused(t, c.Call(t.Context(), "first", q.method, misspelled(q.params), nil))
				if got := calls(); len(got) != 0 {
					t.Fatal("something was sent before the refusal", got)
				}
			})
		}
	})
	// Only tasks have a fixed set of fields. Arguments belong to the capability.
	c, _ := tagAPI(t)
	if err := c.Call(t.Context(), "first", "peers.call", json.RawMessage(`{"target":"second","method":"exec.run","params":{"timeoutSecond":5}}`), nil); err != nil {
		t.Fatal(err)
	}
}
