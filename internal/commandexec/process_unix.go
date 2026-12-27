//go:build !windows

package commandexec

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

type ownership struct {
	once        sync.Once
	err         error
	kill        func(int, syscall.Signal) error
	killSession func(leader int) error
}

func prepare(cmd *exec.Cmd, status, gate *os.File) (*ownership, [2]string, error) {
	// The helper leads a session and its first process group. Descendants may
	// move to other groups, as timeout(1) and shell job control do, but stay in
	// the session unless they leave it on purpose with setsid.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{status, gate}
	owner := &ownership{kill: syscall.Kill, killSession: killSession}
	cmd.Cancel = func() error { return owner.terminate(cmd.Process) }
	return owner, [2]string{"3", "4"}, nil
}

func (o *ownership) adopt(_ *os.Process) error { return nil }
func (o *ownership) close()                    {}

// The parent's own wait4 of the helper would mix in the helper's resident
// set, so Unix accounting comes from the helper's report instead.
func (o *ownership) usage(*os.ProcessState) *measured { return nil }

// programUsage reads the requested program's wait4 rusage in the helper. It
// covers the program and every descendant that was waited for before exiting,
// but not orphans reparented elsewhere or descendants still running when the
// program exits; group cleanup kills those after this reading.
func programUsage(state *os.ProcessState) *measured {
	rusage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok || rusage == nil {
		return nil
	}
	return rusageReading(rusage.Utime.Nano(), rusage.Stime.Nano(), int64(rusage.Maxrss), maxRSSUnit)
}

func (o *ownership) terminate(process *os.Process) error {
	// Cmd.Wait reaps the process before joining CommandContext's cancellation
	// watcher. Only the first caller may signal this group; all later callbacks
	// must be no-ops even if they arrive after reaping.
	o.once.Do(func() {
		o.err = o.kill(-process.Pid, syscall.SIGKILL)
		if errors.Is(o.err, syscall.ESRCH) {
			o.err = nil
		}
		// Not reaped yet, the helper still reserves the session's identity.
		o.err = errors.Join(o.err, o.killSession(process.Pid))
	})
	return o.err
}

// maxSessionScans bounds the race with descendants that keep creating others.
const maxSessionScans = 64

// killSession ends the members of a session outside its leader's process group.
// A member can create another process until it is killed, so it scans until
// nothing new turns up. Like the group signal, it skips processes of other
// accounts that this one may not signal. Any other failure is reported, since a
// member may still be running then.
func killSession(leader int) error {
	killed := map[int]bool{leader: true}
	var failed, err error
	for range maxSessionScans {
		var pids []int
		pids, err = processIDs()
		found := false
		for _, pid := range pids {
			if !killed[pid] && inSession(pid, leader) {
				killed[pid], found = true, true
				failed = errors.Join(failed, killMember(pid, leader))
			}
		}
		if !found && err == nil {
			return failed
		}
	}
	return errors.Join(failed, errors.New("descendants of the command could not all be found"), err)
}

func inSession(pid, leader int) bool {
	session, err := unix.Getsid(pid)
	return err == nil && session == leader
}

// killMember holds the process before checking it again, so that Linux cannot
// signal another process that got the same ID. Elsewhere only the instant
// between check and signal remains, too short for every other ID to be used.
func killMember(pid, leader int) error {
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer func() { _ = process.Release() }()
	if !inSession(pid, leader) {
		return nil
	}
	if err = process.Signal(syscall.SIGKILL); errors.Is(err, os.ErrProcessDone) || errors.Is(err, os.ErrPermission) {
		return nil
	}
	return err
}

func helperFiles(statusArg, gateArg string) (*os.File, *os.File, error) {
	statusFD, err := strconv.Atoi(statusArg)
	if err != nil || statusFD != 3 || gateArg != "4" {
		return nil, nil, errors.New("invalid command handles")
	}
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	return os.NewFile(3, "command-status"), os.NewFile(4, "command-gate"), nil
}

func hideChild(_ *exec.Cmd) {}

func terminateHelper() {
	_ = killSession(os.Getpid())
	_ = syscall.Kill(-os.Getpid(), syscall.SIGKILL)
}
