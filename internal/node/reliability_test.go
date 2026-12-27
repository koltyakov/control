package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

func TestCorruptInteriorTombstoneFailsClosed(t *testing.T) {
	n := localNode(t, nil)
	task := recentTask("protected-id", time.Now())
	stone := taskTombstone{ID: task.ID, Owner: task.Owner, Spec: specDigest(task.Spec), Capability: task.Spec.Capability, State: task.State, Pruned: time.Now()}
	stone.Checksum = stone.checksum()
	valid := append(model.JSON(stone), '\n')
	for _, bad := range [][]byte{[]byte("{broken}\n"), bytes.Replace(valid, []byte("protected-id"), []byte("tampered-id"), 1)} {
		journal := append(append(append([]byte{}, valid...), bad...), valid...)
		if err := store.Bytes(n.tombstonePath(), journal, 0600); err != nil {
			t.Fatal(err)
		}
		if err := n.loadTombstones(); err == nil {
			t.Fatal("accepted corrupted interior record")
		}
		after, err := os.ReadFile(n.tombstonePath())
		if err != nil || !bytes.Equal(after, journal) {
			t.Fatal("damaged journal was changed", err)
		}
	}
}

func TestMultibyteTaskErrorSurvivesPruneAndRestart(t *testing.T) {
	n := localNode(t, func(c *Config) { c.TaskRetentionHours = 1 })
	now := time.Now().UTC()
	task := recentTask("multibyte", now.Add(-2*time.Hour))
	task.Spec.TimeoutSeconds = 3600
	task.State = "failed"
	// Both the old byte cutoff and the new cutoff allowing for the suffix
	// fall inside a multibyte rune.
	prefix := strings.Repeat("a", 4083)
	task.Error = prefix + strings.Repeat("€", 9)
	n.tasks[task.ID] = task
	if err := store.Write(n.taskPath(task.ID), task); err != nil {
		t.Fatal(err)
	}
	if err := n.pruneTasks(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	cfg := n.Config
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = openLocalNode(t, cfg)
	got, err := n.startTaskContext(t.Context(), task.Owner, task.Spec)
	if err != nil || !got.Pruned || got.State != "failed" || got.Error != prefix+" [truncated]" {
		t.Fatalf("pruned task retry was not recovered with the complete UTF-8 prefix: %s, pruned=%t, error length=%d, err=%v",
			got.State, got.Pruned, len(got.Error), err)
	}
}

func TestLegacyTombstoneChecksumSurvivesRestart(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		name := "migrate"
		if corrupt {
			name = "reject corruption"
		}
		t.Run(name, func(t *testing.T) {
			n := localNode(t, nil)
			cfg, path := n.Config, n.tombstonePath()
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			task := recentTask("legacy-multibyte", now)
			task.Spec.TimeoutSeconds = 3600
			// Reproduce the previous writer before JSON encoding. Include a
			// literal replacement rune and an escaped backslash for comparison.
			prefix := strings.Repeat("a", 4083) + `\ufffd` + "\uFFFD" + "aa"
			message := prefix + "€€"
			stone := taskTombstone{
				ID: task.ID, Owner: task.Owner, Spec: specDigest(task.Spec), Capability: task.Spec.Capability,
				State: "failed", Error: strings.ToValidUTF8(message[:4096], "\uFFFD\uFFFD") + " [truncated]", Pruned: now, CleanupPending: true,
			}
			// Reproduce encoding/json's older spelling of each invalid byte
			// independently of the toolchain running the test.
			legacy := []byte(`aa\ufffd\ufffd [truncated]`)
			encodeLegacy := func() []byte {
				return bytes.Replace(model.JSON(stone), []byte("aa\uFFFD\uFFFD [truncated]"), legacy, 1)
			}
			stone.Checksum = fmt.Sprintf("%x", sha256.Sum256(encodeLegacy()))
			line := append(encodeLegacy(), '\n')
			if !bytes.Contains(line, []byte("\ufffd"+`aa\ufffd\ufffd [truncated]`)) {
				t.Fatalf("fixture did not produce legacy bytes: %q", line[len(line)-240:])
			}
			if corrupt {
				line = bytes.Replace(line, []byte(`"state":"failed"`), []byte(`"state":"succeeded"`), 1)
			}
			if err := store.Bytes(path, line, 0600); err != nil {
				t.Fatal(err)
			}
			if corrupt {
				if err := n.loadTombstones(); err == nil || !strings.Contains(err.Error(), "checksum") {
					t.Fatalf("corrupt previous-format tombstone accepted: %v", err)
				}
				if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, line) {
					t.Fatalf("corrupt journal was modified: %v", err)
				}
				return
			}
			n = openLocalNode(t, cfg)
			got, err := n.startTaskContext(t.Context(), task.Owner, task.Spec)
			if err != nil || !got.Pruned || got.State != "failed" || got.Error != prefix+"\uFFFD\uFFFD [truncated]" {
				t.Fatalf("legacy task not recovered: state=%s, pruned=%t, err=%v", got.State, got.Pruned, err)
			}
			after, err := os.ReadFile(path)
			if err != nil || bytes.Equal(after, line) || bytes.Contains(after, []byte(`aa\ufffd\ufffd`)) {
				t.Fatalf("legacy journal was not rewritten canonically: %v", err)
			}
		})
	}
}

