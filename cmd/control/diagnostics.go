package main

import (
	"errors"
	"flag"
	"strings"
)

// diagnosticsParams parses `diagnostics NODE [--peer NAME|ID]
// [--health]`. A peer returns that peer's retained direct-setup attempts in
// detail. Health adds an on-demand check of the machine itself.
func diagnosticsParams(args []string) (map[string]any, error) {
	usage := errors.New("usage: control diagnostics NODE [--peer NAME|ID] [--health]")
	if len(args) < 2 || strings.HasPrefix(args[1], "-") {
		return nil, usage
	}
	f := flag.NewFlagSet("diagnostics", flag.ContinueOnError)
	peer := f.String("peer", "", "show retained direct-setup attempts with this peer name, ID or ID prefix")
	health := f.Bool("health", false, "check the machine for blocked kernel tasks and a pending restart (Linux; can take a few seconds)")
	if err := f.Parse(args[2:]); err != nil {
		return nil, err
	}
	if f.NArg() != 0 {
		return nil, usage
	}
	params := map[string]any{}
	if *peer != "" {
		params["peer"] = *peer
	}
	if *health {
		params["health"] = true
	}
	return params, nil
}
