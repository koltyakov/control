//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/store"
)

func TestManagedExecPreservesPIDAndRestoresSelection(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(dir, "installed control")
	next := filepath.Join(dir, "next control")
	if err = os.WriteFile(installed, image, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(next, append(image, []byte("next fixture")...), 0700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state with spaces")
	args := []string{"__test-managed-exec", state, next, "argument with spaces"}
	wantExecutable := filepath.Join(state, "runtime", "control")
	wantPrevious := installed
	for _, phase := range []string{"first update", "restart", "legacy recovery", "old updater", "second update"} {
		entry := installed
		switch phase {
		case "legacy recovery":
			// Legacy manual recovery records can name a launcher without version
			// metadata. They must still select and validate that exact image.
			if err = store.Write(filepath.Join(state, "runtime.json"), runtimeBinary{Path: next}); err != nil {
				t.Fatal(err)
			}
		case "old updater":
			// An older updater execs the selected versioned source directly.
			// The new binary must relocate before serving, even on a hash match.
			entry = next
			if err = os.Remove(wantExecutable); err != nil {
				t.Fatal(err)
			}
		case "second update":
			entry, wantPrevious = wantExecutable, next
			next = filepath.Join(dir, "another release")
			if err = os.WriteFile(next, append(image, []byte("second fixture")...), 0700); err != nil {
				t.Fatal(err)
			}
			args[2] = next
			if err = os.Remove(filepath.Join(state, "cleaned")); err != nil {
				t.Fatal(err)
			}
		}
		// Each handoff verifies the executable on disk. Earlier phases can take
		// most of a shared deadline on race-enabled Intel macOS runners.
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		cmd := exec.CommandContext(ctx, entry, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CONTROL_TEST_CLI_MAIN=1", "CONTROL_TEST_EXEC_ENV=retained")
		output, err := cmd.Output()
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		cancel()
		if err != nil {
			t.Fatalf("%s: %v: %s", phase, err, output)
		}
		var result struct {
			PID              int
			CWD, Environment string
			Args             []string
			Executable       string
		}
		if err = json.Unmarshal(output, &result); err != nil {
			t.Fatalf("invalid fixture output: %s: %v", output, err)
		}
		if result.PID != cmd.Process.Pid || result.CWD != dir || result.Environment != "retained" || fmt.Sprint(result.Args) != fmt.Sprint(args) {
			t.Fatalf("process handoff lost execution context: %+v, pid=%d", result, cmd.Process.Pid)
		}
		if result.Executable != wantExecutable {
			t.Fatalf("service ran from %q, want %q", result.Executable, wantExecutable)
		}
		var current, previous runtimeBinary
		if err = store.Read(filepath.Join(state, "runtime.json"), &current); err != nil {
			t.Fatal(err)
		}
		if err = store.Read(filepath.Join(state, "runtime-previous.json"), &previous); err != nil {
			t.Fatal(err)
		}
		if current.Path != next || current.Version == "" || current.Asset.SHA256 == "" || previous.Path != wantPrevious {
			t.Fatalf("wrong runtime selections: %+v, %+v", current, previous)
		}
	}
}
