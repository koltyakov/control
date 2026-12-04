package workgate

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestDisabledAdmissionPreservesWorkAndMaintenance(t *testing.T) {
	g := New()
	release, err := g.Enter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	g.SetDisabled(true)
	if _, err := g.Enter(context.Background()); err == nil {
		t.Fatal("disabled gate admitted work")
	}
	if active, _ := g.State(); active != 1 {
		t.Fatal("disable discarded active work")
	}
	release()
	if !g.PauseIfIdle() {
		t.Fatal("disabled idle machine cannot update")
	}
	g.Resume()
	if _, err := g.Enter(context.Background()); err == nil {
		t.Fatal("update resume enabled machine")
	}
	if !g.PauseIfIdle() {
		t.Fatal("pause")
	}
	g.SetDisabled(false)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := g.Enter(ctx); err == nil {
		t.Fatal("enable bypassed maintenance")
	}
	g.Resume()
	release, err = g.Enter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestBackgroundWorkGivesWay(t *testing.T) {
	g := New()
	ctx := t.Context()
	work, release, err := g.EnterBackground(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active, _ := g.State(); active != 0 || !g.PauseIfIdle() {
		t.Fatal("background work kept the gate from being idle", active)
	}
	if work.Err() != nil {
		t.Fatal("a reservation alone cancelled background work")
	}
	if _, _, err := g.EnterBackground(ctx); err == nil {
		t.Fatal("background work entered a reserved gate")
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if g.StopBackground(short) || work.Err() == nil {
		t.Fatal("did not cancel and wait")
	}
	go func() { <-work.Done(); time.Sleep(10 * time.Millisecond); release(); release() }()
	for range 2 {
		if !g.StopBackground(ctx) {
			t.Fatal("ended background work is still there")
		}
	}
	g.Resume()
	g.SetDisabled(true)
	if _, _, err := g.EnterBackground(ctx); err == nil {
		t.Fatal("background work entered a disabled gate")
	}
	g.SetDisabled(false)
	ended, end := context.WithCancel(ctx)
	end()
	if _, _, err := g.EnterBackground(ended); err == nil {
		t.Fatal("entered with an ended context")
	}
}

// Once reserved and stopped, no background work is running or can start.
func TestBackgroundAdmissionIsAtomicWithReservation(t *testing.T) {
	g := New()
	var mu sync.Mutex
	running, reserved := 0, false
	var workers sync.WaitGroup
	ctx, cancel := context.WithCancel(t.Context())
	for range 8 {
		workers.Go(func() {
			for ctx.Err() == nil {
				work, release, err := g.EnterBackground(ctx)
				if err != nil {
					time.Sleep(time.Microsecond)
					continue
				}
				mu.Lock()
				running++
				if reserved {
					t.Error("started during a reservation")
				}
				mu.Unlock()
				select {
				case <-work.Done():
				case <-time.After(time.Microsecond):
				}
				mu.Lock()
				running--
				mu.Unlock()
				release()
			}
		})
	}
	for range 500 {
		if !g.ReserveIfIdle() || !g.StopBackground(t.Context()) {
			t.Fatal("background work prevented a reservation")
		}
		mu.Lock()
		if running != 0 {
			t.Error("reserved while background work was running")
		}
		reserved = true
		mu.Unlock()
		mu.Lock()
		reserved = false
		mu.Unlock()
		g.Resume()
	}
	cancel()
	workers.Wait()
}
