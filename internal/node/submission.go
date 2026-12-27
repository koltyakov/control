package node

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/koltyakov/control/internal/model"
)

// Each dispatch owns its receipt. Workflow children and concurrent local calls
// get separate scopes, and accepted tasks do not inherit this mutable holder.
type submissionReceiptKey struct{}
type submissionReceipt struct {
	value *model.TaskSubmissionReceipt
}

func recordSubmission(ctx context.Context, id, status string) {
	if scope, ok := ctx.Value(submissionReceiptKey{}).(*submissionReceipt); ok {
		scope.value = &model.TaskSubmissionReceipt{TaskID: id, Status: status}
	}
}

func (n *Node) dispatchWithReceipt(ctx context.Context, caller, method string, args json.RawMessage) (any, *model.TaskSubmissionReceipt, error) {
	scope := &submissionReceipt{}
	ctx = context.WithValue(ctx, submissionReceiptKey{}, scope)
	value, err := n.dispatch(ctx, caller, method, args)
	// A cancelled admission may have been waiting for a duplicate that is still
	// being accepted, so it proves nothing about the ID.
	if err != nil && method == "tasks.start" && ctx.Err() == nil && (scope.value == nil || scope.value.Status == "rejected") {
		err = n.refusedSubmission(args, err)
	}
	return value, scope.value, err
}

// refusedRequest gives a request that was refused before dispatch its outcome.
func (n *Node) refusedRequest(method string, args json.RawMessage, err error) error {
	if method == "tasks.start" {
		return n.refusedSubmission(args, err)
	}
	return model.OperationError(err, model.OutcomeNotAccepted)
}

// refusedSubmission gives a submission that never became a task its outcome.
// Refusals that already carry one keep it. The reason can be found before the
// ID is looked up, but a task that has this ID still leaves a question.
func (n *Node) refusedSubmission(args json.RawMessage, err error) error {
	if errors.As(err, new(usedTaskID)) {
		return &model.RPCError{Code: model.TaskIDUsed, Outcome: "unknown", Message: err.Error(), Cause: err}
	}
	var spec struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(args, &spec) == nil && n.taskIDUsed(spec.ID) {
		return &model.RPCError{Code: model.TaskIDUsed, Outcome: "unknown", Message: err.Error() + "; a task with this ID already exists and may have run: read it with tasks.get", Cause: err}
	}
	if errors.Is(err, errNodeLeased) {
		return &model.RPCError{Code: nodeLeased, Outcome: model.OutcomeNotAccepted, Message: err.Error(), Cause: err}
	}
	return model.OperationError(err, model.OutcomeNotAccepted)
}

func (n *Node) taskIDUsed(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, pruned := n.tombstones[id]
	return pruned || n.tasks[id] != nil || n.accepting[id] != nil || n.damagedTasks[id]
}
