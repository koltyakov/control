//go:build compose

package compose_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/koltyakov/control/internal/model"
)

func TestConnectionSpeedtestCLI(t *testing.T) {
	ctx, _ := environment(t)
	for _, from := range []string{"", "source"} {
		args := []string{"speedtest", "worker", "--size", "9", "--samples", "3", "--json"}
		if from != "" {
			args = append(args, "--from", from)
		}
		var result model.ConnectionTestResult
		if err := json.Unmarshal(cli(t, ctx, args...), &result); err != nil {
			t.Fatal(err)
		}
		if result.Transport != os.Getenv("CONTROL_EXPECT_TRANSPORT") || result.Upload.Bytes != 9<<20 || result.Download.Bytes != 9<<20 || result.Latency.Samples != 3 || result.Upload.Mbps <= 0 || result.Download.Mbps <= 0 {
			t.Fatalf("invalid connection test: %+v", result)
		}
		if from != "" && result.Source != from {
			t.Fatal("wrong source", result)
		}
	}
}

// A worker-to-worker test leaves direct-attempt evidence on the source:
// an established WebRTC setup with pair counters, or none when relay-only.
func TestDirectAttemptDiagnosticsAfterWorkerTest(t *testing.T) {
	ctx, _ := environment(t)
	cli(t, ctx, "speedtest", "worker", "--from", "source", "--size", "1", "--samples", "1", "--json")
	var report struct {
		Transport      model.TransportStats      `json:"transport"`
		DirectAttempts model.DirectAttemptReport `json:"directAttempts"`
		STUNSockets    *model.STUNSocketSummary  `json:"stunSockets"`
	}
	if err := json.Unmarshal(cli(t, ctx, "diagnostics", "source", "--peer", "worker"), &report); err != nil {
		t.Fatal(err)
	}
	if report.STUNSockets == nil {
		t.Fatal("diagnostics lack socket telemetry")
	}
	if os.Getenv("CONTROL_EXPECT_TRANSPORT") == "relay" {
		if report.Transport.DirectAttempts != 0 || len(report.DirectAttempts.Peers) != 0 {
			t.Fatalf("relay-only worker recorded direct attempts: %+v", report.DirectAttempts)
		}
		return
	}
	established := false
	for _, peer := range report.DirectAttempts.Peers {
		for _, attempt := range peer.Recent {
			established = established || (attempt.Outcome == "established" && attempt.Pairs != nil && attempt.Pairs.Succeeded > 0)
		}
	}
	if !established || report.Transport.DirectAttempts == 0 {
		t.Fatalf("no established direct attempt: %+v", report.DirectAttempts)
	}
}
