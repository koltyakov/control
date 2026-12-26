package client

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// OmittedUnknown means that the worker did not say whether output is missing.
const OmittedUnknown = -1

// omittedReadTime bounds the wait for that note after a command has finished.
const omittedReadTime = 10 * time.Second

// FollowSubmitted copies the log of an accepted task to dest while it runs and
// returns the finished task. Like WaitSubmitted it outlasts a lost connection,
// continuing where delivery stopped. A worker keeps a bounded head of the log;
// omitted reports how many bytes followed it. That is only a note about the
// output, so failing to read it is not an error: the outcome is already known.
func (c Client) FollowSubmitted(ctx context.Context, target string, task model.Task, dest io.Writer) (_ model.Task, omitted int64, err error) {
	ctx, err = c.pinAccepted(ctx, target)
	if err != nil {
		return task, 0, err
	}
	at := logPosition{known: true}
	if err := c.followLogs(ctx, target, task.ID, &at, dest); err != nil {
		return task, 0, err
	}
	if task, err = c.WaitSubmitted(ctx, target, task); err != nil {
		return task, 0, err
	}
	var end struct {
		Size int64 `json:"size"`
	}
	ctx, cancel := context.WithTimeout(ctx, omittedReadTime)
	defer cancel()
	var retry taskRetry
	for {
		err := c.Call(ctx, target, "tasks.logs", map[string]any{"id": task.ID, "offset": at.offset}, &end)
		if err == nil {
			return task, max(0, end.Size-at.offset), nil
		}
		if !retry.again(ctx, err) {
			return task, OmittedUnknown, nil
		}
	}
}

// TaskResult returns a finished task's result, which a worker stores as an
// artifact when it is too large for the task record.
func (c Client) TaskResult(ctx context.Context, task model.Task) (json.RawMessage, error) {
	if task.ResultArtifact == nil {
		return task.Result, nil
	}
	var retry taskRetry
	for {
		var b bytes.Buffer
		err := c.Download(ctx, *task.ResultArtifact, 0, &b)
		if err == nil {
			return b.Bytes(), nil
		}
		if !retry.again(ctx, err) {
			return nil, err
		}
	}
}
