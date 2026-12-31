package main

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/screen"
)

func TestScreenCommands(t *testing.T) {
	var ran [][]string
	var viewed []client.ScreenViewSpec
	var stderr bytes.Buffer
	var failure error
	type pinned struct{}
	front := screenFront{stderr: &stderr,
		pin: func(ctx context.Context, node string) (context.Context, error) {
			return context.WithValue(ctx, pinned{}, node), nil
		},
		run: func(ctx context.Context, node string, request screen.Request) error {
			// Hosting takes two calls, which must reach the same machine.
			if first := request.Args[0]; (first == "start" || first == "direct") && ctx.Value(pinned{}) != node {
				t.Errorf("%v ran without a pinned machine", request.Args)
			}
			if node != "worker" {
				t.Errorf("node = %q", node)
			}
			ran = append(ran, request.Args)
			return failure
		},
		view: func(spec client.ScreenViewSpec) error { viewed = append(viewed, spec); return nil },
	}
	for _, args := range [][]string{
		{"run", "worker", "--", "display", "add", "literal ; $(no-shell)"}, {"host", "worker"},
		{"view", "worker"}, {"view", "worker", "--listen", "127.0.0.1:9000"},
	} {
		if err := front.command(t.Context(), args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if want := [][]string{{"display", "add", "literal ; $(no-shell)"}, {"start"}, {"direct", "on"}}; !reflect.DeepEqual(ran, want) {
		t.Errorf("ran %q, want %q", ran, want)
	}
	if want := []client.ScreenViewSpec{{Node: "worker", Listen: "127.0.0.1:0"}, {Node: "worker", Listen: "127.0.0.1:9000"}}; !reflect.DeepEqual(viewed, want) {
		t.Errorf("viewed %v, want %v", viewed, want)
	}
	if !strings.Contains(stderr.String(), "every network interface of worker") {
		t.Errorf("host did not explain the listener: %q", stderr.String())
	}

	ran, viewed = nil, nil
	for _, args := range [][]string{{}, {"view"}, {"host", "worker", "extra"}, {"view", "worker", "extra"}, {"run", "worker"}, {"run", "worker", "--", "up"}, {"stop", "worker"}} {
		if err := front.command(t.Context(), args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if len(ran)+len(viewed) != 0 {
		t.Errorf("invalid commands reached the worker: %v %v", ran, viewed)
	}
	// A host that did not start must not get an open network listener.
	failure = errors.New("no desktop session")
	if err := front.command(t.Context(), []string{"host", "worker"}); !errors.Is(err, failure) || len(ran) != 1 {
		t.Errorf("failed start: %v after %q", err, ran)
	}
}
