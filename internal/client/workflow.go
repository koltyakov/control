package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
)

type WorkflowReconciliation struct {
	Parent   model.TaskSummary     `json:"parent"`
	Steps    []WorkflowObservation `json:"steps"`
	Complete bool                  `json:"complete"`
}

// NotStarted means the terminal coordinator recorded no child for the step and
// its destination reports no such task. When echoes the plan's step condition.
type WorkflowObservation struct {
	Name   string             `json:"name"`
	Target string             `json:"target"`
	ID     string             `json:"id"`
	When   string             `json:"when,omitempty"`
	Task   *model.TaskSummary `json:"task,omitempty"`
	// ObservedState is diagnostic only. The child matched locally, but an
	// upstream record was unavailable to verify its input provenance.
	ObservedState  string `json:"observedState,omitempty"`
	NotStarted     bool   `json:"notStarted,omitempty"`
	Error          string `json:"error,omitempty"`
	Code           string `json:"code,omitempty"`
	Outcome        string `json:"outcome,omitempty"`
	ErrorTruncated bool   `json:"errorTruncated,omitempty"`
}

// workerTaskNotFound is the destination's reply for an ID it never accepted.
// Pruned tasks keep tombstones and are reported as pruned instead.
const workerTaskNotFound = "task not found"

// ReconcileWorkflow reads the persisted plan and each stable child ID using the
// account owner's authority. It never resubmits a child or restores a grant.
func (c Client) ReconcileWorkflow(ctx context.Context, target, id string) (WorkflowReconciliation, error) {
	return c.reconcileWorkflow(ctx, target, id, nil)
}

// reconcileWorkflow optionally reports, after each child query, how many
// children were queried and how many are terminal. progress must not block.
func (c Client) reconcileWorkflow(ctx context.Context, target, id string, progress func(queried, terminal, total int)) (WorkflowReconciliation, error) {
	return workflowReader{call: c.Call, progress: progress}.reconcile(ctx, target, id)
}

type workflowReader struct {
	call     func(context.Context, string, string, any, any) error
	progress func(queried, terminal, total int)
	vault    bool
}

func (r workflowReader) reconcile(ctx context.Context, target, id string) (WorkflowReconciliation, error) {
	var report WorkflowReconciliation
	observe, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var parent model.Task
	if err := r.call(observe, target, "tasks.get", map[string]any{"id": id}, &parent); err != nil {
		return report, err
	}
	report.Parent = model.SummarizeTask(parent)
	if parent.ID != id || parent.Spec.ID != id || parent.Pruned || parent.Spec.Capability != "workflow.run" {
		return report, errors.New("reconciliation requires a retained workflow.run task")
	}
	var plan model.WorkflowPlan
	if err := json.Unmarshal(parent.Spec.Args, &plan); err != nil {
		return report, err
	}
	ordered, err := plan.Ordered()
	if err != nil {
		return report, err
	}
	// A terminal coordinator's retained result lists every child it observed.
	// Uncertain submissions are absent too, so absence alone proves nothing.
	var recorded map[string]json.RawMessage
	if r.vault || !parent.Terminal() || len(parent.Result) == 0 || json.Unmarshal(parent.Result, &recorded) != nil {
		recorded = nil
	}
	report.Steps = make([]WorkflowObservation, len(plan.Steps))
	index := make(map[string]int, len(plan.Steps))
	evidence := make([]workflowEvidence, len(plan.Steps))
	jobs := make(chan int, len(plan.Steps))
	for i, step := range plan.Steps {
		index[step.Name] = i
		report.Steps[i] = WorkflowObservation{Name: step.Name, Target: step.Target, ID: step.Task.ID, When: step.When}
		jobs <- i
	}
	close(jobs)
	var counted sync.Mutex
	queried, terminal := 0, 0
	count := func(task *model.TaskSummary) {
		if r.progress == nil {
			return
		}
		counted.Lock()
		defer counted.Unlock()
		queried++
		if task != nil && (model.Task{State: task.State}).Terminal() {
			terminal++
		}
		r.progress(queried, terminal, len(plan.Steps))
	}
	var wg sync.WaitGroup
	var denied sync.Once
	var authorization error
	for range min(8, len(plan.Steps)) {
		wg.Go(func() {
			for i := range jobs {
				observation := &report.Steps[i]
				if observation.ID == "" {
					observation.Error = "plan has no stable child ID; consult the workflow log"
					count(nil)
					continue
				}
				poll, done := context.WithTimeout(observe, 6*time.Second)
				var task model.Task
				err := poll.Err()
				if err == nil {
					err = r.call(poll, observation.Target, "tasks.get", map[string]any{"id": observation.ID}, &task)
				}
				done()
				if err != nil {
					if r.vault && VaultAuthorizationError(err) {
						denied.Do(func() { authorization = err })
					}
					rpc := model.OperationError(err, "unknown")
					observation.Error, observation.Code, observation.Outcome = rpc.Message, rpc.Code, rpc.Outcome
					if _, ok := recorded[observation.Name]; recorded != nil && !ok && errors.Is(err, model.ErrReplied) && rpc.Message == workerTaskNotFound {
						observation.NotStarted = true
					}
					if len(observation.Error) > 1024 {
						observation.Error = strings.Clone(observation.Error[:1024])
						observation.ErrorTruncated = true
					}
					count(nil)
					continue
				}
				if task.Pruned {
					observation.unverified("child task was pruned; cannot verify its instruction")
					count(nil)
					continue
				}
				proof, matches := childInstruction(plan.Steps[i], task, parent.Owner, plan.Steps, index)
				if !matches {
					observation.unverified("child task does not match the planned instruction")
					count(nil)
					continue
				}
				evidence[i] = proof
				summary := model.SummarizeTask(task)
				observation.Task = &summary
				count(&summary)
			}
		})
	}
	wg.Wait()
	if authorization != nil {
		return report, authorization
	}
	// A consumer may have answered first. Verify each edge against the
	// producer's actual output, in dependency order, without another query.
	for _, step := range ordered {
		i := index[step.Name]
		if report.Steps[i].Task == nil {
			continue
		}
		missing := false
		for k, input := range step.Inputs {
			j := index[input.Step]
			source := report.Steps[j].Task
			if source == nil {
				// Still check the other inputs. A proven mismatch must take
				// precedence over missing evidence for a different input.
				missing = true
				continue
			}
			outputs := evidence[j].outputs
			if source.State != "succeeded" || input.Artifact >= len(outputs) || outputs[input.Artifact] != evidence[i].inputs[k] {
				report.Steps[i].unverified("cannot match child input to the planned upstream output")
				break
			}
		}
		if o := &report.Steps[i]; missing && o.Task != nil {
			o.ObservedState = o.Task.State
			o.Task = nil
			o.Code, o.Outcome, o.Error = "workflow_upstream_unverified", "unknown", "cannot verify child input without a verified upstream task"
		}
	}
	report.Complete = true
	for _, observation := range report.Steps {
		if observation.Task == nil || observation.Task.State != "succeeded" {
			report.Complete = false
		}
	}
	// Internal observation deadlines leave useful partial reports. Explicit
	// caller cancellation also returns its cause after every query has stopped.
	return report, ctx.Err()
}

