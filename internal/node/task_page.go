package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// taskFilter selects tasks for a page. Zero fields select everything.
type taskFilter struct {
	tag          string
	states       []string
	updatedSince time.Time
}

func newTaskFilter(tag string, states []string, updatedSince string) (taskFilter, error) {
	f := taskFilter{tag: tag, states: states}
	if tag != "" {
		if err := model.ValidateTaskTag(tag); err != nil {
			return f, err
		}
	}
	// The length bound keeps the scan below cheap; repeating a state is useless.
	if len(states) > len(model.TaskStates) || slices.ContainsFunc(states, func(s string) bool { return !slices.Contains(model.TaskStates, s) }) {
		return f, fmt.Errorf("states must list at most %d of %s", len(model.TaskStates), strings.Join(model.TaskStates, ", "))
	}
	if updatedSince != "" {
		var err error
		if f.updatedSince, err = time.Parse(time.RFC3339, updatedSince); err != nil {
			return f, errors.New("updatedSince must be an RFC 3339 time")
		}
	}
	return f, nil
}

func (f taskFilter) matches(task *model.Task) bool {
	return (f.tag == "" || slices.Contains(task.Spec.Tags, f.tag)) &&
		(len(f.states) == 0 || slices.Contains(f.states, task.State)) &&
		!task.Updated.Before(f.updatedSince)
}

func (n *Node) taskPage(ctx context.Context, owner, cursor string, limit int) (model.TaskPage, error) {
	return n.filteredTaskPage(ctx, owner, cursor, taskFilter{}, limit)
}

// filteredTaskPage applies the filter during the same bounded scan: each
// retained task costs a few comparisons, and no index is kept.
func (n *Node) filteredTaskPage(ctx context.Context, owner, cursor string, filter taskFilter, limit int) (model.TaskPage, error) {
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 200 || (cursor != "" && !safeID.MatchString(cursor)) {
		return model.TaskPage{}, errors.New("task page requires limit 1..200 and a task-ID cursor")
	}
	// Keep only the first limit+1 IDs. Memory is bounded even with extended retention.
	n.mu.Lock()
	ids := make([]string, 0, limit+1)
	for id, task := range n.tasks {
		if id <= cursor || (task.Owner != owner && owner != n.Identity.ID) || !filter.matches(task) {
			continue
		}
		i := sort.SearchStrings(ids, id)
		if i > limit {
			continue
		}
		ids = append(ids, "")
		copy(ids[i+1:], ids[i:])
		ids[i] = id
		if len(ids) > limit+1 {
			ids = ids[:limit+1]
		}
	}
	page := model.TaskPage{Tasks: make([]model.TaskSummary, 0, min(len(ids), limit))}
	if len(ids) > limit {
		page.NextCursor = ids[limit-1]
		ids = ids[:limit]
	}
	for _, id := range ids {
		summary := model.SummarizeTask(*n.tasks[id])
		summary.Tags = slices.Clone(summary.Tags)
		page.Tasks = append(page.Tasks, summary)
	}
	n.mu.Unlock()
	return page, ctx.Err()
}
