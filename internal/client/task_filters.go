package client

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/koltyakov/control/internal/model"
)

// requireTaskFilters refuses a filtered tasks.page read of a node that does not
// advertise the filters. An older node ignores them and would return every task
// as if it matched. Unfiltered reads cost nothing extra.
func (c Client) requireTaskFilters(ctx context.Context, target, method string, params any) error {
	if method != "tasks.page" {
		return nil
	}
	var filters struct {
		States       []string `json:"states"`
		UpdatedSince string   `json:"updatedSince"`
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return unsent(err)
	}
	// The node reports malformed parameters.
	if json.Unmarshal(raw, &filters) != nil || len(filters.States) == 0 && filters.UpdatedSince == "" {
		return nil
	}
	var description json.RawMessage
	if err := c.call(ctx, target, "node.describe", map[string]any{}, &description); err != nil {
		return unsent(fmt.Errorf("check task filter support on %s: %w", describeTarget(target), err))
	}
	if !model.TaskFiltersAdvertised(description) {
		return model.OperationError(fmt.Errorf("%s does not advertise task filters; upgrade it before filtering by states or updatedSince", describeTarget(target)), "not_sent")
	}
	return nil
}
