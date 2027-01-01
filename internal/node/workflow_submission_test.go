package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

// submissionFixture runs workflows on first with steps on both nodes, and
// observes what second answers to each submission.
type submissionFixture struct {
	*lifetimeFixture
	mu sync.Mutex
	// replies counts second's receipts for tasks.start, as "TASK/STATUS".
	replies map[string]int
	// lose, when set, picks an acceptance whose reply never arrives.
	lose func(id string) bool
	// decide, when set, replaces second's decision about a request under a grant.
	decide func() (model.FleetVaultDecision, error)
	// decided counts those, and gateReads first's own decisions for its gate.
	decided, gateReads int
}

func newSubmissionFixture(t *testing.T, relay bool, prepare ...func(*Node)) *submissionFixture {
	t.Helper()
	f := &submissionFixture{replies: map[string]int{}}
	filter := func(r *model.Response) bool {
		if r.Submission == nil {
			return true
		}
		f.mu.Lock()
		f.replies[r.Submission.TaskID+"/"+r.Submission.Status]++
		lose := f.lose
		f.mu.Unlock()
		return lose == nil || !lose(r.Submission.TaskID)
	}
	f.lifetimeFixture = newPreparedLifetimeFixture(t, relay, false, filter, func(n *Node) {
		check := n.fleetVault.check
		n.fleetVault.check = func(ctx context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
			// A check without an issuer is a grant's recheck. Issuing grants
			// and the test's own requests stay unaffected.
			f.mu.Lock()
			decide := f.decide
			if n.Config.Name != "second" || q.Issuer != "" {
				decide = nil
			}
			if decide != nil {
				f.decided++
			}
			f.mu.Unlock()
			if decide != nil {
				return decide()
			}
			decision, err := check(ctx, q)
			if err == nil && q.Issuer == "" && slices.Equal(q.MachineIDs, []string{n.Identity.ID}) && n.Config.Name == "first" {
				f.mu.Lock()
				f.gateReads++
				f.mu.Unlock()
			}
			return decision, err
		}
		for _, apply := range prepare {
			apply(n)
		}
	}, func(c *Config) { c.MaxTasks = 4 })
	return f
}

func (f *submissionFixture) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// unreachableGateway is second's view of a gateway that only it cannot reach.
func unreachableGateway() (model.FleetVaultDecision, error) {
	return model.FleetVaultDecision{}, errors.New("gateway unreachable")
}

func (f *submissionFixture) decisions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.decided
}

// start submits steps as one workflow.
func (f *submissionFixture) start(t *testing.T, parallel int, steps ...model.WorkflowStep) {
	t.Helper()
	spec := model.TaskSpec{ID: "submission", Capability: "workflow.run", Args: model.JSON(map[string]any{"steps": steps, "maxParallel": parallel})}
	if err := f.client.Call(f.ctx, "first", "tasks.start", spec, nil); err != nil {
		t.Fatal(err)
	}
}

// waitGate waits until the blocking step "gate" runs on first and first has
// admitted its own status read of it. That read then returns without the gateway,
// so an outage from here on hits exactly the next step.
func (f *submissionFixture) waitGate(t *testing.T) {
	t.Helper()
	f.waitEntered(t)
	eventually(t, f.ctx, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.gateReads >= 2 })
}

// loseGateway stops the gateway and waits until both nodes noticed. Until then a
// request can still be written to a relay session that is already dead, which
// leaves its outcome unknown, so the workflow rightly does not repeat it. A node
// closes its relay sessions before it tries to reconnect.
func (f *submissionFixture) loseGateway(t *testing.T) {
	t.Helper()
	failures := func(n *Node) int64 { return n.Peer.Stats().GatewayConnectFailures }
	first, second := failures(f.first), failures(f.second)
	f.gateway.stop()
	eventually(t, f.ctx, func() bool { return failures(f.first) > first && failures(f.second) > second })
}

func (f *submissionFixture) workflowLog() string {
	b, _ := os.ReadFile(f.first.logPath("submission"))
	return string(b)
}

func (f *submissionFixture) retries() int {
	return strings.Count(f.workflowLog(), "was not accepted; retrying")
}

// parent reads the workflow without the network.
func (f *submissionFixture) parent() model.Task {
	f.first.mu.Lock()
	defer f.first.mu.Unlock()
	return *f.first.tasks["submission"]
}

