package node

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

func TestOutputProgressCountsDiscardedOutputAndSilence(t *testing.T) {
	started := time.Now()
	w := &limitedLog{w: &bytes.Buffer{}, remaining: 4, tail: &logTail{}, started: started}
	if got := *w.progress(started.Add(90 * time.Second)); got != (model.OutputProgress{SilentSeconds: 90}) {
		t.Fatalf("before output: %+v", got)
	}
	// The second write is entirely beyond the retained head.
	for _, text := range []string{"abcd", "efghij"} {
		if _, err := w.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	last := started.Add(time.Duration(w.lastWrite.Load()))
	if got := *w.progress(last.Add(5 * time.Second)); got != (model.OutputProgress{Bytes: 10, SilentSeconds: 5}) {
		t.Fatalf("after output: %+v", got)
	}
	// A write can finish between reading the clock and the counters.
	if got := w.progress(last.Add(-time.Minute)).SilentSeconds; got != 0 {
		t.Fatalf("silence = %d", got)
	}
	// A stalled disk write holds the log's lock; status reads must not wait.
	w.mu.Lock()
	defer w.mu.Unlock()
	if got := w.progress(last).Bytes; got != 10 {
		t.Fatalf("bytes = %d", got)
	}
}

func TestTasksGetReportsOutputProgressOnlyWhileExecuting(t *testing.T) {
	wrote, release := make(chan struct{}), make(chan struct{})
	n := localNode(t, nil)
	if err := n.Register(provider{cap: model.Capability{Name: "test.output", InputSchema: schema(nil)}, run: func(ctx context.Context, _ json.RawMessage, e Execution) (any, error) {
		if _, err := e.Log.Write([]byte("hello")); err != nil {
			return nil, err
		}
		close(wrote)
		select {
		case <-release:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := n.startTaskContext(ctx, n.Identity.ID, model.TaskSpec{ID: "progress", Capability: "test.output", Args: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wrote:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The immediate and the blocking read take different paths.
	for _, wait := range []int{0, 1} {
		var task model.Task
		if err := n.Call(ctx, n.Config.Name, "tasks.get", map[string]any{"id": "progress", "waitSeconds": wait}, &task); err != nil {
			t.Fatal(err)
		}
		if task.OutputProgress == nil || task.OutputProgress.Bytes != 5 {
			t.Fatalf("wait %d: %+v", wait, task.OutputProgress)
		}
	}
	close(release)
	task, err := n.WaitTask(ctx, n.Config.Name, "progress")
	if err != nil {
		t.Fatal(err)
	}
	if task.State != "succeeded" || task.OutputProgress != nil {
		t.Fatalf("finished task: %+v", task)
	}
}
