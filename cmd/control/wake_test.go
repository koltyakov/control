package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/model"
)

func TestWakeCLIValidation(t *testing.T) {
	for _, args := range [][]string{nil, {""}, {"worker", "extra"}, {"worker", "--unknown"}, {"worker", "--from", "local"}, {"worker", "--lan", "home"}, {"worker", "--wait-online", "11m"}, {"worker", "--wait-online", "10ms"}, {"worker", "--wait-online", "-1s"}} {
		if err := wakeCLI(context.Background(), client.Client{}, args); err == nil {
			t.Fatal("accepted invalid wake arguments", args)
		}
	}
}

func TestWakeCLIReportsFactsSeparately(t *testing.T) {
	sent := model.WakeResult{Target: "id", Source: "local", Packets: 1}
	for _, test := range []struct {
		report client.WakeReport
		want   string
	}{
		{client.WakeReport{WakeResult: sent}, "Sent 1 Wake-on-LAN packet(s) via local. Wake-up is not confirmed.\n"},
		{client.WakeReport{WakeResult: sent, WakeWait: &client.WakeWait{Online: true, Ready: true, WaitedSeconds: 41.5}},
			"Sent 1 Wake-on-LAN packet(s) via local.\nnas came online after 41.5 seconds.\nIt is ready for work.\n"},
		{client.WakeReport{WakeResult: sent, WakeWait: &client.WakeWait{Online: true, Disabled: true, WaitedSeconds: 3}},
			"Sent 1 Wake-on-LAN packet(s) via local.\nnas came online after 3.0 seconds.\nIt is disabled and accepts no work.\n"},
		{client.WakeReport{WakeResult: sent, WakeWait: &client.WakeWait{WaitedSeconds: 60}},
			"Sent 1 Wake-on-LAN packet(s) via local.\nnas was not seen online after 60.0 seconds.\n"},
		{client.WakeReport{WakeWait: &client.WakeWait{Online: true, AlreadyOnline: true, Ready: true}},
			"nas was already online; no packet was sent.\nIt is ready for work.\n"},
	} {
		var out strings.Builder
		printWake(&out, "nas", test.report)
		if out.String() != test.want {
			t.Errorf("printed %q, want %q", out.String(), test.want)
		}
	}
	late := client.WakeReport{WakeResult: sent, WakeWait: &client.WakeWait{WaitedSeconds: 60, LastError: "gateway unavailable"}}
	var out strings.Builder
	if err := finishWake(&out, "nas", time.Minute, false, late, nil); err == nil || !strings.Contains(err.Error(), "the packets were sent") {
		t.Error("machine that did not appear in time:", err)
	}
	if !strings.Contains(out.String(), "state is unknown: gateway unavailable") {
		t.Error("unreadable directory reported as offline:", out.String())
	}
	out.Reset()
	if err := finishWake(&out, "nas", time.Minute, true, late, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Error("interrupted wait:", err)
	}
	var facts map[string]any
	if err := json.Unmarshal([]byte(out.String()), &facts); err != nil || facts["packets"] != 1.0 || facts["online"] != false || facts["ready"] != false {
		t.Error("facts of an interrupted wait", out.String(), err)
	}
	out.Reset()
	if err := finishWake(&out, "nas", 0, false, client.WakeReport{WakeResult: sent}, errors.New("no sender")); err == nil || out.Len() != 0 {
		t.Error("failed send printed a result", out.String(), err)
	}
	if err := finishWake(&out, "nas", time.Minute, false, client.WakeReport{WakeResult: sent, WakeWait: &client.WakeWait{Online: true, ControlPending: true}}, nil); err != nil {
		t.Error("an online machine is a success:", err)
	}
}