func (o *WorkflowObservation) unverified(message string) {
	o.Task = nil
	o.Code, o.Outcome, o.Error = "workflow_child_unverified", "unknown", message
}

// Keep only content identities between queries, never child arguments,
// payloads or tokens. A zero identity cannot match a valid input.
type workflowArtifact struct {
	id   string
	size int64
}

type workflowEvidence struct {
	inputs, outputs []workflowArtifact
}

func childInstruction(step model.WorkflowStep, task model.Task, owner string, steps []model.WorkflowStep, index map[string]int) (workflowEvidence, bool) {
	var evidence workflowEvidence
	if task.ID != step.Task.ID || task.Owner != owner || step.Task.Capability == "" || len(task.Spec.Inputs) != len(step.Task.Inputs)+len(step.Inputs) {
		return evidence, false
	}
	// The coordinator appends granted inputs after all literal inputs. Only
	// that suffix is dynamic. Compare the rest exactly as task admission does.
	literal := len(step.Task.Inputs)
	actual := task.Spec
	actual.Inputs = actual.Inputs[:literal]
	want, err := step.Task.Normalized()
	if err != nil {
		return evidence, false
	}
	got, err := actual.Normalized()
	if err != nil || !bytes.Equal(model.JSON(want), model.JSON(got)) {
		return evidence, false
	}
	for i, input := range step.Inputs {
		source := steps[index[input.Step]]
		v := task.Spec.Inputs[literal+i]
		a := v.Artifact
		if v.Path != input.Path || a.Node != source.Target || a.ID == "" || a.SHA256 != a.ID || a.Size < 0 ||
			!recordedGrantMatches(a, source.Task.ID, input.Artifact, step.Target) {
			return evidence, false
		}
		evidence.inputs = append(evidence.inputs, workflowArtifact{a.ID, a.Size})
	}
	evidence.outputs = make([]workflowArtifact, len(task.Artifacts))
	for i, a := range task.Artifacts {
		if a.Node == step.Target && a.SHA256 == a.ID {
			evidence.outputs[i] = workflowArtifact{a.ID, a.Size}
		}
	}
	return evidence, true
}

// Compare historical metadata only. The worker checked the signature and
// expiry at admission. An expired grant must not prevent later observation,
// and even matching claims must agree with the separately read source task.
func recordedGrantMatches(a model.Artifact, taskID string, output int, recipient string) bool {
	body, signature, ok := strings.Cut(a.Grant, ".")
	if !ok || signature == "" {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	var grant model.ArtifactGrant
	return err == nil && json.Unmarshal(raw, &grant) == nil && grant.TaskID == taskID &&
		grant.Output == output && grant.Subject == recipient && grant.Artifact == a.ID
}
