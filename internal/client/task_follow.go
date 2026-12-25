package client

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	"github.com/koltyakov/control/internal/model"
)

// FollowSubmitted copies the log of an accepted task to dest while it runs and
// returns the finished task. Like WaitSubmitted it outlasts a lost connection,
// continuing where delivery stopped. A worker keeps a bounded head of the log;
// omitted reports how many bytes followed it.
func (c Client) FollowSubmitted(ctx context.Context, target string, task model.Task, dest io.Writer) (_ model.Task, omitted int64, err error) {
	var offset int64
	var retry taskRetry
	for {
		before := offset
		err := c.followLogs(ctx, target, task.ID, &offset, dest)
		if err == nil {
			break
		}
		if offset != before {
			retry.reset()
		}
		if !retry.again(ctx, err) {
			return task, 0, err
		}
	}
	if task, err = c.WaitSubmitted(ctx, target, task); err != nil {
		return task, 0, err
	}
	var end struct {
		Size int64 `json:"size"`
	}
	if err := c.Call(ctx, target, "tasks.logs", map[string]any{"id": task.ID, "offset": offset}, &end); err != nil {
		return task, 0, err
	}
	return task, max(0, end.Size-offset), nil
}

// TaskResult returns a finished task's result, which a worker stores as an
// artifact when it is too large for the task record.
func (c Client) TaskResult(ctx context.Context, task model.Task) (json.RawMessage, error) {
	if task.ResultArtifact == nil {
		return task.Result, nil
	}
	var b bytes.Buffer
	if err := c.Download(ctx, *task.ResultArtifact, 0, &b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
