package main

import (
	"errors"
	"flag"
	"strings"
)

// diagnosticsParams parses `diagnostics NODE [--peer NAME|ID]`. A peer
// returns that peer's retained direct-setup attempts in detail.
func diagnosticsParams(args []string) (map[string]any, error) {
	usage := errors.New("usage: control diagnostics NODE [--peer NAME|ID]")
	if len(args) < 2 || strings.HasPrefix(args[1], "-") {
		return nil, usage
	}
	f := flag.NewFlagSet("diagnostics", flag.ContinueOnError)
	peer := f.String("peer", "", "show retained direct-setup attempts with this peer name, ID or ID prefix")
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
	return params, nil
}