func (f *submissionFixture) wait(t *testing.T) model.Task {
	t.Helper()
	eventually(t, f.ctx, func() bool { return f.parent().Terminal() })
	return f.parent()
}

// assertOnce checks that second accepted a child exactly once and ran it once.
func (f *submissionFixture) assertOnce(t *testing.T, id string) {
	t.Helper()
	f.mu.Lock()
	accepted, existing := f.replies[id+"/accepted"], f.replies[id+"/existing"]
	f.mu.Unlock()
	if accepted != 1 || existing != 0 || f.ran(id) != 1 {
		t.Fatalf("%s: accepted %d times, submitted again %d times, ran %d times\n%s", id, accepted, existing, f.ran(id), f.workflowLog())
	}
}

func (f *submissionFixture) assertNeverAccepted(t *testing.T, id string) {
	t.Helper()
	f.second.mu.Lock()
	task := f.second.tasks[id]
	f.second.mu.Unlock()
	if task != nil || f.ran(id) != 0 {
		t.Fatalf("%s was accepted: %+v, ran %d times\n%s", id, task, f.ran(id), f.workflowLog())
	}
}

func submissionStep(name, target string, block bool, needs ...string) model.WorkflowStep {
	return model.WorkflowStep{Name: name, Target: target, Task: lifetimeTask("child-"+name, block), Needs: needs}
}

func submissionCleanup(name, target string, needs ...string) model.WorkflowStep {
	step := submissionStep(name, target, false, needs...)
	step.When = model.WorkflowWhenAlways
	return step
}

func withInput(step model.WorkflowStep, source string) model.WorkflowStep {
	if err := json.Unmarshal(model.JSON([]map[string]any{{"step": source, "artifact": 0, "path": "input"}}), &step.Inputs); err != nil {
		panic(err)
	}
	return step
}

func withOutput(step model.WorkflowStep, block bool) model.WorkflowStep {
	step.Task.Args, step.Task.Outputs = model.JSON(map[string]bool{"output": true, "block": block}), []string{"output"}
	return step
}

// The gateway is gone when the step before finishes. Without a session the next
// step cannot be sent. Over an existing direct session it arrives, but its
// machine cannot ask the gateway to admit it, and neither can the coordinator
// for a step of its own.
func TestWorkflowStepWaitsOutGatewayRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		relay    bool
		session  bool
		target   string
		expected string // In the first retry.
	}{
		{"relay/new session", true, false, "second", "gateway disconnected"},
		{"relay/existing session", true, true, "second", "gateway disconnected"},
		{"direct/new session", false, false, "second", "gateway disconnected"},
		{"direct/existing session", false, true, "second", "fleet vault decision unavailable"},
		{"coordinator", false, false, "first", "fleet vault decision unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSubmissionFixture(t, tc.relay)
			steps := []model.WorkflowStep{submissionStep("gate", "first", true)}
			if tc.session {
				steps = []model.WorkflowStep{submissionStep("warm", "second", false), submissionStep("gate", "first", true, "warm")}
			}
			f.start(t, 1, append(steps, submissionStep("b", tc.target, false, "gate"), submissionCleanup("after", tc.target, "b"))...)
			f.waitGate(t)
			f.loseGateway(t)
			f.release()
			eventually(t, f.ctx, func() bool { return f.retries() >= 2 })
			if parent := f.parent(); parent.Terminal() || f.ran("child-b") != 0 || f.ran("child-after") != 0 {
				t.Fatalf("the step did not wait: %s %s\n%s", parent.State, parent.Error, f.workflowLog())
			}
			f.gateway.restore()
			if parent := f.wait(t); parent.State != "succeeded" {
				t.Fatalf("the outage failed the workflow: %s\n%s", parent.Error, f.workflowLog())
			}
			_, retry, _ := strings.Cut(f.workflowLog(), "retrying: ")
			if line, _, _ := strings.Cut(retry, "\n"); !strings.Contains(line, tc.expected) {
				t.Fatalf("first refusal was %q, want %q", line, tc.expected)
			}
			if strings.Count(f.workflowLog(), "task=child-b\n") != 1 {
				t.Fatalf("the step was announced more than once:\n%s", f.workflowLog())
			}
			if tc.target == "first" {
				if f.ran("child-b") != 1 || f.ran("child-after") != 1 {
					t.Fatal("a local child did not run once", f.ran("child-b"), f.ran("child-after"))
				}
				return
			}
			f.assertOnce(t, "child-b")
			f.assertOnce(t, "child-after")
			if tc.session {
				f.assertOnce(t, "child-warm")
			}
		})
	}
}