func TestPersistedTaskErrorNormalizesInvalidUTF8(t *testing.T) {
	if got := persistedTaskError("diagnostic \xff"); got != "diagnostic \uFFFD" {
		t.Fatalf("normalized error = %q", got)
	}
}

func TestTaskCleanupPersistenceFailureStopsNewPruning(t *testing.T) {
	n := localNode(t, func(c *Config) { c.TaskRetentionHours = 1 })
	task := recentTask("pending-cleanup", time.Now().Add(-2*time.Hour))
	stone := taskTombstone{ID: task.ID, Owner: task.Owner, Spec: specDigest(task.Spec), State: task.State, Pruned: time.Now(), CleanupPending: true}
	stone.Checksum = stone.checksum()
	n.tombstones[stone.ID] = stone
	journal := append(model.JSON(stone), '\n')
	if err := store.Bytes(n.tombstonePath(), journal, 0600); err != nil {
		t.Fatal(err)
	}
	independent := recentTask("independent", task.Updated)
	n.tasks[independent.ID] = independent
	if err := store.Write(n.taskPath(independent.ID), independent); err != nil {
		t.Fatal(err)
	}
	// Replacing the journal with a directory forces atomic replacement to
	// fail independently of user privileges and platform permission models.
	if err := os.Remove(n.tombstonePath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(n.tombstonePath(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := n.pruneTasks(t.Context(), time.Now()); !errors.Is(err, errTaskCleanupPersistence) {
		t.Fatal("cleanup persistence failure was not distinguished", err)
	}
	if !n.tombstones[stone.ID].CleanupPending || n.tasks[independent.ID] == nil {
		t.Fatal("journal failure discarded intent or allowed further pruning")
	}
	if _, err := os.Stat(n.taskPath(independent.ID)); err != nil {
		t.Fatal("journal failure removed an independent task", err)
	}
	if err := os.Remove(n.tombstonePath()); err != nil {
		t.Fatal(err)
	}
	if err := store.Bytes(n.tombstonePath(), journal, 0600); err != nil {
		t.Fatal(err)
	}
	if err := n.pruneTasks(t.Context(), time.Now()); err != nil {
		t.Fatal("pruning did not recover after journal repair", err)
	}
	if n.tasks[independent.ID] != nil || n.tombstones[stone.ID].CleanupPending || n.tombstones[independent.ID].CleanupPending {
		t.Fatal("recovered pruning left pending state")
	}
}

func TestTaskCleanupRetriesAcrossRestart(t *testing.T) {
	n := localNode(t, func(c *Config) { c.TaskRetentionHours = 1 })
	task := recentTask("cleanup", time.Now().Add(-2*time.Hour))
	n.tasks[task.ID] = task
	if err := store.Write(n.taskPath(task.ID), task); err != nil {
		t.Fatal(err)
	}
	// A nonempty directory where a log file belongs makes removal fail on all OSes.
	if err := os.MkdirAll(n.logPath(task.ID), 0700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(n.logPath(task.ID), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := n.pruneTasks(t.Context(), time.Now()); err == nil {
		t.Fatal("cleanup failure hidden")
	}
	if !n.tombstones[task.ID].CleanupPending {
		t.Fatal("lost cleanup intent")
	}
	cfg := n.Config
	_ = n.Close()
	n = openLocalNode(t, cfg)
	if !n.tombstones[task.ID].CleanupPending {
		t.Fatal("restart lost cleanup intent")
	}
	// An unrelated expired task must still be pruned while the first cleanup
	// remains blocked. Both outcomes and ID protections must survive restart.
	independent := recentTask("independent", time.Now().Add(-2*time.Hour))
	n.tasks[independent.ID] = independent
	if err := store.Write(n.taskPath(independent.ID), independent); err != nil {
		t.Fatal(err)
	}
	if err := n.pruneTasks(t.Context(), time.Now()); err == nil {
		t.Fatal("cleanup failure hidden while pruning an independent task")
	}
	if n.tasks[independent.ID] != nil || n.tombstones[independent.ID].ID == "" || n.tombstones[independent.ID].CleanupPending {
		t.Fatal("blocked cleanup prevented independent pruning")
	}
	_ = n.Close()
	n = openLocalNode(t, cfg)
	if !n.tombstones[task.ID].CleanupPending || n.tombstones[independent.ID].ID == "" {
		t.Fatal("restart lost independent cleanup outcomes")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := n.pruneTasks(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if n.tombstones[task.ID].CleanupPending {
		t.Fatal("cleanup did not finish")
	}
	if _, err := os.Stat(n.logPath(task.ID)); !os.IsNotExist(err) {
		t.Fatal("log remains", err)
	}
}

func TestTaskPagesAndArtifactResults(t *testing.T) {
	n := localNode(t, nil)
	large := model.JSON(strings.Repeat("x", 2<<20))
	for i := range 205 {
		id := fmt.Sprintf("task-%03d", i)
		task := recentTask(id, time.Now())
		task.Result = large
		n.tasks[id] = task
	}
	hidden := recentTask("task-hidden", time.Now())
	hidden.Owner = "other"
	n.tasks[hidden.ID] = hidden
	cursor, count := "", 0
	for {
		page, err := n.taskPage(t.Context(), "owner", cursor, 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(model.JSON(page)) > 100<<10 {
			t.Fatal("page leaked bulk data")
		}
		for _, task := range page.Tasks {
			if task.ID <= cursor || task.ID == hidden.ID {
				t.Fatal("page ordering or ownership", task)
			}
			cursor = task.ID
			count++
		}
		if page.NextCursor == "" {
			break
		}
		if page.NextCursor != cursor {
			t.Fatal("bad cursor")
		}
	}
	if count != 205 {
		t.Fatal("lost tasks", count)
	}
	if _, err := n.taskMethod(t.Context(), "owner", "tasks.list", model.JSON(map[string]any{})); err == nil {
		t.Fatal("unbounded legacy list")
	}
	ctx := context.WithValue(t.Context(), activityContextKey{}, activityContext{owner: "owner", task: "task-000"})
	result := strings.Repeat("z", 2<<20)
	n.finishTask("task-000", ctx, result, nil, nil)
	task := n.tasks["task-000"]
	if task.ResultArtifact == nil || len(task.Result) != 0 || len(task.Artifacts) != 0 {
		t.Fatal("large result not separated from outputs")
	}
	var out bytes.Buffer
	if err := n.Download(t.Context(), *task.ResultArtifact, 0, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), model.JSON(result)) {
		t.Fatal("result content changed")
	}
}

func TestArtifactBudgetPinsAndStagingCleanup(t *testing.T) {
	n := localNode(t, func(c *Config) { c.MaxArtifactBytes = 1024; c.PartialRetentionHours = 1 })
	if _, err := n.importArtifact(t.Context(), strings.NewReader(strings.Repeat("x", 2048)), "too-big"); err == nil {
		t.Fatal("quota exceeded")
	}
	if n.artifactUsed != 0 {
		t.Fatal("failed import leaked bytes", n.artifactUsed)
	}
	a, err := n.importArtifact(t.Context(), strings.NewReader("content"), "small")
	if err != nil {
		t.Fatal(err)
	}
	unpin, err := n.pinArtifact(t.Context(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = n.artifactMethod(t.Context(), n.Identity.ID, "artifacts.delete", model.JSON(map[string]string{"id": a.ID})); err == nil {
		t.Fatal("deleted active reader")
	}
	unpin()
	if _, err = n.artifactMethod(t.Context(), n.Identity.ID, "artifacts.delete", model.JSON(map[string]string{"id": a.ID})); err != nil {
		t.Fatal(err)
	}
	if n.artifactUsed != 0 {
		t.Fatal("deletion failed accounting", n.artifactUsed)
	}
	orphan := filepath.Join(n.Config.DataDir, "artifacts", ".import-abandoned")
	if err = os.WriteFile(orphan, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	n.chargeArtifact(orphan, 5)
	old := time.Now().Add(-2 * time.Hour)
	if err = os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	if err = n.pruneArtifacts(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(orphan); !os.IsNotExist(err) || n.artifactUsed != 0 {
		t.Fatal("orphan not reclaimed", err, n.artifactUsed)
	}
	// A crash leaves fresh staging that startup removes instead of counting.
	if err = os.WriteFile(orphan, []byte("crashed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = n.loadArtifactUsage(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(orphan); !os.IsNotExist(err) || n.artifactUsed != 0 {
		t.Fatal("startup kept or charged crashed import staging", err, n.artifactUsed)
	}
}

// Something removes a staged file while it is written, another transfer releases
// its charge, and then the write fails. That must not add to the budget.
func TestArtifactWriteFailsAfterItsChargeWasReleased(t *testing.T) {
	n := localNode(t, func(c *Config) { c.MaxArtifactBytes = 1024 })
	name := strings.Repeat("a", 64) + ".partial"
	w := &artifactBudgetWriter{node: n, name: name, writer: writerFunc(func([]byte) (int, error) {
		n.artifactBudgetMu.Lock()
		defer n.artifactBudgetMu.Unlock()
		n.artifactBudgetLocked(1024)
		return 0, errors.New("quota exceeded")
	})}
	if _, err := w.Write(make([]byte, 512)); err == nil || n.artifactUsed != 0 || len(n.artifactCharged) != 0 {
		t.Fatal(err, n.artifactUsed, n.artifactCharged)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func TestArtifactCleanupReclaimsRedundantPartialOnly(t *testing.T) {
	// Without its content, a recorded artifact has the partial from a repair.
	for _, lost := range []bool{false, true} {
		n := localNode(t, func(c *Config) { c.PartialRetentionHours = 1 })
		a, err := n.importArtifact(t.Context(), strings.NewReader("retained"), "output")
		if err != nil {
			t.Fatal(err)
		}
		task := recentTask("retained-task", time.Now())
		task.Artifacts = []model.Artifact{a}
		n.tasks[task.ID] = task
		want := a.Size
		if lost {
			if err = n.removeArtifactData(n.artifactPath(a.ID)); err != nil {
				t.Fatal(err)
			}
			want = 0
		}
		path := n.artifactPath(a.ID) + ".partial"
		if err = os.WriteFile(path, []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
		n.chargeArtifact(path, 7)
		if err = n.pruneArtifacts(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err = os.Stat(path); err != nil {
			t.Fatal("a recent partial was removed", err)
		}
		old := time.Now().Add(-2 * time.Hour)
		if err = os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		if err = n.pruneArtifacts(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err = os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("redundant staging retained", err)
		}
		if _, err = os.Stat(n.artifactPath(a.ID)); os.IsNotExist(err) != lost || n.artifactUsed != want {
			t.Fatal("published blob lost", err, n.artifactUsed)
		}
		if _, err = n.storedArtifact(a.ID); err != nil {
			t.Fatal("record lost", err)
		}
	}
}
