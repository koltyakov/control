package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

// DecodeTaskSpec reads a task specification from a caller. A worker ignores
// fields it does not know, so a misspelled timeout or output is refused here,
// before submission. The capability's args are passed on as they are.
func DecodeTaskSpec(raw json.RawMessage) (model.TaskSpec, error) {
	var spec model.TaskSpec
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&spec); err != nil {
		return model.TaskSpec{}, fmt.Errorf("invalid task: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return model.TaskSpec{}, errors.New("invalid task: data follows the JSON value")
	}
	return spec, nil
}

// checkTaskFields applies DecodeTaskSpec to every task that a request carries,
// also inside a forwarded call or a workflow plan. Preparing such a request
// encodes its tasks again, which would drop an unknown field without a word. The
// nodes on the way stay lenient, so that they accept fields of newer releases.
func checkTaskFields(method string, params json.RawMessage) error {
	switch method {
	case "tasks.start", model.TaskCheckMethod:
		spec, err := DecodeTaskSpec(params)
		if err != nil {
			return err
		}
		return checkTaskFields(spec.Capability, spec.Args)
	case "peers.call":
		var q struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(params, &q) != nil {
			return nil // Reported when the request is prepared.
		}
		if err := checkTaskFields(q.Method, q.Params); err != nil {
			return fmt.Errorf("forwarded %s: %w", q.Method, err)
		}
	case "workflow.run":
		var plan struct {
			Steps []struct {
				Name string          `json:"name"`
				Task json.RawMessage `json:"task"`
			} `json:"steps"`
		}
		if json.Unmarshal(params, &plan) != nil {
			return nil
		}
		for _, step := range plan.Steps {
			if len(step.Task) == 0 {
				continue
			}
			if err := checkTaskFields("tasks.start", step.Task); err != nil {
				return fmt.Errorf("workflow step %s: %w", step.Name, err)
			}
		}
	}
	return nil
}

// StartTask submits a tracked task under a client-chosen ID. The ID is
// assigned and validated before sending, so a lost reply can always be
// reconciled with tasks.get instead of being resubmitted. It returns the
// submitted ID with every error that follows sending.
func (c Client) StartTask(ctx context.Context, target string, spec model.TaskSpec, result any) (string, error) {
	if spec.ID == "" {
		spec.ID = identity.NewID()
	}
	if !model.TaskIDPattern.MatchString(spec.ID) {
		return "", model.OperationError(fmt.Errorf("invalid task ID %q: use 1-128 letters, digits, '_' or '-'; nothing was submitted", spec.ID), "not_sent")
	}
	// Resolution failures are known outcomes, not uncertain submissions.
	r, err := c.ResolveTask(ctx, target, spec)
	if err != nil {
		return spec.ID, err
	}
	return c.StartResolvedTask(ctx, target, r, result)
}

// TaskSubmitError names the stable task ID to reconcile after a failed or
// uncertain submission. It preserves the transport outcome.
type TaskSubmitError struct {
	ID  string
	Err error
}

func (e *TaskSubmitError) Error() string {
	// Nothing needs reconciling after a refusal or an unsent request. Both say so
	// about this submission only: the ID may belong to an earlier task.
	var rpc *model.RPCError
	if errors.As(e.Err, &rpc) {
		switch rpc.Outcome {
		case model.OutcomeNotAccepted:
			return fmt.Sprintf("this submission of task %s was not accepted: %v", e.ID, e.Err)
		case "not_sent":
			return fmt.Sprintf("this submission of task %s was not sent: %v", e.ID, e.Err)
		}
	}
	return fmt.Sprintf("submit task %s; query this ID before retrying: %v", e.ID, e.Err)
}

func (e *TaskSubmitError) Unwrap() error { return e.Err }
