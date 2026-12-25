package model

import (
	"encoding/json"
	"time"
)

const TaskFiltersProtocol = "task-filters-v1"

// TaskStates lists every state a task can have, in lifecycle order.
var TaskStates = []string{"queued", "running", "succeeded", "failed", "cancelled", "interrupted"}

// TaskFiltersDescription is advertised by node.describe. Clients refuse to send
// these tasks.page filters to a node without it, because older nodes ignore the
// unknown fields and would list every task as if it matched.
func TaskFiltersDescription() map[string]any {
	return map[string]any{"protocol": TaskFiltersProtocol, "methods": []string{"tasks.page"}, "filters": []string{"states", "updatedSince"}, "states": TaskStates}
}

// TaskFiltersAdvertised reports whether a node.describe result supports them.
func TaskFiltersAdvertised(description json.RawMessage) bool {
	var d struct {
		TaskFilters struct {
			Protocol string `json:"protocol"`
		} `json:"taskFilters"`
	}
	return json.Unmarshal(description, &d) == nil && d.TaskFilters.Protocol == TaskFiltersProtocol
}

// TaskSummary deliberately excludes arguments, results and artifact manifests.
type TaskSummary struct {
	ID                          string    `json:"id"`
	Capability                  string    `json:"capability"`
	State                       string    `json:"state"`
	Phase                       string    `json:"phase,omitempty"`
	Created                     time.Time `json:"created"`
	Updated                     time.Time `json:"updated"`
	Error                       string    `json:"error,omitempty"`
	ErrorTruncated              bool      `json:"errorTruncated,omitempty"`
	CompletionPersistenceFailed bool      `json:"completionPersistenceFailed,omitempty"`
	Tags                        []string  `json:"tags,omitempty"`
}

type TaskPage struct {
	Tasks      []TaskSummary `json:"tasks"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

func SummarizeTask(t Task) TaskSummary {
	s := TaskSummary{ID: t.ID, Capability: t.Spec.Capability, State: t.State, Phase: t.Phase, Created: t.Created, Updated: t.Updated, Error: t.Error, Tags: t.Spec.Tags}
	s.CompletionPersistenceFailed = t.CompletionPersistenceFailed
	if len(s.Error) > 1024 {
		s.Error = s.Error[:1024]
		s.ErrorTruncated = true
	}
	return s
}