// Only the target cannot reach the gateway. It refuses before admission, so the
// same submission may arrive again.
func TestWorkflowStepWaitsForTargetsDecision(t *testing.T) {
	t.Parallel()
	for _, relay := range []bool{false, true} {
		t.Run(fmt.Sprintf("relay=%v", relay), func(t *testing.T) {
			t.Parallel()
			f := newSubmissionFixture(t, relay)
			f.set(func() { f.decide = unreachableGateway })
			f.start(t, 1, submissionStep("a", "second", false))
			eventually(t, f.ctx, func() bool { return f.decisions() >= 3 })
			f.assertNeverAccepted(t, "child-a")
			f.set(func() { f.decide = nil })
			if parent := f.wait(t); parent.State != "succeeded" {
				t.Fatalf("unavailable decision failed the workflow: %s\n%s", parent.Error, f.workflowLog())
			}
			f.assertOnce(t, "child-a")
			f.assertTransport(t)
		})
	}
}

// The gateway stops after the worker accepted the child and before its reply
// arrives. The worker may have the task, so nothing is submitted again.
func TestWorkflowUncertainSubmissionIsNotRepeated(t *testing.T) {
	t.Parallel()
	for _, relay := range []bool{false, true} {
		t.Run(fmt.Sprintf("relay=%v", relay), func(t *testing.T) {
			t.Parallel()
			f := newSubmissionFixture(t, relay)
			f.set(func() {
				f.lose = func(id string) bool {
					if id != "child-b" {
						return false
					}
					f.gateway.stop()
					return true
				}
			})
			f.start(t, 1, submissionStep("a", "second", false), submissionStep("b", "second", false, "a"),
				submissionStep("c", "second", false, "b"), submissionCleanup("after", "first", "b"))
			parent := f.wait(t)
			f.gateway.restore()
			if parent.State != "failed" || !strings.HasPrefix(parent.Error, "submit b (task child-b on ") || strings.Contains(parent.Error, "nothing was submitted") ||
				!strings.Contains(parent.Error, "the outcome of step b is unknown; reconcile it") {
				t.Fatal("lost acceptance was not reported as unknown", parent.State, parent.Error)
			}
			if f.retries() != 0 {
				t.Fatalf("an uncertain submission was repeated:\n%s", f.workflowLog())
			}
			eventually(t, f.ctx, func() bool { return f.ran("child-b") == 1 })
			f.assertOnce(t, "child-b")
			f.assertNeverAccepted(t, "child-c")
			if f.ran("child-after") != 0 {
				t.Fatal("cleanup started behind an unknown child")
			}
		})
	}
}

func TestWorkflowPermanentRefusalIsNotRepeated(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		refuse func(*testing.T, *submissionFixture)
		want   string
	}{
		{"fleet lock denial", func(_ *testing.T, f *submissionFixture) {
			f.set(func() {
				f.decide = func() (model.FleetVaultDecision, error) { return model.FleetVaultDecision{}, nil }
			})
		}, "nothing was submitted: fleet vault policy does not allow"},
		{"lease", func(t *testing.T, f *submissionFixture) {
			if err := f.client.Call(f.ctx, "second", "leases.acquire", map[string]int{"ttlSeconds": 60}, nil); err != nil {
				t.Fatal(err)
			}
		}, "node has an exclusive lease"},
		{"disabled machine", func(_ *testing.T, f *submissionFixture) { f.second.work.SetDisabled(true) }, "machine is disabled"},
		{"revoked grant", func(t *testing.T, f *submissionFixture) { f.revoke(t, "child-b") }, "delegation is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSubmissionFixture(t, true)
			f.start(t, 1, submissionStep("gate", "first", true), submissionStep("b", "second", false, "gate"))
			f.waitGate(t)
			tc.refuse(t, f)
			f.release()
			if parent := f.wait(t); parent.State != "failed" || !strings.Contains(parent.Error, tc.want) {
				t.Fatalf("got %s %q, want %q", parent.State, parent.Error, tc.want)
			}
			f.mu.Lock()
			rejected, decided := f.replies["child-b/rejected"], f.decided
			f.mu.Unlock()
			if f.retries() != 0 || rejected > 1 || decided > 1 {
				t.Fatalf("a permanent refusal was repeated: %d rejected, %d decided\n%s", rejected, decided, f.workflowLog())
			}
			f.assertNeverAccepted(t, "child-b")
		})
	}
}

