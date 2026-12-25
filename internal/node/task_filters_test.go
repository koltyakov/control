package node

import (
	"slices"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

func TestTaskPageFilters(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	now := time.Now().UTC().Truncate(time.Second)
	for i, state := range model.TaskStates {
		for _, owner := range []string{"owner", "other"} {
			task := recentTask(owner+"-"+state, now.Add(time.Duration(i)*time.Minute))
			task.Owner, task.State = owner, state
			if state == "failed" || state == "running" {
				task.Spec.Tags = []string{"batch"}
			}
			n.tasks[task.ID] = task
		}
	}
	page := func(params map[string]any) model.TaskPage {
		t.Helper()
		value, err := n.taskMethod(t.Context(), "owner", "tasks.page", model.JSON(params))
		if err != nil {
			t.Fatal(params, err)
		}
		return value.(model.TaskPage)
	}
	ids := func(p model.TaskPage) (ids []string) {
		for _, task := range p.Tasks {
			ids = append(ids, task.ID)
		}
		return ids
	}
	for _, tc := range []struct {
		params map[string]any
		want   []string
	}{
		{map[string]any{"states": []string{"running", "queued"}}, []string{"owner-queued", "owner-running"}},
		{map[string]any{"states": []string{}, "updatedSince": ""}, []string{"owner-cancelled", "owner-failed", "owner-interrupted", "owner-queued", "owner-running", "owner-succeeded"}},
		// The bound is inclusive and may use any offset.
		{map[string]any{"updatedSince": now.Add(4 * time.Minute).In(time.FixedZone("", 3600)).Format(time.RFC3339)}, []string{"owner-cancelled", "owner-interrupted"}},
		{map[string]any{"updatedSince": now.Add(2 * time.Minute).Format(time.RFC3339), "tag": "batch"}, []string{"owner-failed"}},
		{map[string]any{"states": []string{"failed"}, "updatedSince": now.Add(4 * time.Minute).Format(time.RFC3339)}, nil},
	} {
		if got := ids(page(tc.params)); !slices.Equal(got, tc.want) {
			t.Errorf("%v: got %v", tc.params, got)
		}
	}
	// Pages are filled with matches, and cursors stay task IDs.
	params := map[string]any{"states": []string{"failed", "queued", "succeeded"}, "limit": 2}
	first := page(params)
	params["cursor"] = first.NextCursor
	second := page(params)
	if got := ids(first); !slices.Equal(got, []string{"owner-failed", "owner-queued"}) || first.NextCursor != "owner-queued" {
		t.Error("first page", got, first.NextCursor)
	}
	if got := ids(second); !slices.Equal(got, []string{"owner-succeeded"}) || second.NextCursor != "" {
		t.Error("second page", got, second.NextCursor)
	}
	for _, params := range []map[string]any{
		{"states": []string{"done"}}, {"states": []string{""}}, {"states": slices.Repeat([]string{"failed"}, 7)}, {"updatedSince": "yesterday"}, {"updatedSince": "2026-01-02"},
	} {
		if _, err := n.taskMethod(t.Context(), "owner", "tasks.page", model.JSON(params)); err == nil {
			t.Error("accepted", params)
		}
	}
	description, err := n.dispatch(t.Context(), n.Identity.ID, "node.describe", model.JSON(map[string]any{}))
	if err != nil || !model.TaskFiltersAdvertised(model.JSON(description)) || model.TaskFiltersAdvertised([]byte(`{"taskTags":{}}`)) {
		t.Error("filters are not advertised", err)
	}
}
