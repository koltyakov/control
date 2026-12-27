package client

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
)

// describesTags answers as a worker that knows task tags, or as an older one.
func describesTags(supported bool) func(model.Request) model.Response {
	return func(request model.Request) model.Response {
		if request.Method == "node.describe" {
			description := map[string]any{}
			if supported {
				description["taskTags"] = model.TaskTagsDescription()
			}
			return model.Response{Result: model.JSON(description)}
		}
		return model.Response{Result: model.JSON(model.Task{ID: "accepted", State: "queued"})}
	}
}

// A worker is asked once whether it supports tags, until it runs another build.
func TestTagSupportIsAskedOncePerBuild(t *testing.T) {
	t.Parallel()
	f := newScriptedFleet(t)
	current, older := buildinfo.Info{Version: "v2", SHA256: "current"}, buildinfo.Info{Version: "v1", SHA256: "older"}
	w := f.start(t, "worker", nil, current, describesTags(true))
	submit := func(node string) error {
		_, err := f.c.StartTask(t.Context(), node, model.TaskSpec{Capability: "exec.run", Tags: []string{"batch"}}, nil)
		return err
	}
	for range 3 {
		if err := submit("worker"); err != nil {
			t.Fatal(err)
		}
	}
	// The same machine under its ID, and a request that filters by tag.
	if err := submit(w.id.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Call(t.Context(), "worker", "tasks.page", map[string]any{"tag": "batch"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := w.received(); !slices.Equal(got, []string{"node.describe", "tasks.start", "tasks.start", "tasks.start", "tasks.start", "tasks.page"}) {
		t.Fatal("calls to a worker with tag support", got)
	}

	// The machine comes back with a build that would drop the tags.
	refused := func(w *scriptedWorker) {
		t.Helper()
		var err error
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if err = submit("worker"); err != nil && strings.Contains(err.Error(), "does not advertise task tags") {
				break
			}
		}
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Outcome != "not_sent" || !strings.Contains(err.Error(), "does not advertise task tags") {
			t.Fatal("tagged task for a worker without tags", err)
		}
		if w.ran("tasks.start") {
			t.Fatal("a tagged task reached a worker that drops tags")
		}
	}
	if err := w.peer.Close(); err != nil {
		t.Fatal(err)
	}
	downgraded := f.start(t, "worker", w.id, older, describesTags(false))
	refused(downgraded)

	// A refusal is never remembered.
	downgraded.received()
	for range 2 {
		if err := submit("worker"); err == nil {
			t.Fatal("accepted")
		}
	}
	if got := downgraded.received(); !slices.Equal(got, []string{"node.describe", "node.describe"}) {
		t.Fatal("calls to a worker without tag support", got)
	}
}

// Without a checksum in the directory, two builds cannot be told apart.
func TestTagSupportOfUnidentifiedBuildIsAskedAgain(t *testing.T) {
	t.Parallel()
	f := newScriptedFleet(t)
	w := f.start(t, "worker", nil, buildinfo.Info{Version: "dev"}, describesTags(true))
	for range 2 {
		if _, err := f.c.StartTask(t.Context(), "worker", model.TaskSpec{Capability: "exec.run", Tags: []string{"batch"}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := w.received(); !slices.Equal(got, []string{"node.describe", "tasks.start", "node.describe", "tasks.start"}) {
		t.Fatal(got)
	}
}
