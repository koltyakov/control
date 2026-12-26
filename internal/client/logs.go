package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

// FollowLogs resumes from a byte offset and ends at task completion or caller
// cancellation. Cancelling a log follower never cancels the durable task. Once
// the worker has answered, a lost connection is retried like WaitSubmitted. All
// reads go to the machine that target names now.
func (c Client) FollowLogs(ctx context.Context, target, id string, offset int64, dest io.Writer) error {
	ctx, err := c.PinTarget(ctx, target)
	if err != nil {
		return err
	}
	return c.followLogs(ctx, target, id, &logPosition{offset: offset}, dest)
}

// logPosition is where a log follower continues after a lost connection.
type logPosition struct {
	offset int64 // Follows the last chunk that the destination accepted.
	known  bool  // The worker has answered for this task.
	failed bool  // The destination failed, so output can be neither repeated nor continued.
}

// followLogs repeats an interrupted read until the worker has been out of reach
// for taskReconnectTime.
func (c Client) followLogs(ctx context.Context, target, id string, at *logPosition, dest io.Writer) error {
	var retry taskRetry
	for known := at.known; ; {
		at.known = false
		err := c.followLogsOnce(ctx, target, id, at, dest)
		if at.known {
			known = true
			retry.reset()
		}
		if err == nil || at.failed || !known || !retry.again(ctx, err) {
			return err
		}
	}
}

// followLogsOnce advances at past each chunk that dest accepted. Text from older
// workers does not have the log's byte length.
func (c Client) followLogsOnce(ctx context.Context, target, id string, at *logPosition, dest io.Writer) error {
	offset := at.offset
	ctx, cancel := c.lifetimeContext(ctx)
	defer cancel()
	if offset < 0 {
		return errors.New("invalid log offset")
	}
	peer, err := c.backend(ctx)
	if err != nil {
		return err
	}
	emit := func(chunk model.TaskLogChunk) error { return at.write(dest, chunk.Data, chunk.Offset) }
	if peer != nil {
		destination, err := lookupTarget(ctx, peer, target)
		if err != nil {
			return err
		}
		if destination.InstructionOnly {
			return c.followLogsPoll(ctx, destination.ID, id, at, dest)
		}
		return peer.FollowTaskLogs(ctx, destination.ID, id, offset, emit)
	}
	u := strings.TrimRight(c.URL, "/") + "/v1/logs?" + url.Values{"target": {pinnedTarget(ctx, target)}, "id": {id}, "offset": {strconv.FormatInt(offset, 10)}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := localAPIClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return c.followLogsPoll(ctx, target, id, at, dest)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("log stream: %s", resp.Status)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 128*1024)
	for scanner.Scan() {
		var chunk model.TaskLogChunk
		if err := json.Unmarshal(scanner.Bytes(), &chunk); err != nil {
			return err
		}
		if err := transport.ValidateLogChunk(chunk, offset); err != nil {
			return err
		}
		if err := emit(chunk); err != nil {
			return err
		}
		offset = chunk.Offset
		if chunk.Terminal {
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

// write passes on a chunk that ends before next.
func (at *logPosition) write(dest io.Writer, data []byte, next int64) error {
	at.known = true
	n, err := dest.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if at.failed = err != nil; !at.failed {
		at.offset = next
	}
	return err
}

func (c Client) followLogsPoll(ctx context.Context, target, id string, at *logPosition, dest io.Writer) error {
	offset := at.offset
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		var logs struct {
			Text     string `json:"text"`
			Offset   int64  `json:"offset"`
			Terminal bool   `json:"terminal"`
		}
		if err := c.Call(ctx, target, "tasks.logs", map[string]any{"id": id, "offset": offset}, &logs); err != nil {
			return err
		}
		if logs.Offset < offset || (logs.Text != "" && logs.Offset == offset) {
			return errors.New("log offset moved backwards")
		}
		if err := at.write(dest, []byte(logs.Text), logs.Offset); err != nil {
			return err
		}
		offset = logs.Offset
		// A terminal log response can still have unread chunks of bounded logs.
		if logs.Terminal && logs.Text == "" {
			return nil
		}
		if logs.Text != "" {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