// revoke withdraws a child's grant on second.
func (f *submissionFixture) revoke(t *testing.T, id string) {
	t.Helper()
	for _, grant := range f.grants(t, "second") {
		if grant.TaskID() == id {
			if err := f.client.Call(f.ctx, "second", "access.revoke", map[string]string{"id": grant.ID}, nil); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("no grant for", id)
}

// Whatever ends the workflow also ends the wait, long before the next attempt is
// due. Only the worker knows of a revoked grant, so that ends the wait with the
// next attempt, even while the worker still cannot reach the gateway.
func TestWorkflowStopsWaitingToSubmit(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"cancel", "shutdown", "sibling", "revocation"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			f := newSubmissionFixture(t, true)
			f.set(func() { f.decide = unreachableGateway })
			sibling := submissionStep("sibling", "first", true)
			sibling.Task.Args = model.JSON(map[string]bool{"block": true, "fail": true})
			steps := []model.WorkflowStep{submissionStep("b", "second", false), submissionCleanup("after", "first", "b")}
			if how != "revocation" {
				steps = append(steps, sibling)
			}
			f.start(t, 2, steps...)
			if how != "revocation" {
				f.waitEntered(t)
			}
			// The attempt after the fifth refusal is four seconds away.
			eventually(t, f.ctx, func() bool { return f.retries() >= 5 })
			if f.ran("child-after") != 0 {
				t.Fatal("cleanup started before its dependency settled")
			}
			ended, prompt := time.Now(), 2*time.Second
			switch how {
			case "cancel":
				// The gateway stops too, so the wait must not depend on it.
				f.gateway.stop()
				f.first.mu.Lock()
				cancel := f.first.cancels["submission"]
				f.first.mu.Unlock()
				cancel()
			case "shutdown":
				if err := f.first.Close(); err != nil {
					t.Fatal(err)
				}
			case "sibling":
				f.release()
			case "revocation":
				f.revoke(t, "child-b")
				prompt += 4 * time.Second
			}
			parent := f.wait(t)
			if took := time.Since(ended); took > prompt {
				t.Fatalf("the wait went on for %v\n%s", took, f.workflowLog())
			}
			f.assertNeverAccepted(t, "child-b")
			log := f.workflowLog()
			switch how {
			case "cancel":
				if parent.State != "cancelled" || !strings.Contains(log, "nothing was submitted: stopped retrying (context canceled)") || f.ran("child-after") != 0 {
					t.Fatalf("got %s %q\n%s", parent.State, parent.Error, log)
				}
			case "shutdown":
				if parent.State != "interrupted" || f.ran("child-after") != 0 {
					t.Fatal("shutdown did not interrupt the workflow", parent.State, parent.Error)
				}
			case "sibling":
				// The step did not start, so its cleanup may follow.
				if parent.State != "failed" || parent.Error != "step sibling: lifetime fixture failure" || f.ran("child-after") != 1 ||
					!strings.Contains(log, "nothing was submitted: stopped retrying (another step failed)") {
					t.Fatalf("got %s %q\n%s", parent.State, parent.Error, log)
				}
			case "revocation":
				if parent.State != "failed" || !strings.Contains(parent.Error, "delegation is missing") {
					t.Fatalf("got %s %q\n%s", parent.State, parent.Error, log)
				}
			}
		})
	}
}

// After the limit the outcome is known, so the error says so and cleanup runs.
func TestWorkflowSubmissionLimit(t *testing.T) {
	t.Parallel()
	f := newSubmissionFixture(t, true, func(n *Node) { n.stepSubmitTime = time.Second })
	f.set(func() { f.decide = unreachableGateway })
	f.start(t, 1, submissionStep("b", "second", false), submissionStep("c", "first", false, "b"), submissionCleanup("after", "first", "b"))
	parent := f.wait(t)
	if parent.State != "failed" || !strings.HasPrefix(parent.Error, "submit b (task child-b on ") || !strings.Contains(parent.Error, "nothing was submitted: gave up after ") ||
		!strings.Contains(parent.Error, "gateway unreachable") {
		t.Fatal("unexpected error after the limit", parent.State, parent.Error)
	}
	if f.retries() == 0 || f.ran("child-c") != 0 || f.ran("child-after") != 1 {
		t.Fatalf("unexpected steps after the limit: %d %d\n%s", f.ran("child-c"), f.ran("child-after"), f.workflowLog())
	}
	f.assertNeverAccepted(t, "child-b")
}

