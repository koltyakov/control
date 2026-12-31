package system

import (
	"context"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
)

const healthTimeout = 10 * time.Second

// HealthProbe checks the machine on demand. Periodic samples must not enumerate
// processes, so nothing else may call it on a schedule. Its zero value is ready.
type HealthProbe struct {
	mu      sync.Mutex
	running *healthRun
	observe func(context.Context) (model.MachineHealth, error) // Tests replace it.
}

type healthRun struct {
	done   chan struct{}
	health model.MachineHealth
	err    error
}

// Check joins a check that is already running, so concurrent callers cost one
// scan. A caller that leaves does not end it for the others; life does.
func (p *HealthProbe) Check(ctx, life context.Context) (model.MachineHealth, error) {
	if err := ctx.Err(); err != nil {
		return model.MachineHealth{}, err
	}
	p.mu.Lock()
	run := p.running
	if run == nil {
		run = &healthRun{done: make(chan struct{})}
		p.running = run
		observe := p.observe
		if observe == nil {
			observe = observeHealth
		}
		go func() {
			ctx, cancel := context.WithTimeout(life, healthTimeout)
			defer cancel()
			run.health, run.err = observe(ctx)
			run.health.Hints = healthHints(run.health)
			p.mu.Lock()
			p.running = nil
			p.mu.Unlock()
			close(run.done)
		}()
	}
	p.mu.Unlock()
	select {
	case <-run.done:
		return run.health, run.err
	case <-ctx.Done():
		return model.MachineHealth{}, ctx.Err()
	}
}

// healthHints is the only place that draws conclusions from the readings.
func healthHints(h model.MachineHealth) []string {
	hints := []string{}
	if blocked := h.BlockedTasks.BlockedThroughout; blocked != nil && *blocked > 0 {
		if hung := h.BlockedTasks.HungTaskDetections; hung != nil && *hung > 0 {
			hints = append(hints, model.HintTasksStuck)
		} else {
			hints = append(hints, model.HintTasksWaiting)
		}
		// Linux adds every blocked task to the load average.
		if load := h.BlockedTasks.Load1; load != nil && *load >= 1 && float64(*blocked) >= *load/2 {
			hints = append(hints, model.HintLoadInflated)
		}
	}
	if h.PendingRestart.State == model.RestartMarkerPresent {
		hints = append(hints, model.HintRestart)
	}
	return hints
}
