package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/installation"
	"github.com/koltyakov/control/internal/processutil"
	"github.com/koltyakov/control/internal/store"
	"github.com/koltyakov/control/internal/update"
)

func init() {
	// The temporary updater is a separate process of this test executable.
	if os.Getenv("CONTROL_TEST_BROKEN_SHA256") != "" {
		managedReadyTimeout = 3 * time.Second
	}
}

// The next version exits before it serves, so the updater has to go back.
func TestWindowsFailedUpdateRestartsPreviousVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	t.Setenv("CONTROL_TEST_CLI_MAIN", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	installed, next := filepath.Join(dir, "installed.exe"), filepath.Join(dir, "next.exe")
	broken := append(image[:len(image):len(image)], []byte("broken fixture")...)
	for path, data := range map[string][]byte{installed: image, next: broken} {
		if err = os.WriteFile(path, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	state := filepath.Join(dir, "state")
	current, err := inspectBinary(ctx, installed)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Write(filepath.Join(state, "runtime.json"), current); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(dir, "handoff.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	sum := sha256.Sum256(broken)
	cmd := exec.CommandContext(ctx, installed, "__test-managed-exec", state, next, "argument")
	processutil.HideWindow(cmd)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CONTROL_TEST_BROKEN_SHA256="+hex.EncodeToString(sum[:]))
	cmd.Stdout, cmd.Stderr = log, log
	if err = cmd.Run(); err != nil {
		data, _ := os.ReadFile(log.Name())
		t.Fatalf("handoff parent: %v: %s", err, data)
	}
	for {
		var result struct{ Executable string }
		var failure update.RuntimeFailure
		resultErr := store.Read(filepath.Join(state, "result.json"), &result)
		failureErr := store.Read(filepath.Join(state, "runtime-failed.json"), &failure)
		if resultErr == nil && failureErr == nil && failure.Restored {
			if !strings.EqualFold(result.Executable, installation.WindowsRuntimePath(state)) {
				t.Fatalf("restarted %s", result.Executable)
			}
			break
		}
		select {
		case <-ctx.Done():
			data, _ := os.ReadFile(log.Name())
			record, _ := json.Marshal(failure)
			t.Fatalf("previous version was not started again: %v, %v, %s: %s", resultErr, failureErr, record, data)
		case <-time.After(50 * time.Millisecond):
		}
	}
	var selected runtimeBinary
	if err = store.Read(filepath.Join(state, "runtime.json"), &selected); err != nil || selected != current {
		t.Fatalf("selection = %+v, %v", selected, err)
	}
	if err = update.Verify(installation.WindowsRuntimePath(state), current.Asset); err != nil {
		t.Fatal(err)
	}
}
