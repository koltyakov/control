package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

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
