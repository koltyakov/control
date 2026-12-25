package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// A failed remote command must never look successful, whatever part of its
// status the local system can report.
func TestExitStatusKeepsRemoteFailures(t *testing.T) {
	for _, test := range []struct {
		goos       string
		err        error
		want       int
		wantStderr string
	}{
		{"darwin", shellExitStatus(3), 3, ""},
		{"linux", shellExitStatus(255), 255, ""},
		{"linux", shellExitStatus(256), 255, "status 256"},
		{"darwin", shellExitStatus(512), 255, "status 512"},
		{"linux", shellExitStatus(3010), 255, "status 3010"},
		{"linux", shellExitStatus(0xC0000005), 255, "status 3221225477"},
		{"linux", shellExitStatus(-1), 255, "status -1"},
		{"windows", shellExitStatus(256), 256, ""},
		{"windows", shellExitStatus(3010), 3010, ""},
		{"linux", fmt.Errorf("restore terminal: %w", shellExitStatus(512)), 255, "status 512"},
		{"linux", execFailure{errors.New("worker lost")}, 255, "worker lost"},
		{"linux", errors.New("bad arguments"), 1, "bad arguments"},
	} {
		var stderr strings.Builder
		if got := exitStatus(test.goos, test.err, &stderr); got != test.want {
			t.Errorf("%s: %v exits with %d, want %d", test.goos, test.err, got, test.want)
		}
		if (stderr.Len() != 0) != (test.wantStderr != "") || !strings.Contains(stderr.String(), test.wantStderr) {
			t.Errorf("%s: %v printed %q", test.goos, test.err, stderr.String())
		}
	}
}

// The same through the operating system, which is where the status got lost.
func TestExitStatusReachesTheCaller(t *testing.T) {
	if remote := os.Getenv("CONTROL_EXIT_STATUS_HELPER"); remote != "" {
		status, _ := strconv.Atoi(remote)
		os.Exit(exitStatus(runtime.GOOS, shellExitStatus(status), os.Stderr))
	}
	for _, remote := range []int{3, 256, 512, 3010} {
		command := exec.Command(os.Args[0], "-test.run=^TestExitStatusReachesTheCaller$")
		command.Env = append(os.Environ(), "CONTROL_EXIT_STATUS_HELPER="+strconv.Itoa(remote))
		_ = command.Run()
		want := remote
		if runtime.GOOS != "windows" && remote > 255 {
			want = 255
		}
		if got := command.ProcessState.ExitCode(); got != want {
			t.Errorf("remote status %d reached the caller as %d, want %d", remote, got, want)
		}
	}
}