// A waiting step holds its slot like any unfinished child, and leaves the other
// slots to independent steps.
func TestWorkflowIndependentStepsContinueWhileOneWaits(t *testing.T) {
	t.Parallel()
	f := newSubmissionFixture(t, true)
	f.set(func() { f.decide = unreachableGateway })
	f.start(t, 2, submissionStep("b", "second", false), submissionStep("free", "first", false),
		submissionStep("blocker", "first", true, "free"), submissionStep("next", "first", false, "free"), submissionCleanup("after", "first", "b"))
	f.waitEntered(t)
	eventually(t, f.ctx, func() bool { return f.retries() >= 3 })
	if f.ran("child-next") != 0 {
		t.Fatal("a third step started while two were unfinished")
	}
	f.release()
	eventually(t, f.ctx, func() bool { return f.ran("child-next") == 1 })
	if f.ran("child-after") != 0 || f.parent().Terminal() {
		t.Fatal("cleanup did not wait for the step", f.parent().State)
	}
	f.assertNeverAccepted(t, "child-b")
	f.set(func() { f.decide = nil })
	if parent := f.wait(t); parent.State != "succeeded" {
		t.Fatalf("workflow failed: %s\n%s", parent.Error, f.workflowLog())
	}
	f.assertOnce(t, "child-b")
	for _, id := range []string{"child-free", "child-blocker", "child-next", "child-after"} {
		if f.ran(id) != 1 {
			t.Fatal("step did not run once", id, f.ran(id))
		}
	}
}

// Cleanup follows a failure, so that failure does not end its wait.
func TestWorkflowCleanupWaitsToSubmitAfterFailure(t *testing.T) {
	t.Parallel()
	f := newSubmissionFixture(t, true)
	f.set(func() { f.decide = unreachableGateway })
	failing := submissionStep("a", "first", false)
	failing.Task.Args = model.JSON(map[string]bool{"fail": true})
	f.start(t, 1, failing, submissionCleanup("after", "second", "a"))
	eventually(t, f.ctx, func() bool { return f.retries() >= 2 })
	f.assertNeverAccepted(t, "child-after")
	f.set(func() { f.decide = nil })
	if parent := f.wait(t); parent.State != "failed" || parent.Error != "step a: lifetime fixture failure" {
		t.Fatalf("got %s %q\n%s", parent.State, parent.Error, f.workflowLog())
	}
	f.assertOnce(t, "child-after")
}

// The grant for an input meets the same outage before the task does.
func TestWorkflowInputGrantWaitsOutGatewayRestart(t *testing.T) {
	t.Parallel()
	for _, relay := range []bool{false, true} {
		t.Run(fmt.Sprintf("relay=%v", relay), func(t *testing.T) {
			t.Parallel()
			f := newSubmissionFixture(t, relay)
			f.start(t, 1, withOutput(submissionStep("a", "second", false), false), submissionStep("gate", "first", true, "a"),
				withInput(submissionStep("b", "second", false, "gate"), "a"))
			f.waitGate(t)
			f.loseGateway(t)
			f.release()
			eventually(t, f.ctx, func() bool { return f.retries() >= 2 })
			f.gateway.restore()
			if parent := f.wait(t); parent.State != "succeeded" {
				t.Fatalf("the outage failed the workflow: %s\n%s", parent.Error, f.workflowLog())
			}
			if !strings.Contains(f.workflowLog(), "step b: the grant for its input from step a was not accepted; retrying: ") {
				t.Fatalf("the outage did not reach the grant:\n%s", f.workflowLog())
			}
			f.assertOnce(t, "child-b")
			access := 0
			f.second.delegationMu.Lock()
			for _, s := range f.second.delegations {
				if s.grant.Method == "artifacts.open" {
					access++
				}
			}
			f.second.delegationMu.Unlock()
			if access != 1 {
				t.Fatal("refused grants left access behind", access)
			}
		})
	}
}

