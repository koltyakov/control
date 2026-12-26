package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

func TestTaskCleanupStopsAtShutdownAndResumes(t *testing.T) {
	t.Parallel()
	cfg := Config{Name: "local", Gateway: "http://127.0.0.1:1", Token: testToken, DataDir: t.TempDir(), WorkDir: t.TempDir()}
	n := openLocalNode(t, cfg)
	const count = 3 * taskCleanupBatch
	old := time.Now().Add(-365 * 24 * time.Hour).UTC()
	for i := range count {
		id := fmt.Sprintf("old-%03d", i)
		if err := os.MkdirAll(filepath.Join(cfg.WorkDir, "tasks", id), 0700); err != nil {
			t.Fatal(err)
		}
		n.tasks[id] = &model.Task{ID: id, Owner: "owner", State: "succeeded", Created: old, Updated: old, Spec: model.TaskSpec{ID: id, Capability: "exec.run"}}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The node begins to stop once the first batch is recorded.
	appendJournal, appends := n.journalAppend, 0
	n.journalAppend = func(path string, data []byte) error {
		if appends++; appends == 2 {
			cancel()
		}
		return appendJournal(path, data)
	}
	if err := n.pruneTasks(ctx, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatal("cleanup did not report that it stopped:", err)
	}
	pending := func(n *Node) (count int) {
		for _, s := range n.tombstones {
			if s.CleanupPending {
				count++
			}
		}
		return count
	}
	left, err := os.ReadDir(filepath.Join(cfg.WorkDir, "tasks"))
	if err != nil || len(left) != count-taskCleanupBatch || pending(n) != len(left) {
		t.Fatalf("%d workspaces and %d pending records left after one batch of %d: %v", len(left), pending(n), taskCleanupBatch, err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = openLocalNode(t, cfg)
	if pending(n) != len(left) {
		t.Fatal("recorded completions were lost", pending(n))
	}
	if err := n.pruneTasks(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(filepath.Join(cfg.WorkDir, "tasks")); err != nil || len(left) != 0 || pending(n) != 0 {
		t.Fatal("cleanup did not finish after the restart", len(left), pending(n), err)
	}
}
