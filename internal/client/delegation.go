package client

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

// normalizeWorkflow uses only directory reads. Checks and submissions must
// compare the same concrete plan, including child IDs, at the coordinator.
func normalizeWorkflow(ctx context.Context, peer *transport.Peer, plan *model.WorkflowPlan, parent string) error {
	for i := range plan.Steps {
		step := &plan.Steps[i]
		destination, err := peer.Lookup(ctx, step.Target)
		if err != nil {
			return err
		}
		step.Target = destination.ID
	}
	assignWorkflowIDs(plan.Steps, parent)
	return nil
}

// Prepare authority at the destinations before instructing the coordinating
// worker. Grants are carried only by that invocation, never its local API.
func prepareDelegations(ctx context.Context, peer *transport.Peer, target, method string, params json.RawMessage) (_ json.RawMessage, grants []model.Delegation, err error) {
	capability, args := method, params
	var task model.TaskSpec
	check := method == model.TaskCheckMethod
	if method == "tasks.start" || check {
		if err = json.Unmarshal(params, &task); err != nil {
			return nil, nil, err
		}
		if check && task.Capability != "workflow.run" {
			return params, nil, nil
		}
		if task.ID == "" && !check {
			task.ID = identity.NewID()
		}
		capability, args = task.Capability, task.Args
	}
	if capability != "peers.call" && capability != "workflow.run" && method != "artifacts.deliver" && method != model.ConnectionTestMethod {
		return params, nil, nil
	}
	var workflow model.WorkflowPlan
	if capability == "workflow.run" {
		if err = json.Unmarshal(args, &workflow); err == nil {
			_, err = workflow.Ordered()
		}
		if err != nil {
			if check {
				// Preserve the coordinator's structured validation report.
				return params, nil, nil
			}
			return nil, nil, notSent(err)
		}
		if err = normalizeWorkflow(ctx, peer, &workflow, task.ID); err != nil {
			return nil, nil, notSent(err)
		}
		if check {
			// The coordinator validates the resolved IDs in its check report.
			task.Args = model.JSON(workflow)
			return model.JSON(task), nil, nil
		}
		if err = workflow.ValidateChildIDs(); err != nil {
			return nil, nil, notSent(err)
		}
	}
	coordinator, err := peer.Lookup(ctx, target)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			cleanupDelegations(ctx, peer, grants)
		}
	}()
	requestGrant := func(destination string, q model.Delegation) (model.Delegation, error) {
		q.Subject = coordinator.ID
		q.Alias = destination
		var grant model.Delegation
		err := peerCall(ctx, peer, destination, "access.grant", q, &grant)
		return grant, err
	}
	issue := func(destination string, q model.Delegation) error {
		grant, err := requestGrant(destination, q)
		if err != nil {
			return err
		}
		grants = append(grants, grant)
		return nil
	}
	switch capability {
	case model.ConnectionTestMethod:
		var q model.ConnectionTestRequest
		if err = json.Unmarshal(args, &q); err != nil {
			return nil, grants, err
		}
		if q.ConnectionTestOptions, err = q.Normalize(); err != nil {
			return nil, grants, err
		}
		destination, lookupErr := peer.Lookup(ctx, q.Target)
		if lookupErr != nil {
			return nil, grants, lookupErr
		}
		if destination.ID == coordinator.ID {
			return nil, grants, errors.New("connection test requires distinct workers")
		}
		if !destination.Online || destination.Disabled || destination.ControlPending || !coordinator.Online || coordinator.Disabled || coordinator.ControlPending {
			return nil, grants, errors.New("connection test workers must be online, enabled, and policy-acknowledged")
		}
		if !destination.InstructionDelegation {
			return nil, grants, errors.New("connection test target requires an upgrade for instruction-bound delegation")
		}
		q.Target = destination.ID
		if err = issue(q.Target, model.Delegation{Method: model.ConnectionOpenMethod, Params: model.JSON(model.ConnectionOpenRequest{Protocol: model.ConnectionTestProtocol, ConnectionTestOptions: q.ConnectionTestOptions})}); err != nil {
			return nil, grants, err
		}
		args = model.JSON(q)
	case "peers.call":
		var q struct {
			Target string          `json:"target"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err = json.Unmarshal(args, &q); err != nil {
			return nil, grants, err
		}
		if q.Method == "tasks.start" {
			var child model.TaskSpec
			if err = json.Unmarshal(q.Params, &child); err != nil {
				return nil, grants, err
			}
			if child.ID == "" {
				child.ID = identity.NewID()
				if method == "tasks.start" {
					child.ID = identity.ID([]byte(task.ID + "\x00peer-call"))
				}
			}
			q.Params = model.JSON(child)
		}
		if err = issue(q.Target, model.Delegation{Method: q.Method, Params: q.Params}); err != nil {
			return nil, grants, err
		}
		args = model.JSON(q)
	case "workflow.run":
		// Refuse before any grant: an older coordinator would ignore when and
		// run cleanup as an ordinary step.
		if workflow.HasAlways() && !model.WorkflowAlwaysSupported(coordinator.Capabilities) {
			return nil, grants, errWorkflowAlwaysUnsupported
		}
		byName := map[string]int{}
		for i, step := range workflow.Steps {
			byName[step.Name] = i
		}
		plans := make([]model.Delegation, len(workflow.Steps))
		for i, step := range workflow.Steps {
			plans[i].Method, plans[i].Params = "tasks.start", model.JSON(step.Task)
			for _, input := range step.Inputs {
				index := byName[input.Step]
				upstream := workflow.Steps[index]
				plans[i].InputsFrom = append(plans[i].InputsFrom, model.DelegatedInput{Node: upstream.Target, Path: input.Path, TaskID: upstream.Task.ID, Artifact: input.Artifact})
				plans[index].DeliverTo = append(plans[index].DeliverTo, step.Target)
			}
		}
		grants, err = workflowGrants(ctx, len(plans), func(i int) (model.Delegation, error) {
			return requestGrant(workflow.Steps[i].Target, plans[i])
		})
		if err != nil {
			return nil, grants, err
		}
		args = model.JSON(workflow)
	}
	if method == "artifacts.deliver" {
		var q struct {
			ID     string `json:"id"`
			Target string `json:"target"`
		}
		if err = json.Unmarshal(params, &q); err != nil {
			return nil, grants, err
		}
		var artifacts []model.Artifact
		if q.ID == "" {
			return nil, grants, errors.New("artifact ID required")
		}
		if err = peerCall(ctx, peer, target, "artifacts.list", map[string]string{"id": q.ID}, &artifacts); err != nil {
			return nil, grants, err
		}
		found := false
		for _, artifact := range artifacts {
			if artifact.ID == q.ID {
				found = true
				err = issue(q.Target, model.Delegation{Method: "artifacts.pull", Params: model.JSON(map[string]any{"artifact": artifact})})
				break
			}
		}
		if !found {
			err = errors.New("artifact not found")
		}
		return params, grants, err
	}
	if method == "tasks.start" {
		task.Args = args
		params = model.JSON(task)
	} else {
		params = args
	}
	return params, grants, nil
}

var errWorkflowAlwaysUnsupported = errors.New("workflow coordinator does not advertise always (cleanup) steps; upgrade it before submitting a plan with when \"always\"")

// submittedWorkflow returns the workflow plan carried by a direct workflow.run
// call or a workflow.run task submission.
func submittedWorkflow(method string, params json.RawMessage) (model.WorkflowPlan, bool) {
	var plan model.WorkflowPlan
	args := params
	if method == "tasks.start" {
		var task model.TaskSpec
		if json.Unmarshal(params, &task) != nil || task.Capability != "workflow.run" {
			return plan, false
		}
		args = task.Args
	} else if method != "workflow.run" {
		return plan, false
	}
	return plan, json.Unmarshal(args, &plan) == nil
}

// Stop assigning steps on the first failure, but let in-flight grants return
// their IDs for cleanup. Preserve plan order independently of network timing.
func workflowGrants(ctx context.Context, count int, issue func(int) (model.Delegation, error)) ([]model.Delegation, error) {
	all := make([]model.Delegation, count)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var failure error
	next := 0
	for range min(8, count) {
		wg.Go(func() {
			for {
				mu.Lock()
				if next == count || failure != nil || ctx.Err() != nil {
					mu.Unlock()
					return
				}
				i := next
				next++
				mu.Unlock()
				grant, err := issue(i)
				if err != nil {
					mu.Lock()
					if failure == nil {
						failure = err
					}
					mu.Unlock()
					return
				}
				all[i] = grant
			}
		})
	}
	wg.Wait()
	acked := all[:0]
	for _, grant := range all {
		if grant.ID != "" {
			acked = append(acked, grant)
		}
	}
	return acked, errors.Join(failure, ctx.Err())
}

// A receipt is evidence only about this submission, not about an earlier
// uncertain attempt with the same task ID. Grants are never shared by attempts.
func unusedSubmission(receipt *model.TaskSubmissionReceipt, method string, params json.RawMessage) bool {
	if receipt == nil || (receipt.Status != "existing" && receipt.Status != "rejected") {
		return false
	}
	var spec model.TaskSpec
	if method == "peers.call" {
		var q struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(params, &q) != nil || q.Method != "tasks.start" {
			return false
		}
		method, params = q.Method, q.Params
	}
	return method == "tasks.start" && json.Unmarshal(params, &spec) == nil &&
		spec.ID != "" && receipt.TaskID == spec.ID
}

func releasableDelegations(method string, params json.RawMessage, grants []model.Delegation, receipt *model.TaskSubmissionReceipt) []model.Delegation {
	if unusedSubmission(receipt, method, params) {
		return grants
	}
	// All outgoing authority can be needed later by a queued durable parent,
	// even when the destination instruction is a single-use synchronous call.
	if method == "tasks.start" {
		return nil
	}
	var temporary []model.Delegation
	for _, grant := range grants {
		// Synchronous workflows and forwarded tasks can accept durable children.
		// Keep task authority and its derived workflow-output access after return.
		if grant.Method != "tasks.start" {
			temporary = append(temporary, grant)
		}
	}
	return temporary
}

func cleanupDelegations(ctx context.Context, peer *transport.Peer, grants []model.Delegation) {
	if len(grants) == 0 {
		return
	}
	revokeDelegations(context.WithoutCancel(ctx), grants, func(ctx context.Context, grant model.Delegation) error {
		return peerCall(ctx, peer, grant.Target, "access.revoke", map[string]string{"id": grant.ID}, nil)
	})
}

// Each revoke has its own deadline, and revokes run concurrently with the same
// bound as issuance, so one unreachable destination cannot leave the grants of
// other destinations active until their idle expiry.
func revokeDelegations(ctx context.Context, grants []model.Delegation, revoke func(context.Context, model.Delegation) error) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, grant := range grants {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			attempt, cancel := context.WithTimeout(ctx, revokeTimeout)
			defer cancel()
			if err := revoke(attempt, grant); err != nil {
				slog.Warn("delegation cleanup failed; reconcile access without replaying work", "target", grant.Target, "grant", grant.ID, "error", err)
			}
		})
	}
	wg.Wait()
}

const revokeTimeout = 5 * time.Second
