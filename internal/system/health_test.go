package system

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/koltyakov/control/internal/model"
)

func TestHealthHintsSeparateCausesFromReadings(t *testing.T) {
	blocked := func(throughout int, hung uint64, load float64) model.BlockedTasks {
		return model.BlockedTasks{State: model.HealthObserved, BlockedThroughout: &throughout, HungTaskDetections: &hung, Load1: &load}
	}
	unreadable := blocked(2, 0, 0.5)
	unreadable.HungTaskDetections, unreadable.Load1 = nil, nil
	marker := model.PendingRestart{State: model.RestartMarkerPresent}
	for _, tt := range []struct {
		name    string
		tasks   model.BlockedTasks
		restart model.PendingRestart
		want    []string
	}{
		{"healthy", blocked(0, 0, 8), model.PendingRestart{State: model.RestartNoMarker}, []string{}},
		{"earlier hang that recovered", blocked(0, 40, 0.1), model.PendingRestart{}, []string{}},
		{"stuck driver", blocked(16, 36060, 16.07), marker, []string{model.HintTasksStuck, model.HintLoadInflated, model.HintRestart}},
		{"slow storage on a busy machine", blocked(1, 0, 12), model.PendingRestart{}, []string{model.HintTasksWaiting}},
		{"missing counters", unreadable, model.PendingRestart{State: model.HealthUnknown}, []string{model.HintTasksWaiting}},
		{"unsupported", model.BlockedTasks{State: model.HealthUnsupported}, model.PendingRestart{State: model.HealthUnsupported}, []string{}},
	} {
		if got := healthHints(model.MachineHealth{BlockedTasks: tt.tasks, PendingRestart: tt.restart}); got == nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: hints %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestHealthProbeSharesOneScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scans, release := 0, make(chan struct{})
		p := HealthProbe{observe: func(ctx context.Context) (model.MachineHealth, error) {
			scans++
			select {
			case <-release:
				return model.MachineHealth{PendingRestart: model.PendingRestart{State: model.RestartMarkerPresent}}, nil
			case <-ctx.Done():
				return model.MachineHealth{}, ctx.Err()
			}
		}}
		leaving, leave := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() { _, err := p.Check(leaving, t.Context()); left <- err }()
		synctest.Wait()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if h, err := p.Check(t.Context(), t.Context()); err != nil || !slices.Equal(h.Hints, []string{model.HintRestart}) {
					t.Errorf("shared check: %+v, %v", h, err)
				}
			})
		}
		synctest.Wait()
		// The caller that started the scan may leave without ending it for others.
		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled caller: %v", err)
		}
		close(release)
		wg.Wait()
		if scans != 1 {
			t.Errorf("%d scans for nine callers", scans)
		}
		if _, err := p.Check(t.Context(), t.Context()); err != nil || scans != 2 {
			t.Errorf("a later check must look again: %d scans, %v", scans, err)
		}
	})
}

func TestHealthProbeEndsWithTheNode(t *testing.T) {
	life, stop := context.WithCancel(t.Context())
	p := HealthProbe{observe: func(ctx context.Context) (model.MachineHealth, error) {
		stop()
		<-ctx.Done()
		return model.MachineHealth{}, ctx.Err()
	}}
	if _, err := p.Check(t.Context(), life); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestHealthUnsupportedPlatform(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("Linux reads the machine")
	}
	var p HealthProbe
	h, err := p.Check(t.Context(), t.Context())
	if err != nil || h.BlockedTasks.State != model.HealthUnsupported || h.BlockedTasks.Blocked != nil || h.PendingRestart.State != model.HealthUnsupported || len(h.Hints) != 0 {
		t.Fatalf("%+v, %v", h, err)
	}
}
