package client

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
)

// requireTaskTags refuses, before anything is sent, a request that carries
// task tags or a tag filter for a node that does not advertise task tags.
// Older nodes ignore the unknown fields, so they would accept the task
// untagged, where a later cancel-by-tag silently misses it, or list every
// task as if it matched. Requests without tags cost nothing extra, and a
// machine that supports tags is asked once for the build it runs.
func (c Client) requireTaskTags(ctx context.Context, target, method string, params any) error {
	switch method {
	case "tasks.start", "tasks.page", "tasks.list", "peers.call", "workflow.run":
	default:
		return nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return unsent(err)
	}
	for _, destination := range model.TaskTagDestinations(target, method, raw) {
		worker, identified := c.taggedWorker(ctx, destination)
		if identified && c.tagSupport.known(worker) {
			continue
		}
		var description json.RawMessage
		if err := c.call(ctx, destination, "node.describe", map[string]any{}, &description); err != nil {
			return unsent(fmt.Errorf("check task tag support on %s; nothing was submitted: %w", describeTarget(destination), err))
		}
		if !model.TaskTagsAdvertised(description) {
			return model.OperationError(fmt.Errorf("%s does not advertise task tags; upgrade it before sending tags or tag filters; nothing was submitted", describeTarget(destination)), "not_sent")
		}
		// The machine may have restarted with another build before it answered.
		// Its old directory record was dropped before that build was reachable.
		if after, ok := c.taggedWorker(ctx, destination); identified && ok && after.ID == worker.ID && after.Software == worker.Software {
			c.tagSupport.add(worker)
		}
	}
	return nil
}

// taggedWorker reads the directory record that identifies the build a machine
// runs. The directory drops it when the machine disconnects, so a downgrade
// ends what is known. A local API has no directory to read, and a build without
// a checksum cannot be told from another.
func (c Client) taggedWorker(ctx context.Context, target string) (model.Node, bool) {
	if c.tagSupport == nil || target == "" {
		return model.Node{}, false
	}
	peer, err := c.backend(ctx)
	if err != nil || peer == nil {
		return model.Node{}, false
	}
	worker, err := lookupTarget(ctx, peer, target)
	return worker, err == nil && worker.Software.SHA256 != ""
}

// tagSupport remembers the last build of each machine that advertised task
// tags. Only support is remembered: an older worker is asked every time.
type tagSupport struct {
	mu     sync.Mutex
	builds map[string]buildinfo.Info // By machine ID.
}

func (s *tagSupport) known(worker model.Node) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	build, ok := s.builds[worker.ID]
	return ok && build == worker.Software
}

func (s *tagSupport) add(worker model.Node) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.builds == nil {
		s.builds = map[string]buildinfo.Info{}
	}
	s.builds[worker.ID] = worker.Software
}

func describeTarget(target string) string {
	if target == "" {
		return "the local node"
	}
	return fmt.Sprintf("node %q", target)
}

// withTaskTags keeps a task's tags visible after its specification is omitted
// from compact CLI and MCP results. Original is the record before compaction.
func withTaskTags(compact, original json.RawMessage) json.RawMessage {
	var record struct {
		Spec struct {
			Tags []string `json:"tags"`
		} `json:"spec"`
	}
	if json.Unmarshal(original, &record) != nil || len(record.Spec.Tags) == 0 || len(compact) < 2 || compact[len(compact)-1] != '}' {
		return compact
	}
	out := append([]byte{}, compact[:len(compact)-1]...)
	if len(out) > 1 {
		out = append(out, ',')
	}
	out = append(out, `"tags":`...)
	out = append(out, model.JSON(record.Spec.Tags)...)
	return append(out, '}')
}

// taskTagsCheckedKey marks a request whose tag support StartTask already
// checked, so the shared call path does not describe the target again.
type taskTagsCheckedKey struct{}

func (c Client) requireTaskTagsOnce(ctx context.Context, target, method string, params any) error {
	if checked, _ := ctx.Value(taskTagsCheckedKey{}).(bool); checked {
		return nil
	}
	return c.requireTaskTags(ctx, target, method, params)
}
