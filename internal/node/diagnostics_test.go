package node

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/koltyakov/control/internal/model"
)

func TestDiagnosticsReportDirectAttemptsAndPeerFilter(t *testing.T) {
	n := localNode(t, nil)
	ctx := context.Background()
	for _, args := range []json.RawMessage{nil, json.RawMessage(`{}`), model.JSON(map[string]any{"peer": "mac2018"})} {
		result, err := n.dispatch(ctx, n.Identity.ID, "diagnostics.get", args)
		if err != nil {
			t.Fatal(err)
		}
		report := result.(map[string]any)
		attempts, ok := report["directAttempts"].(model.DirectAttemptReport)
		if !ok || attempts.Peers == nil {
			t.Fatalf("directAttempts: %#v", report["directAttempts"])
		}
		if _, ok := report["stunSockets"].(model.STUNSocketSummary); !ok {
			t.Fatalf("stunSockets: %#v", report["stunSockets"])
		}
	}
	for _, args := range []json.RawMessage{json.RawMessage(`[]`), json.RawMessage(`{"health":"yes"}`), model.JSON(map[string]any{"peer": strings.Repeat("x", 257)})} {
		if _, err := n.dispatch(ctx, n.Identity.ID, "diagnostics.get", args); err == nil {
			t.Fatalf("accepted invalid request %s", args)
		}
	}
}

func TestDiagnosticsCheckTheMachineOnlyOnRequest(t *testing.T) {
	n := localNode(t, nil)
	for args, want := range map[string]bool{`{}`: false, `{"health":false}`: false, `{"health":true}`: true} {
		result, err := n.dispatch(t.Context(), n.Identity.ID, "diagnostics.get", json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		health, ok := result.(map[string]any)["machineHealth"].(model.MachineHealth)
		if ok != want || want && (health.CheckedAt.IsZero() || health.BlockedTasks.State == "" || health.PendingRestart.State == "" || health.Hints == nil) {
			t.Errorf("%s: %+v", args, health)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := n.dispatch(ctx, n.Identity.ID, "diagnostics.get", json.RawMessage(`{"health":true}`)); err == nil {
		t.Error("a cancelled check reported health")
	}
	if len(n.tasks) != 0 {
		t.Error("a health check left a task")
	}
}
