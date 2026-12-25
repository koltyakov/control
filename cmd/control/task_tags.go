package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// taskPageParams sends tag only when set, so untagged listings stay unchanged
// for older workers and need no support check.
func taskPageParams(limit int, cursor, tag string) map[string]any {
	params := map[string]any{"limit": limit, "cursor": cursor}
	if tag != "" {
		params["tag"] = tag
	}
	return params
}

// filterTaskPage adds the filters that a node must advertise. The time is
// relative to this machine's clock when given as a duration.
func filterTaskPage(params map[string]any, states, since string, now time.Time) error {
	if states != "" {
		list := strings.Split(states, ",")
		for _, state := range list {
			if !slices.Contains(model.TaskStates, state) {
				return fmt.Errorf("unknown task state %q; use %s", state, strings.Join(model.TaskStates, ", "))
			}
		}
		slices.Sort(list)
		params["states"] = slices.Compact(list)
	}
	if since != "" {
		if age, err := time.ParseDuration(since); err == nil && age > 0 {
			params["updatedSince"] = now.Add(-age).UTC().Format(time.RFC3339)
		} else if _, err := time.Parse(time.RFC3339, since); err == nil {
			params["updatedSince"] = since
		} else {
			return errors.New("--since requires a positive duration such as 2h, or an RFC 3339 time")
		}
	}
	return nil
}

// Task IDs can start with hyphens. Only the tag option selects batch
// cancellation; "--" forces the next argument to be an ID, even "--tag".
// A misplaced display flag or help request must never cancel a task.
func taskCancelArgs(args []string) (remaining []string, tagged bool) {
	if len(args) == 0 {
		return args, false
	}
	if args[0] == "--" {
		return args[1:], false
	}
	option, _, _ := strings.Cut(args[0], "=")
	switch option {
	case "--spec", "-spec", "--help", "-help", "-h", "--h":
		return nil, false
	}
	return args, option == "--tag" || option == "-tag"
}

func taskCancelTaggedCLI(ctx context.Context, target string, args []string, call func(context.Context, string, string, any, any) error, printResult func(any) error) error {
	f := flag.NewFlagSet("task cancel", flag.ContinueOnError)
	tag := f.String("tag", "", "cancel your unfinished tasks on NODE carrying this tag")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || *tag == "" {
		return errors.New("usage: control task cancel NODE --tag TAG, or control task cancel NODE [--] ID [--spec]")
	}
	if err := model.ValidateTaskTag(*tag); err != nil {
		return err
	}
	var result model.TaggedCancellation
	if err := call(ctx, target, model.CancelTaggedTasks, map[string]any{"tag": *tag}, &result); err != nil {
		return err
	}
	if err := printResult(result); err != nil {
		return err
	}
	failed := 0
	for _, task := range result.Tasks {
		if task.Outcome != model.TaggedCancelRequested {
			failed++
		}
	}
	if failed != 0 {
		return fmt.Errorf("%d of %d tagged task cancellations failed; inspect them by ID", failed, len(result.Tasks))
	}
	return nil
}
