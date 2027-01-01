package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	statusErr := errors.New(screen.ExitedPrefix + "1; never replay automatically")
	var status string
	front := screenFront{stderr: &stderr,
		status: func(ctx context.Context, node string) (json.RawMessage, error) {
			if ctx.Value(pinned{}) != node {
				t.Error("status ran without a pinned machine")
			}
			return json.RawMessage(status), statusErr
		},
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
	if want := [][]string{{"display", "add", "literal ; $(no-shell)"}, {"direct", "on"}, {"start"}}; !reflect.DeepEqual(ran, want) {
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
	host := []string{"host", "worker"}
	failure = errors.New("cannot save settings")
	if err := front.command(t.Context(), host); !errors.Is(err, failure) || len(ran) != 1 {
		t.Errorf("failed setting: %v after %q", err, ran)
	}
	// On Windows, repeating direct on would wait for an administrator.
	ran, failure, statusErr = nil, nil, nil
	status = `{"data":{"stdout":"Status:   Ready\r\nDirect:   enabled (port 7444)\r\n  - http://192.0.2.7:7444/t/[REDACTED]\r\n"},"ok":true}`
	if err := front.command(t.Context(), host); err != nil || len(ran) != 0 {
		t.Errorf("host that already shares: %v after %q", err, ran)
	}
	status = `{"data":{"stdout":"Status:   Ready\r\nDirect:   disabled\r\n"},"ok":true}`
	if err := front.command(t.Context(), host); err != nil || len(ran) != 2 {
		t.Errorf("host without a listener: %v after %q", err, ran)
	}
	ran = nil
	status = `{"backend":"blooddesk","running":false,"port":21118,"ok":true}`
	if err := front.command(t.Context(), host); err != nil || !reflect.DeepEqual(ran, [][]string{{"start"}}) {
		t.Errorf("BloodDesk startup: %v after %q", err, ran)
	}
	ran = nil
	status = `{"backend":"blooddesk","running":true,"port":21118,"ok":true}`
	if err := front.command(t.Context(), host); err != nil || len(ran) != 0 {
		t.Errorf("BloodDesk already sharing: %v after %q", err, ran)
	}
	ran, statusErr = nil, errors.New("node worker is offline")
	if err := front.command(t.Context(), host); !errors.Is(err, statusErr) || len(ran) != 0 {
		t.Errorf("unreachable worker: %v after %q", err, ran)
	}
}