// A grant whose reply is lost may exist, so it is not requested again. The child
// itself was never submitted, which keeps the outcome known.
func TestWorkflowUncertainInputGrantIsNotRepeated(t *testing.T) {
	t.Parallel()
	var lost sync.Map
	f := newPreparedLifetimeFixture(t, true, false, func(r *model.Response) bool {
		var granted model.Artifact
		if r.Submission != nil || json.Unmarshal(r.Result, &granted) != nil || granted.Grant == "" {
			return true
		}
		_, again := lost.LoadOrStore("grant", true)
		if again {
			lost.Store("repeated", true)
		}
		return false
	}, nil)
	spec := model.TaskSpec{ID: "submission", Capability: "workflow.run", Args: model.JSON(map[string]any{"steps": []model.WorkflowStep{
		withOutput(submissionStep("a", "second", false), false), withInput(submissionStep("b", "second", false), "a"), submissionCleanup("after", "first", "b"),
	}})}
	if err := f.client.Call(f.ctx, "first", "tasks.start", spec, nil); err != nil {
		t.Fatal(err)
	}
	parent, err := f.client.Wait(f.ctx, "first", spec.ID)
	if err != nil || parent.State != "failed" || !strings.Contains(parent.Error, "nothing was submitted: grant for its input from step a") {
		t.Fatal("lost grant was not reported", parent.State, parent.Error, err)
	}
	if _, ok := lost.Load("grant"); !ok {
		t.Fatal("no grant was lost")
	}
	if _, ok := lost.Load("repeated"); ok {
		t.Fatal("an uncertain grant was requested again")
	}
	if f.ran("child-b") != 0 || f.ran("child-after") != 1 {
		t.Fatal("unexpected steps after a lost grant", f.ran("child-b"), f.ran("child-after"))
	}
}

// The target asks the directory for the key behind an input's grant before it
// asks for a decision. No answer is an outage there too, not a bad input.
func TestWorkflowStepWaitsForInputSourceLookup(t *testing.T) {
	t.Parallel()
	f := newSubmissionFixture(t, false)
	gate := submissionStep("gate", "first", true, "warm")
	f.start(t, 1, submissionStep("warm", "second", false), withOutput(gate, true), withInput(submissionStep("b", "second", false), "gate"))
	f.waitEntered(t)
	// Reconnecting clears the cached lookups. The direct session stays.
	f.gateway.interrupt(func(r *http.Request) bool { return r.URL.Path == "/v1/peers/"+f.first.Identity.ID })
	eventually(t, f.ctx, func() bool {
		return f.first.Peer.Stats().GatewayReconnects > 0 && f.second.Peer.Stats().GatewayReconnects > 0
	})
	f.release()
	eventually(t, f.ctx, func() bool { return f.retries() >= 2 })
	f.gateway.restore()
	if parent := f.wait(t); parent.State != "succeeded" {
		t.Fatalf("an unanswered lookup failed the workflow: %s\n%s", parent.Error, f.workflowLog())
	}
	if !strings.Contains(f.workflowLog(), "the submission of task child-b to "+f.second.Identity.ID+" was not accepted; retrying: fleet vault decision unavailable") {
		t.Fatalf("the lookup did not reach the target:\n%s", f.workflowLog())
	}
	f.assertOnce(t, "child-b")
}

// The recipient of a grant is an identity. After a gateway restart it may still
// be reconnecting while its direct sessions work.
func TestArtifactGrantToOfflineRecipient(t *testing.T) {
	t.Parallel()
	f := newLifetimeFixture(t, true, false, nil)
	if err := os.WriteFile(f.first.Config.WorkDir+"/input", []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	var a, granted model.Artifact
	if err := f.client.Call(f.ctx, "first", "artifacts.export", map[string]string{"path": "input"}, &a); err != nil {
		t.Fatal(err)
	}
	if err := f.second.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, f.ctx, func() bool {
		node, err := f.first.Peer.Lookup(f.ctx, "second")
		return err == nil && !node.Online
	})
	if err := f.client.Call(f.ctx, "first", "artifacts.grant", map[string]string{"id": a.ID, "target": "second"}, &granted); err != nil || granted.Grant == "" {
		t.Fatal("an offline recipient got no grant", err)
	}
	var proof artifactGrant
	if !f.first.decodeGrant(granted.Grant, &proof) || proof.Subject != f.second.Identity.ID {
		t.Fatal("grant names another recipient", proof)
	}
	if err := f.client.Call(f.ctx, "first", "artifacts.grant", map[string]string{"id": a.ID, "target": "stranger"}, nil); err == nil {
		t.Fatal("an unknown recipient got a grant")
	}
}

