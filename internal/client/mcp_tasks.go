package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// toolOptions are arguments that the MCP server handles itself, for the regular
// and the Vault server alike. A worker never receives them.
type toolOptions struct {
	omitSpec   bool
	fullOutput bool
	wait       int // Seconds for control_task_start to observe its task.
}

// takeToolOptions removes the options from the arguments of a tool, which have
// already been checked against its schema.
func takeToolOptions(name string, args map[string]json.RawMessage) (toolOptions, error) {
	// The caller already holds the submitted specification. Repeating it,
	// including inline scripts, on every acceptance and wait only consumes agent
	// context; control_task_get can request it.
	options := toolOptions{omitSpec: taskResultTools[name]}
	take := func(key string, value any) error {
		raw, ok := args[key]
		if !ok {
			return nil
		}
		delete(args, key)
		if err := json.Unmarshal(raw, value); err != nil {
			return fmt.Errorf("invalid %s: %w", key, err)
		}
		return nil
	}
	if name == "control_task_get" {
		include := !options.omitSpec
		if err := take("includeSpec", &include); err != nil {
			return options, err
		}
		options.omitSpec = !include
	}
	if outputTools[name] {
		if err := take("fullOutput", &options.fullOutput); err != nil {
			return options, err
		}
	}
	if name == "control_task_start" {
		if err := take("waitSeconds", &options.wait); err != nil {
			return options, err
		}
		if limit := int(maxProgressWait / time.Second); options.wait < 0 || options.wait > limit {
			return options, fmt.Errorf("waitSeconds must be 1 to %d, or 0 to return after acceptance", limit)
		}
	}
	return options, nil
}

// rawParams encodes params unless they are JSON already.
func rawParams(params any) json.RawMessage {
	if raw, ok := params.(json.RawMessage); ok {
		return raw
	}
	return model.JSON(params)
}

// outputTools can return command output and accept fullOutput.
var outputTools = map[string]bool{"control_call": true, "control_delegate": true, "control_task_start": true, "control_task_get": true}

// result prepares the result of method for the caller. The output is shortened
// first, because a task's specification says what kind of result it has.
func (o toolOptions) result(method string, params any, result json.RawMessage) json.RawMessage {
	if !o.fullOutput {
		result = shortenOutput(method, params, result)
	}
	if o.omitSpec {
		result = WithoutTaskSpec(result)
	}
	return result
}

// taskCaller is what submitting and observing a task needs from a client or a
// vault.
type taskCaller interface {
	PinTarget(ctx context.Context, target string) (context.Context, error)
	PinSubmission(ctx context.Context, target string) (context.Context, error)
	StartTask(ctx context.Context, target string, spec model.TaskSpec, result any) (string, error)
	Call(ctx context.Context, target, method string, params, result any) error
}

// startToolTask submits a task under an ID chosen before sending, so a lost
// reply can be reconciled instead of resubmitted. With wait it then observes the
// accepted task for that many seconds and returns the latest record. The task is
// submitted once, and ending the call never cancels it.
func startToolTask(ctx context.Context, c taskCaller, target string, spec model.TaskSpec, wait int, notify *progressNotifier) (json.RawMessage, error) {
	if wait > 0 {
		var err error
		if ctx, err = c.PinSubmission(ctx, target); err != nil {
			return nil, err
		}
		if client, ok := c.(Client); ok {
			prepare, stopPrepare := context.WithCancel(ctx)
			defer stopPrepare()
			go client.PrepareTaskWait(prepare, target)
		}
	}
	var accepted json.RawMessage
	id, err := c.StartTask(ctx, target, spec, &accepted)
	if err != nil || wait == 0 || terminalRecord(accepted) {
		return accepted, err
	}
	observed, err := waitTaskWithProgress(ctx, c, target, map[string]json.RawMessage{"id": model.JSON(id)}, wait, notify)
	if err == nil {
		return observed, nil
	}
	if observed == nil {
		observed = accepted
	}
	return nil, &TaskWaitError{ID: id, Task: observed, Err: err}
}

func terminalRecord(record json.RawMessage) bool {
	var task struct {
		State string `json:"state"`
	}
	return json.Unmarshal(record, &task) == nil && model.Task{State: task.State}.Terminal()
}

// TaskWaitError reports an accepted task that could not be observed. The task
// runs on, so its outcome is unknown, also if the failed read was never sent.
type TaskWaitError struct {
	ID   string
	Task json.RawMessage // The last record that the worker returned.
	Err  error
}

func (e *TaskWaitError) Error() string {
	return fmt.Sprintf("task %s was accepted and may still be running; result holds its last known state. Query this ID before proceeding, do not submit the task again: %v", e.ID, e.Err)
}

func (e *TaskWaitError) Unwrap() error { return e.Err }

// startTaskError shortens the record that a failed wait reports like any other.
func (o toolOptions) startTaskError(err error) error {
	var wait *TaskWaitError
	if errors.As(err, &wait) {
		wait.Task = o.result("tasks.start", nil, wait.Task)
	}
	return err
}
