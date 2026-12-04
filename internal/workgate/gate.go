// Package workgate provides atomic admission and idle maintenance reservations.
package workgate

import (
	"context"
	"errors"
	"sync"
)

type Gate struct {
	mu       sync.Mutex
	active   int
	paused   bool
	disabled bool
	changed  chan struct{}
	// background holds admitted work that gives way to a reservation. It is not
	// active work: it never keeps the gate from being idle.
	background map[*backgroundTicket]struct{}
}

type backgroundTicket struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func New() *Gate {
	return &Gate{changed: make(chan struct{}), background: map[*backgroundTicket]struct{}{}}
}

// Enter waits while reserved for maintenance. An operation is not accepted until
// it owns a ticket. Existing tickets always run to completion.
func (g *Gate) Enter(ctx context.Context) (func(), error) {
	for {
		g.mu.Lock()
		if err := ctx.Err(); err != nil {
			g.mu.Unlock()
			return nil, err
		}
		if g.disabled {
			g.mu.Unlock()
			return nil, errors.New("machine is disabled by its fleet owner")
		}
		if !g.paused {
			g.active++
			g.mu.Unlock()
			var once sync.Once
			return func() { once.Do(func() { g.mu.Lock(); g.active--; g.mu.Unlock() }) }, nil
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

// EnterBackground admits work that StopBackground may cancel. It refuses instead
// of waiting while the gate is reserved or disabled, atomically with
// PauseIfIdle and ReserveIfIdle. The work must use the returned context and call
// release when it has ended.
func (g *Gate) EnterBackground(ctx context.Context) (context.Context, func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if g.disabled {
		return nil, nil, errors.New("machine is disabled by its fleet owner")
	}
	if g.paused {
		return nil, nil, errors.New("machine is reserved for maintenance")
	}
	ctx, cancel := context.WithCancel(ctx)
	t := &backgroundTicket{cancel: cancel, done: make(chan struct{})}
	g.background[t] = struct{}{}
	return ctx, sync.OnceFunc(func() {
		cancel()
		g.mu.Lock()
		delete(g.background, t)
		g.mu.Unlock()
		close(t.done)
	}), nil
}

// StopBackground cancels the background work admitted so far and reports whether
// all of it ended within ctx. While the gate is reserved nothing new can enter,
// so success then means that no background work is left.
func (g *Gate) StopBackground(ctx context.Context) bool {
	g.mu.Lock()
	tickets := make([]*backgroundTicket, 0, len(g.background))
	for t := range g.background {
		t.cancel()
		tickets = append(tickets, t)
	}
	g.mu.Unlock()
	for _, t := range tickets {
		select {
		case <-t.done:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

func (g *Gate) PauseIfIdle() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != 0 {
		return false
	}
	g.paused = true
	return true
}

// ReserveIfIdle acquires a new maintenance reservation without stealing an
// existing update reservation or bypassing disabled admission.
func (g *Gate) ReserveIfIdle() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != 0 || g.paused || g.disabled {
		return false
	}
	g.paused = true
	return true
}

func (g *Gate) Resume() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paused {
		g.paused = false
		close(g.changed)
		g.changed = make(chan struct{})
	}
}

// SetDisabled changes admission without cancelling already accepted work or
// disturbing an independent managed-update reservation.
func (g *Gate) SetDisabled(disabled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disabled != disabled {
		g.disabled = disabled
		close(g.changed)
		g.changed = make(chan struct{})
	}
}

func (g *Gate) State() (active int, paused bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active, g.paused
}

// Admission reports, without entering, whether Enter would wait for a
// maintenance reservation or fail because admission is disabled.
func (g *Gate) Admission() (paused, disabled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused, g.disabled
}