func TestStepStartRepeatsOnlyCertainRefusals(t *testing.T) {
	t.Parallel()
	transient := model.OperationError(fmt.Errorf("open lane: %w", transport.ErrTransientSetup), "not_sent")
	unavailable := &model.RPCError{Code: model.FleetVaultUnavailable, Outcome: model.OutcomeNotAccepted, Message: "unavailable"}
	remote := func(code, outcome string) error {
		return model.Response{Error: "refused", Code: code, Outcome: outcome}.Err()
	}
	for _, tc := range []struct {
		name   string
		err    error
		repeat bool
	}{
		{"setup failure", transient, true},
		{"target without a decision", remote(model.FleetVaultUnavailable, model.OutcomeNotAccepted), true},
		{"coordinator without a decision", unavailable, true},
		{"setup failure after the request left", model.OperationError(transport.ErrTransientSetup, "unknown"), false},
		{"lost reply", model.OperationError(io.EOF, "unknown"), false},
		{"setup failure of unstated outcome", transport.ErrTransientSetup, false},
		{"worker's own unsent request", remote("operation_failed", "not_sent"), false},
		{"unavailable decision after an effect", remote(model.FleetVaultUnavailable, "unknown"), false},
		{"denial", remote(model.FleetVaultDenied, model.OutcomeNotAccepted), false},
		{"low disk", remote(diskInsufficientCode, model.OutcomeNotAccepted), false},
		{"plain refusal", remote("", ""), false},
		{"unknown machine", model.OperationError(errors.New(`unknown node "gone"`), "not_sent"), false},
	} {
		sent := 0
		start := &stepStart{step: "s", log: io.Discard, limit: time.Minute, open: t.Context()}
		err := start.request(t.Context(), "it", func() error {
			if sent++; sent > 1 {
				return nil
			}
			return tc.err
		})
		if tc.repeat != (sent == 2) || tc.repeat != (err == nil) {
			t.Errorf("%s: sent %d times, returned %v", tc.name, sent, err)
		}
		if !tc.repeat && err != tc.err {
			t.Errorf("%s: error changed to %v", tc.name, err)
		}
	}
}

func TestStepStartWaitEnds(t *testing.T) {
	t.Parallel()
	refused := &model.RPCError{Code: model.FleetVaultUnavailable, Outcome: model.OutcomeNotAccepted, Message: "unavailable"}
	halted, halt := context.WithCancelCause(t.Context())
	halt(errors.New("another step failed"))
	for _, tc := range []struct {
		name     string
		deadline time.Duration
		open     context.Context // The workflow's own when nil.
		limit    time.Duration
		sent     int
		want     string
	}{
		{"limit", time.Minute, nil, 600 * time.Millisecond, 2, "gave up after "},
		{"no time at all", time.Minute, nil, 0, 1, "gave up after 0s: unavailable"},
		{"another step failed", time.Minute, halted, time.Minute, 1, "stopped retrying (another step failed): unavailable"},
		{"deadline", 100 * time.Millisecond, nil, time.Minute, 1, "stopped retrying (context deadline exceeded): unavailable"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
		if tc.open == nil {
			tc.open = ctx
		}
		var log strings.Builder
		sent := 0
		start := &stepStart{step: "s", log: &log, limit: tc.limit, open: tc.open}
		err := start.request(ctx, "it", func() error { sent++; return refused })
		cancel()
		if !notAccepted(err) || sent != tc.sent || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: sent %d times, returned %v, want %q", tc.name, sent, err, tc.want)
		}
		if tc.open == halted && log.Len() != 0 {
			t.Errorf("%s: announced a retry that never comes: %s", tc.name, log.String())
		}
	}
	// One limit covers every request of a step.
	start := &stepStart{step: "s", log: io.Discard, limit: 600 * time.Millisecond, open: t.Context()}
	sent := 0
	if err := start.request(t.Context(), "grant", func() error {
		if sent++; sent == 1 {
			return refused
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := start.request(t.Context(), "task", func() error { return refused }); err == nil || !strings.HasPrefix(err.Error(), "gave up after") {
		t.Fatal("a second request started a new limit", err)
	}
}
