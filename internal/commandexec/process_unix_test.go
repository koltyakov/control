//go:build !windows

package commandexec

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func detachFixture(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// regroupFixture moves a child to its own process group, as timeout(1) does.
func regroupFixture(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// Run the real helper without the parent's usual group kill. The command
// returns with a listener alive in a different process group.
func TestHelperFinishesSessionCleanup(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "gate EOF after result", true: "broken status pipe"}[broken], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "listener")
			request := fixtureCommand(ctx, "regrouped", path)
			status, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = status.Close(); _ = writer.Close() }()
			reader, gate, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Close(); _ = gate.Close() }()
			helper := exec.CommandContext(ctx, request.Path)
			helper.Env = request.Env
			_, handles, err := prepare(helper, writer, reader)
			if err != nil {
				t.Fatal(err)
			}
			helper.Args = append([]string{request.Path, helperMode, handles[0], handles[1], request.Path}, request.Args...)
			if broken {
				_ = status.Close()
			}
			if err = helper.Start(); err != nil {
				t.Fatal(err)
			}
			_ = writer.Close()
			_ = reader.Close()
			if _, err = gate.Write([]byte{1}); err != nil {
				t.Error(err)
			}
			if !broken {
				var result outcome
				if err = json.NewDecoder(status).Decode(&result); err != nil || result.ExitCode != 0 {
					t.Errorf("command result: %+v, %v", result, err)
				}
				_ = gate.Close()
			}
			if err = helper.Wait(); err == nil || ctx.Err() != nil {
				t.Fatalf("helper exit: %v, context: %v", err, ctx.Err())
			}
			checkFixtureStopped(t, path)
		})
	}
}

func selfCPU() time.Duration {
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) != nil {
		return 0
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// A program that never started has no rusage on Unix: only wall time is
// known, and CPU and memory are omitted rather than reported as zero.
func TestRunWithUsageOmitsUnknownReadings(t *testing.T) {
	missing := exec.CommandContext(t.Context(), filepath.Join(t.TempDir(), "absent-command"))
	exit, usage, err := RunWithUsage(t.Context(), missing)
	if exit != -1 || err == nil || usage == nil || usage.WallMs == nil {
		t.Fatalf("exit=%d err=%v usage=%+v", exit, err, usage)
	}
	if encoded, _ := json.Marshal(usage); !strings.HasPrefix(string(encoded), `{"wallMs":`) || strings.Count(string(encoded), ":") != 1 {
		t.Fatalf("unknown readings were reported: %s", encoded)
	}
}

func TestEscapedDescendantOutputIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "listener")
	cmd := fixtureCommand(t.Context(), "escaped", path)
	_, err := Run(t.Context(), cmd)
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("escaped open output did not produce a bounded incomplete-output error: %v", err)
	}
	address, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	stopFixture(address)
}

func TestTerminationSignalsGroupOnlyOnce(t *testing.T) {
	unlisted := errors.New("processes unavailable")
	for name, test := range map[string]struct{ kill, scan error }{"success": {}, "group": {kill: syscall.EPERM}, "session": {scan: unlisted}, "both": {syscall.EPERM, unlisted}} {
		killErr, scanErr := test.kill, test.scan
		matches := func(err error) bool {
			return (err == nil) == (killErr == nil && scanErr == nil) && (killErr == nil || errors.Is(err, killErr)) && (scanErr == nil || errors.Is(err, scanErr))
		}
		t.Run(name, func(t *testing.T) {
			var calls, sessions atomic.Int32
			owner := &ownership{kill: func(pid int, signal syscall.Signal) error {
				if pid != -123 || signal != syscall.SIGKILL {
					t.Error("incorrect process group")
				}
				calls.Add(1)
				return killErr
			}, killSession: func(leader int) error {
				if leader != 123 {
					t.Error("incorrect session")
				}
				sessions.Add(1)
				return scanErr
			}}
			process := &os.Process{Pid: 123}
			var callers sync.WaitGroup
			for range 32 {
				callers.Go(func() {
					if err := owner.terminate(process); !matches(err) {
						t.Errorf("termination error changed: %v", err)
					}
				})
			}
			callers.Wait()
			// Simulate CommandContext's late cancellation after Wait has reaped
			// the helper. No real process identity is signalled by this test.
			if err := owner.terminate(process); !matches(err) || calls.Load() != 1 || sessions.Load() != 1 {
				t.Fatalf("late cancellation killed again: group=%d session=%d err=%v", calls.Load(), sessions.Load(), err)
			}
		})
	}
}
