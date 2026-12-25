package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
)

// TestExecOutputHelper is the remote command of the tests below.
func TestExecOutputHelper(*testing.T) {
	switch os.Getenv("CONTROL_EXEC_OUTPUT_HELPER") {
	case "":
		return
	case "fail":
		fmt.Println("partial result")
		fmt.Fprintln(os.Stderr, "diagnostics")
		os.Exit(3)
	case "echo":
		_, _ = io.Copy(os.Stdout, os.Stdin)
		os.Exit(0)
	case "large":
		line := strings.Repeat("x", 1023) + "\n"
		for range 11 << 10 {
			_, _ = io.WriteString(os.Stdout, line)
		}
		os.Exit(0)
	case "live":
		fmt.Println("started")
		// Ends only after the caller has seen the first line.
		for {
			if _, err := os.Stat(os.Getenv("CONTROL_EXEC_OUTPUT_RELEASE")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Fprintln(os.Stderr, "finished")
		os.Exit(0)
	case "hang":
		time.Sleep(time.Minute)
		os.Exit(0)
	}
}

func execFixture(t *testing.T) (client.Client, model.TaskSpec) {
	t.Helper()
	const super = "exec-output-test-superuser-1234567890"
	g, err := gateway.New(t.TempDir(), "", gateway.Options{SuperuserKey: super})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	s := httptest.NewServer(g.Handler())
	t.Cleanup(s.Close)
	var account struct{ Token string }
	if err := (client.Admin{URL: s.URL, Key: super}).JSON(t.Context(), "POST", "/v1/admin/users", map[string]string{"name": "exec-user"}, &account); err != nil {
		t.Fatal(err)
	}
	w, err := node.New(node.Config{Name: "worker", Gateway: s.URL, Token: account.Token, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := w.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := (client.Client{}).WithStandalone(t.Context(), client.StandaloneConfig{Gateway: client.Admin{URL: s.URL, Key: account.Token}, StateDir: t.TempDir(), RelayOnly: true, AccountRouting: true})
	t.Cleanup(func() { _ = c.Close() })
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return c, model.TaskSpec{Capability: "exec.run", TimeoutSeconds: 60, Args: model.JSON(map[string]any{"command": executable, "args": []string{"-test.run=^TestExecOutputHelper$"}})}
}

func TestExecOutputReportsStreamsAndStatus(t *testing.T) {
	c, spec := execFixture(t)
	t.Setenv("CONTROL_EXEC_OUTPUT_HELPER", "fail")
	for _, follow := range []bool{false, true} {
		var stdout, stderr bytes.Buffer
		err := execOutput(t.Context(), c, "worker", spec, follow, &stdout, &stderr)
		var status shellExitStatus
		if !errors.As(err, &status) || status != 3 {
			t.Fatalf("follow=%v: exit status lost: %v", follow, err)
		}
		if follow {
			// The log does not record which stream a line came from.
			if out := stdout.String(); !strings.Contains(out, "partial result") || !strings.Contains(out, "diagnostics") {
				t.Fatalf("combined output is %q", out)
			}
		} else if stdout.String() != "partial result\n" || !strings.HasSuffix(stderr.String(), "diagnostics\n") {
			t.Fatalf("streams mixed: stdout %q, stderr %q", stdout.String(), stderr.String())
		}
	}

	// A failure without an exit status must not look like the command's own.
	t.Setenv("CONTROL_EXEC_OUTPUT_HELPER", "hang")
	spec.TimeoutSeconds = 1
	var stdout, stderr bytes.Buffer
	var failure execFailure
	if err := execOutput(t.Context(), c, "worker", spec, false, &stdout, &stderr); !errors.As(err, &failure) {
		t.Fatalf("timeout reported as %v", err)
	}
	if err := execOutput(t.Context(), c, "missing", spec, true, &stdout, &stderr); !errors.As(err, &failure) {
		t.Fatalf("unknown worker reported as %v", err)
	}
}

func TestExecOutputPassesStdin(t *testing.T) {
	c, spec := execFixture(t)
	t.Setenv("CONTROL_EXEC_OUTPUT_HELPER", "echo")
	text, err := readExecStdin(strings.NewReader("first\nzweite Zeile: ü\n"))
	if err != nil {
		t.Fatal(err)
	}
	executable, _ := os.Executable()
	spec.Args = model.JSON(map[string]any{"command": executable, "args": []string{"-test.run=^TestExecOutputHelper$"}, "stdin": text})
	var stdout, stderr bytes.Buffer
	if err := execOutput(t.Context(), c, "worker", spec, false, &stdout, &stderr); err != nil || stdout.String() != text {
		t.Fatalf("stdin arrived as %q: %v", stdout.String(), err)
	}
	// The whole documented size arrives, also if JSON escapes every byte of it.
	for _, char := range []string{"a", "\x01"} {
		text, err := readExecStdin(strings.NewReader(strings.Repeat(char, maxExecStdin)))
		if err != nil {
			t.Fatal(err)
		}
		spec.Args = model.JSON(map[string]any{"command": executable, "args": []string{"-test.run=^TestExecOutputHelper$"}, "stdin": text})
		stdout.Reset()
		if err := execOutput(t.Context(), c, "worker", spec, false, &stdout, &stderr); err != nil || stdout.String() != text {
			t.Fatalf("1 MiB of %q arrived as %d bytes: %v", char, stdout.Len(), err)
		}
	}
	if _, err := readExecStdin(strings.NewReader("\xff")); err == nil {
		t.Fatal("binary stdin accepted, but the request cannot carry it unchanged")
	}
	if _, err := readExecStdin(strings.NewReader(strings.Repeat("a", maxExecStdin+1))); err == nil {
		t.Fatal("oversized stdin accepted")
	}
}

type signalWriter struct {
	bytes.Buffer
	once  bool
	first func(string)
}

func (w *signalWriter) Write(b []byte) (int, error) {
	n, err := w.Buffer.Write(b)
	if !w.once && strings.Contains(w.String(), "\n") {
		w.once = true
		w.first(w.String())
	}
	return n, err
}

func TestExecFollowShowsOutputWhileRunning(t *testing.T) {
	c, spec := execFixture(t)
	release := t.TempDir() + "/release"
	t.Setenv("CONTROL_EXEC_OUTPUT_HELPER", "live")
	t.Setenv("CONTROL_EXEC_OUTPUT_RELEASE", release)
	stdout := &signalWriter{first: func(text string) {
		if text != "started\n" {
			t.Errorf("first output is %q", text)
		}
		if err := os.WriteFile(release, nil, 0600); err != nil {
			t.Error(err)
		}
	}}
	var stderr bytes.Buffer
	if err := execOutput(t.Context(), c, "worker", spec, true, stdout, &stderr); err != nil || stdout.String() != "started\nfinished\n" {
		t.Fatalf("followed output %q: %v", stdout.String(), err)
	}
}

func TestExecOutputReportsOmittedOutput(t *testing.T) {
	c, spec := execFixture(t)
	t.Setenv("CONTROL_EXEC_OUTPUT_HELPER", "large")
	for _, follow := range []bool{false, true} {
		var stdout, stderr bytes.Buffer
		if err := execOutput(t.Context(), c, "worker", spec, follow, &stdout, &stderr); err != nil {
			t.Fatal(err)
		}
		if follow && (stdout.Len() != 10<<20 || !strings.Contains(stderr.String(), fmt.Sprintf("%d more bytes", 1<<20))) {
			t.Errorf("followed %d bytes and reported %q", stdout.Len(), stderr.String())
		}
		if !follow && (stdout.Len() > 2<<20 || !strings.Contains(stderr.String(), "the middle of the output was omitted")) {
			t.Errorf("printed %d bytes and reported %q", stdout.Len(), stderr.String())
		}
	}
}

func TestTaskPageFilters(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	params := map[string]any{}
	if err := filterTaskPage(params, "running,queued,running", "90m", now); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(params["states"], params["updatedSince"]); got != "[queued running]2026-03-01T10:30:00Z" {
		t.Fatal(got)
	}
	params = map[string]any{}
	if err := filterTaskPage(params, "", "", now); err != nil || len(params) != 0 {
		t.Fatal("an unfiltered page sent filters", params, err)
	}
	for _, bad := range [][2]string{{"done", ""}, {"running,", ""}, {"", "-2h"}, {"", "yesterday"}} {
		if err := filterTaskPage(map[string]any{}, bad[0], bad[1], now); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
