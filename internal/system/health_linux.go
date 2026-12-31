package system

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/model"
)

const (
	healthSample      = 3 * time.Second // Between the two looks at a blocked thread.
	healthScanTime    = 4 * time.Second
	healthMaxThreads  = 65536
	healthMaxPackages = 32
)

// healthHost is the file system that a check reads. It only ever reads stat and
// status of a process: cmdline and similar files wait for a lock that a stuck
// process can hold.
type healthHost struct {
	root       string
	maxThreads int
	scanTime   time.Duration
	wait       func(context.Context, time.Duration) error
}

func observeHealth(ctx context.Context) (model.MachineHealth, error) {
	return healthHost{root: "/", maxThreads: healthMaxThreads, scanTime: healthScanTime, wait: func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}.check(ctx)
}

func (h healthHost) check(ctx context.Context) (model.MachineHealth, error) {
	result := model.MachineHealth{PendingRestart: h.pendingRestart()}
	var err error
	result.BlockedTasks, err = h.blockedTasks(ctx)
	result.CheckedAt = time.Now().UTC()
	return result, err
}

// blockedThread identifies a thread and the last time it ran. The start time
// tells a reused ID apart, and any run changes the context switch count.
type blockedThread struct{ started, switches string }

func (h healthHost) blockedTasks(ctx context.Context) (model.BlockedTasks, error) {
	result := model.BlockedTasks{State: model.HealthUnknown}
	if data, err := h.read("proc/sys/kernel/hung_task_detect_count"); err == nil {
		if count, err := strconv.ParseUint(strings.TrimSpace(data), 10, 64); err == nil {
			result.HungTaskDetections = &count
		}
	}
	if data, err := h.read("proc/loadavg"); err == nil {
		first, _, _ := strings.Cut(data, " ")
		if load, err := strconv.ParseFloat(first, 64); err == nil {
			result.Load1 = &load
		}
	}
	processes, err := os.ReadDir(filepath.Join(h.root, "proc"))
	if err != nil {
		return result, ctx.Err()
	}
	// Containers and hidepid mounts hide the kernel's threads, which are the
	// ones that get stuck in drivers.
	if data, err := h.read("proc/2/stat"); err != nil || !strings.HasPrefix(data, "2 (kthreadd) ") {
		result.Partial = append(result.Partial, "restricted-process-view")
	}
	threads, blocked := 0, map[string]blockedThread{}
	deadline := time.Now().Add(h.scanTime)
scan:
	for _, process := range processes {
		if _, err := strconv.Atoi(process.Name()); err != nil {
			continue
		}
		tasks, err := os.ReadDir(filepath.Join(h.root, "proc", process.Name(), "task"))
		if err != nil {
			continue // It ended, or it is hidden.
		}
		for _, task := range tasks {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			if threads >= h.maxThreads {
				result.Partial = append(result.Partial, "thread-limit")
				break scan
			}
			if time.Now().After(deadline) {
				result.Partial = append(result.Partial, "time-limit")
				break scan
			}
			dir := filepath.Join("proc", process.Name(), "task", task.Name())
			state, started, ok := h.threadState(dir)
			if !ok {
				continue
			}
			threads++
			if state == "D" {
				blocked[dir] = blockedThread{started, h.contextSwitches(dir)}
			}
		}
	}
	if threads == 0 {
		return result, nil
	}
	count, throughout := len(blocked), 0
	if count > 0 {
		began := time.Now()
		if err := h.wait(ctx, healthSample); err != nil {
			return result, err
		}
		for dir, before := range blocked {
			state, started, ok := h.threadState(dir)
			if ok && state == "D" && before.switches != "" && before == (blockedThread{started, h.contextSwitches(dir)}) {
				throughout++
			}
		}
		result.SampleMillis = time.Since(began).Milliseconds()
	}
	result.State = model.HealthObserved
	result.Threads, result.Blocked, result.BlockedThroughout = &threads, &count, &throughout
	return result, nil
}

func (h healthHost) threadState(dir string) (state, started string, ok bool) {
	data, err := h.read(filepath.Join(dir, "stat"))
	if err != nil {
		return "", "", false
	}
	// The name in parentheses can contain anything, so start after its end.
	end := strings.LastIndex(data, ") ")
	if end < 0 {
		return "", "", false
	}
	fields := strings.Fields(data[end+2:])
	if len(fields) <= 19 {
		return "", "", false
	}
	return fields[0], fields[19], true
}

// contextSwitches returns both counters, or nothing if they are not readable.
func (h healthHost) contextSwitches(dir string) string {
	data, err := h.read(filepath.Join(dir, "status"))
	if err != nil {
		return ""
	}
	_, voluntary, ok := strings.Cut(data, "\nvoluntary_ctxt_switches:")
	if !ok {
		return ""
	}
	return strings.Join(strings.Fields(voluntary), " ")
}

func (h healthHost) read(name string) (string, error) {
	file, err := os.Open(filepath.Join(h.root, name))
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, 64<<10))
	return string(data), err
}

var debianPackage = regexp.MustCompile(`^[a-z0-9][a-z0-9+.:-]{0,127}$`)

func (h healthHost) pendingRestart() model.PendingRestart {
	// Other distributions have no such marker, so its absence means nothing.
	if _, err := os.Stat(filepath.Join(h.root, "etc/debian_version")); errors.Is(err, fs.ErrNotExist) {
		return model.PendingRestart{State: model.HealthUnsupported}
	} else if err != nil {
		return model.PendingRestart{State: model.HealthUnknown}
	}
	marker, err := os.Stat(filepath.Join(h.root, "run/reboot-required"))
	if errors.Is(err, fs.ErrNotExist) {
		return model.PendingRestart{State: model.RestartNoMarker}
	} else if err != nil {
		return model.PendingRestart{State: model.HealthUnknown}
	}
	at := marker.ModTime().UTC()
	result := model.PendingRestart{State: model.RestartMarkerPresent, MarkedAt: &at}
	// The list is optional. Hooks append to it, so names repeat.
	data, err := h.read("run/reboot-required.pkgs")
	if err != nil {
		return result
	}
	lines := bufio.NewScanner(strings.NewReader(data))
	for lines.Scan() {
		if name := strings.TrimSpace(lines.Text()); debianPackage.MatchString(name) {
			result.Packages = append(result.Packages, name)
		}
	}
	slices.Sort(result.Packages)
	result.Packages = slices.Compact(result.Packages)
	if extra := len(result.Packages) - healthMaxPackages; extra > 0 {
		result.Packages, result.OmittedPackages = result.Packages[:healthMaxPackages], extra
	}
	return result
}
