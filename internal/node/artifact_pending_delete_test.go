package node

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// interruptDeletion leaves an artifact as a crash after recording the intent
// to delete does, with its content still charged to the budget.
func interruptDeletion(t *testing.T, n *Node, id string) {
	t.Helper()
	stored, err := n.storedArtifact(id)
	if err != nil {
		t.Fatal(err)
	}
	stored.Deleting = true
	if err := store.Write(n.artifactPath(id)+".json", stored); err != nil {
		t.Fatal(err)
	}
}

// referenceArtifact retains a task using id, as one submitted since would.
func referenceArtifact(n *Node, a model.Artifact) {
	task := recentTask("uses-artifact", time.Now())
	task.Spec.Inputs = []model.Input{{Artifact: a, Path: "input"}}
	n.mu.Lock()
	n.tasks[task.ID] = task
	n.mu.Unlock()
}

func requireArtifact(t *testing.T, n *Node, a model.Artifact, content string) {
	t.Helper()
	stored, err := n.storedArtifact(a.ID)
	if err != nil || stored.Deleting || stored.Name != a.Name {
		t.Fatalf("artifact is not available again: %+v, %v", stored, err)
	}
	data, err := os.ReadFile(n.artifactPath(a.ID))
	if err != nil || string(data) != content {
		t.Fatalf("artifact content: %q, %v", data, err)
	}
	n.artifactBudgetMu.Lock()
	defer n.artifactBudgetMu.Unlock()
	if n.artifactUsed != int64(len(content)) {
		t.Fatalf("budget charges %d bytes for %d", n.artifactUsed, len(content))
	}
}

func TestImportCompletesInterruptedDeletion(t *testing.T) {
	t.Parallel()
	const content = "content to delete and store again"
	for name, dataRemoved := range map[string]bool{"before content removal": false, "after content removal": true} {
		t.Run(name, func(t *testing.T) {
			n := localNode(t, nil)
			old, err := n.importArtifact(ownerContext("alice"), strings.NewReader(content), "old")
			if err != nil {
				t.Fatal(err)
			}
			interruptDeletion(t, n, old.ID)
			if dataRemoved {
				if err := n.removeArtifactData(n.artifactPath(old.ID)); err != nil {
					t.Fatal(err)
				}
			}
			referenceArtifact(n, old)
			again, err := n.importArtifact(ownerContext("bob"), strings.NewReader(content), "new")
			if err != nil {
				t.Fatal("import after an interrupted deletion:", err)
			}
			if again.ID != old.ID || again.Name != "new" {
				t.Fatal("import reused the deleted record", again)
			}
			requireArtifact(t, n, again, content)
			// The hold of the owner who deleted it does not come back.
			if stored, _ := n.storedArtifact(again.ID); len(stored.Owners) != 1 || stored.Owners[0] != "bob" {
				t.Fatal("owners of the new artifact", stored.Owners)
			}
		})
	}
}

func TestPullCompletesInterruptedDeletion(t *testing.T) {
	t.Parallel()
	const content = "content to pull again"
	_, worker, consumer := cluster(t, true, nil)
	source, err := worker.importArtifact(t.Context(), strings.NewReader(content), "remote")
	if err != nil {
		t.Fatal(err)
	}
	local, err := consumer.importArtifact(t.Context(), strings.NewReader(content), "local")
	if err != nil {
		t.Fatal(err)
	}
	interruptDeletion(t, consumer, local.ID)
	referenceArtifact(consumer, local)
	var granted model.Artifact
	call(t, worker, "worker", "artifacts.grant", map[string]any{"id": source.ID, "target": "consumer"}, &granted)
	pulled, err := consumer.pullArtifact(t.Context(), granted)
	if err != nil {
		t.Fatal("pull after an interrupted deletion:", err)
	}
	requireArtifact(t, consumer, pulled, content)
}

func TestInterruptedDeletionWaitsForReadersAndGrants(t *testing.T) {
	t.Parallel()
	const content = "content still in use"
	for name, use := range map[string]func(*testing.T, *Node, string) func(){
		"reader": func(t *testing.T, n *Node, id string) func() {
			unpin, err := n.pinArtifact(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			return unpin
		},
		"grant": func(t *testing.T, n *Node, id string) func() {
			state := &delegationState{grant: model.Delegation{ID: "grant", Method: "artifacts.open", Params: model.JSON(map[string]any{"id": id})}, ctx: n.ctx}
			n.delegationMu.Lock()
			n.delegations["grant"] = state
			n.delegationMu.Unlock()
			return func() {
				n.delegationMu.Lock()
				delete(n.delegations, "grant")
				n.delegationMu.Unlock()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := localNode(t, nil)
			a, err := n.importArtifact(t.Context(), strings.NewReader(content), "used")
			if err != nil {
				t.Fatal(err)
			}
			interruptDeletion(t, n, a.ID)
			release := use(t, n, a.ID)
			_, importErr := n.importArtifact(t.Context(), strings.NewReader(content), "again")
			remote := a
			remote.Node = "elsewhere"
			_, pullErr := n.pullArtifact(t.Context(), remote)
			for _, err := range []error{importErr, pullErr} {
				if err == nil || !strings.Contains(err.Error(), "artifact deletion is pending") {
					t.Fatal("replaced content in use", err)
				}
			}
			if err := n.pruneArtifacts(t.Context(), time.Now()); err != nil {
				t.Fatal(err)
			}
			if stored, err := n.storedArtifact(a.ID); err != nil || !stored.Deleting {
				t.Fatal("deleted content in use", stored, err)
			}
			if _, err := os.Stat(n.artifactPath(a.ID)); err != nil || n.artifactUsed != a.Size {
				t.Fatal("removed content in use", err, n.artifactUsed)
			}
			release()
			if err := n.pruneArtifacts(t.Context(), time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := n.storedArtifact(a.ID); !os.IsNotExist(err) || n.artifactUsed != 0 {
				t.Fatal("deletion did not complete after release", err, n.artifactUsed)
			}
		})
	}
}

func TestRetentionCompletesInterruptedDeletionDespiteReferences(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	deleted, err := n.importArtifact(t.Context(), strings.NewReader("deleted"), "deleted")
	if err != nil {
		t.Fatal(err)
	}
	interruptDeletion(t, n, deleted.ID)
	referenceArtifact(n, deleted)
	if err := n.pruneArtifacts(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := n.storedArtifact(deleted.ID); !os.IsNotExist(err) {
		t.Fatal("a task reference kept the deletion pending", err)
	}
	if _, err := os.Stat(n.artifactPath(deleted.ID)); !os.IsNotExist(err) || n.artifactUsed != 0 {
		t.Fatal("content or its budget charge remains", err, n.artifactUsed)
	}
}
