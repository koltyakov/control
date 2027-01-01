package node

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/clipboard"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/upload"
)

func requireRefusal(t *testing.T, err error, code, message string) {
	t.Helper()
	outcome := model.OutcomeNotAccepted
	if code == model.TaskIDUsed { // Another task has the ID and may have run.
		outcome = "unknown"
	}
	response := model.ErrorResponse(err)
	if err == nil || response.Code != code || response.Outcome != outcome || !strings.Contains(response.Error, message) {
		t.Fatalf("want %s/%s %q, got %+v", code, outcome, message, response)
	}
}

// A submission refused before acceptance says so in its outcome, on the paths
// that the local API and peers share.
func TestRefusedSubmissionIsNotAccepted(t *testing.T) {
	n := localNode(t, nil)
	ctx := t.Context()
	submit := func(ctx context.Context, spec any) (*model.TaskSubmissionReceipt, error) {
		_, receipt, err := n.dispatchWithReceipt(ctx, n.Identity.ID, "tasks.start", model.JSON(spec))
		return receipt, err
	}
	rejected := func(receipt *model.TaskSubmissionReceipt, id string) {
		t.Helper()
		if receipt == nil || receipt.Status != "rejected" || receipt.TaskID != id {
			t.Fatalf("receipt %+v", receipt)
		}
	}
	if _, err := submit(ctx, execSpec(t, "used", "brief")); err != nil {
		t.Fatal(err)
	}
	eventually(t, ctx, func() bool { n.mu.Lock(); defer n.mu.Unlock(); return n.tasks["used"].Terminal() })

	changed := execSpec(t, "used", "brief")
	changed.TimeoutSeconds = 77
	receipt, err := submit(ctx, changed)
	requireRefusal(t, err, model.TaskIDUsed, "a task with this ID exists")
	rejected(receipt, "used")
	// The other task counts just as much if something else is refused first.
	changed.TimeoutSeconds = 86401
	receipt, err = submit(ctx, changed)
	requireRefusal(t, err, model.TaskIDUsed, "task timeout must be 1..86400 seconds; a task with this ID already exists")
	rejected(receipt, "used")

	if err := os.WriteFile(n.taskPath("ruined"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.taskIDs["ruined"], n.damagedTasks = "ruined", map[string]bool{"ruined": true}
	n.mu.Unlock()
	_, err = submit(ctx, execSpec(t, "ruined", "brief"))
	requireRefusal(t, err, model.TaskIDUsed, "may have run")

	_, err = submit(ctx, model.TaskSpec{ID: "unknown", Capability: "no.such"})
	requireRefusal(t, err, "operation_failed", "unknown capability")
	_, err = submit(ctx, json.RawMessage(`{"id":7}`))
	requireRefusal(t, err, "operation_failed", "id")
	expired := execSpec(t, "expired", "brief")
	expired.LeaseID = "gone"
	_, err = submit(ctx, expired)
	requireRefusal(t, err, "operation_failed", "lease expired or does not exist")

	if _, err = n.dispatch(ctx, n.Identity.ID, "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 60})); err != nil {
		t.Fatal(err)
	}
	receipt, err = submit(ctx, execSpec(t, "leased", "brief"))
	requireRefusal(t, err, "node_leased", "exclusive lease")
	rejected(receipt, "leased")
	// The refusal stays recognizable for the standing rules, which retry it.
	if !errors.As(err, new(temporaryRefusal)) {
		t.Fatal("lost the cause of the refusal", err)
	}
	if _, err := os.Stat(n.taskPath("leased")); !os.IsNotExist(err) {
		t.Fatal("refusal left a record", err)
	}

	// A caller that has gone cannot tell which part of admission ended.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = submit(gone, execSpec(t, "gone", "brief")); err == nil || model.ErrorResponse(err).Outcome != "unknown" {
		t.Fatalf("cancelled submission: %v", err)
	}
	// An accepted task's own result is not a refusal of its submission.
	if _, err = submit(ctx, execSpec(t, "used", "brief")); err != nil {
		t.Fatal(err)
	}
}

func TestLeaseRefusalIsNotAccepted(t *testing.T) {
	n := localNode(t, nil)
	call := func(owner, method string, q any) (model.Lease, error) {
		value, err := n.leaseMethod(owner, method, model.JSON(q))
		lease, _ := value.(model.Lease)
		return lease, err
	}
	_, err := call("a", "leases.acquire", map[string]int{"ttlSeconds": -1})
	requireRefusal(t, err, "operation_failed", "lease TTL")
	lease, err := call("a", "leases.acquire", map[string]int{"ttlSeconds": 60})
	if err != nil {
		t.Fatal(err)
	}
	_, err = call("b", "leases.acquire", map[string]int{"ttlSeconds": 60})
	requireRefusal(t, err, "node_leased", "node is already leased")
	_, err = call("b", "leases.release", map[string]string{"id": lease.ID})
	requireRefusal(t, err, "operation_failed", "lease not found or owned by another caller")
	if _, err = call("a", "leases.release", map[string]string{"id": lease.ID}); err != nil {
		t.Fatal(err)
	}
	// A failed write can still have reached the disk.
	path := filepath.Join(n.Config.DataDir, "lease.json")
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(path, "occupied"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = call("a", "leases.acquire", map[string]int{"ttlSeconds": 60}); err == nil || model.ErrorResponse(err).Outcome != "unknown" {
		t.Fatalf("failed lease write: %v", err)
	}
}

// A leased node refuses clipboard streams before it reads or changes anything.
// An upload's ID can already have staged or published bytes, so its refusal
// still asks to read the status.
func TestLeasedStreamOutcomes(t *testing.T) {
	n := localNode(t, nil)
	if _, err := n.leaseMethod("a", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 60})); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, outcome string
		serve         func(net.Conn)
	}{
		{"clipboard", model.OutcomeNotAccepted, func(conn net.Conn) {
			n.serveClipboard(t.Context(), n.Identity.ID, conn, clipboard.OpenMethod, model.JSON(clipboard.Request{Protocol: clipboard.Protocol}))
		}},
		{"upload", "unknown", func(conn net.Conn) {
			n.serveUpload(t.Context(), n.Identity.ID, conn, model.JSON(upload.Request{}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer func() { _ = client.Close() }()
			_ = client.SetDeadline(time.Now().Add(10 * time.Second))
			go func() { tc.serve(server); _ = server.Close() }()
			if response := leaseStreamResponse(t, client, "node_leased"); response.Outcome != tc.outcome {
				t.Fatalf("got %+v, want outcome %s", response, tc.outcome)
			}
		})
	}
}

// Another task holds the child's ID, so the step failed, but nothing is known
// about that task and cleanup must not run behind it. The step is refused
// before its ID is compared.
func TestWorkflowReusedChildIDBlocksCleanup(t *testing.T) {
	t.Parallel()
	t.Run("invalid", func(t *testing.T) {
		t.Parallel()
		f := newSubmissionFixture(t, true)
		step := submissionStep("b", "second", false)
		step.Task.TimeoutSeconds = 86401
		requireReusedChildBlocksCleanup(t, f, step, func() {})
	})
	t.Run("revoked grant", func(t *testing.T) {
		t.Parallel()
		f := newSubmissionFixture(t, true)
		requireReusedChildBlocksCleanup(t, f, submissionStep("b", "second", false), func() { f.revoke(t, "child-b") })
	})
	t.Run("fleet lock", func(t *testing.T) {
		t.Parallel()
		f := newSubmissionFixture(t, true)
		requireReusedChildBlocksCleanup(t, f, submissionStep("b", "second", false), func() { f.set(func() { f.decide = unreachableGateway }) })
	})
}

func requireReusedChildBlocksCleanup(t *testing.T, f *submissionFixture, step model.WorkflowStep, refuse func()) {
	t.Helper()
	if err := f.client.Call(f.ctx, "second", "tasks.start", lifetimeTask("child-b", false), nil); err != nil {
		t.Fatal(err)
	}
	step.Needs = []string{"gate"}
	f.start(t, 1, submissionStep("gate", "first", true), step, submissionCleanup("after", "first", "b"))
	f.waitGate(t)
	refuse()
	f.release()
	parent := f.wait(t)
	if parent.State != "failed" || !strings.Contains(parent.Error, "a task with this ID already exists") || strings.Contains(parent.Error, "nothing was submitted") ||
		!strings.Contains(parent.Error, "the outcome of step b is unknown; reconcile it") || f.ran("child-after") != 0 {
		t.Fatalf("got %s %q, cleanup ran %d times", parent.State, parent.Error, f.ran("child-after"))
	}
}

// A leased worker certainly did not take the step, so cleanup may follow.
func TestWorkflowLeasedChildSettles(t *testing.T) {
	t.Parallel()
	f := newSubmissionFixture(t, true)
	if err := f.client.Call(f.ctx, "second", "leases.acquire", map[string]int{"ttlSeconds": 60}, nil); err != nil {
		t.Fatal(err)
	}
	f.start(t, 1, submissionStep("b", "second", false), submissionCleanup("after", "first", "b"))
	parent := f.wait(t)
	if parent.State != "failed" || !strings.Contains(parent.Error, "nothing was submitted: node has an exclusive lease") || f.ran("child-after") != 1 || f.retries() != 0 {
		t.Fatalf("got %s %q, cleanup ran %d times", parent.State, parent.Error, f.ran("child-after"))
	}
	f.assertNeverAccepted(t, "child-b")
}

// The refusal of one step is not the outcome of a workflow that ran others.
func TestWorkflowOutcomeCoversEveryStep(t *testing.T) {
	t.Parallel()
	f := newSubmissionFixture(t, true)
	if err := f.client.Call(f.ctx, "second", "leases.acquire", map[string]int{"ttlSeconds": 60}, nil); err != nil {
		t.Fatal(err)
	}
	run := func(steps ...model.WorkflowStep) *model.RPCError {
		t.Helper()
		var rpc *model.RPCError
		if err := f.client.Call(f.ctx, "first", "workflow.run", map[string]any{"steps": steps}, nil); !errors.As(err, &rpc) || rpc.Code != nodeLeased {
			t.Fatalf("workflow with a leased destination: %v", err)
		}
		return rpc
	}
	if rpc := run(submissionStep("a", "first", false), submissionStep("b", "second", false, "a")); f.ran("child-a") != 1 || rpc.Outcome != "unknown" {
		t.Fatalf("step a ran %d times, but the workflow reports %s: %v", f.ran("child-a"), rpc.Outcome, rpc)
	}
	if rpc := run(submissionStep("c", "second", false)); rpc.Outcome != model.OutcomeNotAccepted {
		t.Fatalf("nothing ran, but the workflow reports %s: %v", rpc.Outcome, rpc)
	}
}

// A delivery makes a grant first. If the recipient certainly did not take part,
// the grant must not stay and keep the artifact.
func TestRefusedDeliveryWithdrawsItsGrant(t *testing.T) {
	t.Parallel()
	source, worker, consumer := cluster(t, true, nil)
	if err := os.WriteFile(filepath.Join(worker.Config.WorkDir, "file"), []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	var a model.Artifact
	call(t, source, "worker", "artifacts.export", map[string]string{"path": "file"}, &a)
	grants := func() (count int) {
		worker.delegationMu.Lock()
		defer worker.delegationMu.Unlock()
		for _, d := range worker.delegations {
			if d.grant.Method == "artifacts.open" {
				count++
			}
		}
		return count
	}
	// Without a grant for the recipient's part, the recipient refuses it.
	_, _, err := testOpen(t, source, t.Context(), "worker", "artifacts.deliver", map[string]string{"id": a.ID, "target": consumer.Identity.ID})
	requireRefusal(t, err, "operation_failed", "peer execution requires")
	if count := grants(); count != 0 {
		t.Fatalf("%d grants remain after a refused delivery", count)
	}
	call(t, source, "worker", "artifacts.delete", map[string]string{"id": a.ID}, nil)
}

// An older recipient answers with the outcome of its failed download, although
// it changed its partial. The delivery must not pass that on.
func TestOlderRecipientsPausedDeliveryIsUncertain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		outcome string
		grant   func(*delegationState) // What the source knows instead of the request.
	}{
		"refused by the source": {model.OutcomeNotAccepted, func(*delegationState) {}},
		"grant expired":         {model.OutcomeNotAccepted, func(s *delegationState) { s.asked, s.expiresAt = false, time.Now() }},
		"source not reached":    {"not_sent", func(s *delegationState) { s.asked = false }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var f *lifetimeFixture
			var emulated atomic.Bool
			f = newLifetimeFixture(t, true, false, func(r *model.Response) bool {
				if strings.HasPrefix(r.Error, pausedTransfer) && emulated.CompareAndSwap(false, true) {
					r.Error, r.Outcome = "nested failure", tc.outcome
					f.first.delegationMu.Lock()
					for _, s := range f.first.delegations {
						if s.grant.Method == "artifacts.open" {
							tc.grant(s)
						}
					}
					f.first.delegationMu.Unlock()
				} else if strings.Contains(r.Error, "no such file") || strings.Contains(r.Error, "cannot find") {
					r.Outcome = model.OutcomeNotAccepted // The source refuses the download.
				}
				return true
			})
			if err := os.WriteFile(filepath.Join(f.first.Config.WorkDir, "file"), []byte("content"), 0o600); err != nil {
				t.Fatal(err)
			}
			var a model.Artifact
			if err := f.client.Call(f.ctx, "first", "artifacts.export", map[string]string{"path": "file"}, &a); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(f.first.artifactPath(a.ID)); err != nil {
				t.Fatal(err)
			}
			err := f.client.Call(f.ctx, "first", "artifacts.deliver", map[string]string{"id": a.ID, "target": "second"}, nil)
			if response := model.ErrorResponse(err); err == nil || !emulated.Load() || response.Error != "nested failure" || response.Outcome != "unknown" {
				t.Fatalf("got %+v", response)
			}
		})
	}
}

// A pull has already changed its partial file when the source cannot be reached.
func TestPausedPullIsUncertain(t *testing.T) {
	n := localNode(t, nil)
	id := strings.Repeat("a", 64)
	_, err := n.dispatch(t.Context(), n.Identity.ID, "artifacts.pull", model.JSON(map[string]any{"artifact": model.Artifact{Node: strings.Repeat("b", 64), ID: id, SHA256: id, Size: 1}}))
	if err == nil || !strings.Contains(err.Error(), "transfer paused") || model.ErrorResponse(err).Outcome != "unknown" {
		t.Fatalf("got %+v", model.ErrorResponse(err))
	}
}
