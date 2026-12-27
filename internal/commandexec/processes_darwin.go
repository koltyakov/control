package commandexec

import "golang.org/x/sys/unix"

func processIDs() ([]int, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	pids := make([]int, 0, len(processes))
	for i := range processes {
		pids = append(pids, int(processes[i].Proc.P_pid))
	}
	return pids, err
}
