package node

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

var ErrUnregistered = errors.New("machine was unregistered by its fleet owner")

// Unregistered reports whether the node durably received identity retirement.
func (n *Node) Unregistered() bool { return n.currentMachineState().Unregistered }

func (n *Node) setStartupPending(pending bool) {
	n.lifecycleMu.Lock()
	defer n.lifecycleMu.Unlock()
	n.startupPending = pending
	n.work.SetDisabled(pending || n.machineState.Disabled || n.machineState.Unregistered)
}

func (n *Node) loadMachineState() error {
	path := filepath.Join(n.Config.DataDir, "machine-state.json")
	var state model.MachineState
	err := store.Read(path, &state)
	switch {
	case store.Damaged(err):
		// Stay disabled until the gateway repeats the policy. Its revisions
		// start at 1, so any answer replaces this one.
		slog.Error("the machine state record is damaged; moved it aside, and this node stays disabled until the gateway reports its state", "error", err)
		if err := store.MoveAside(path); err != nil {
			return err
		}
		state = model.MachineState{Disabled: true}
		if err := store.Write(path, state); err != nil {
			return err
		}
	case err != nil && !os.IsNotExist(err):
		return err
	}
	n.machineState = state
	n.work.SetDisabled(n.machineState.Disabled || n.machineState.Unregistered)
	return nil
}

func (n *Node) syncMachineState(ctx context.Context) error {
	// This signed read covers hints already received, including registration's
	// hint before the mandatory post-connect check. Keep hints arriving during
	// the request queued: its response may predate their policy change.
	select {
	case <-n.Peer.MachineStateWake():
	default:
	}
	current := n.currentMachineState()
	if current.Unregistered {
		// A previous acknowledgement may have been lost. Repeat it before
		// stopping: the gateway may keep a managed proxy running for it.
		n.acknowledgeRetirement(ctx, current.Revision, 1)
		return ErrUnregistered
	}
	state, supported, err := n.Peer.MachineState(ctx, current.Revision)
	if err != nil {
		return err
	}
	if !supported {
		if current.Disabled && current.Revision == 0 {
			// Only a damaged record gives this state, and such a gateway cannot
			// have disabled the machine.
			return n.applyMachineState(model.MachineState{})
		}
		return nil
	}
	if err := n.applyMachineState(state); err != nil {
		if errors.Is(err, ErrUnregistered) {
			n.acknowledgeRetirement(ctx, state.Revision, retirementAckAttempts)
		}
		return err
	}
	if state != current {
		// Acknowledge only after the policy is durable and admission has changed.
		_, _, err = n.Peer.MachineState(ctx, state.Revision)
	}
	return err
}

const retirementAckAttempts = 3

// acknowledgeRetirement reads the durable retirement revision with a signed
// proof after persisting it. The signature still verifies after credential
// revocation, so the gateway can release this identity's managed proxy
// dependency only once retirement is known to be applied. Failures are
// bounded and leave the dependency in place; the next start repeats it.
func (n *Node) acknowledgeRetirement(ctx context.Context, revision uint64, attempts int) {
	for attempt := range attempts {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if _, _, err := n.Peer.MachineState(ctx, revision); err == nil || ctx.Err() != nil {
			return
		} else {
			slog.Debug("acknowledge retirement", "error", err)
		}
	}
}

func (n *Node) applyMachineState(state model.MachineState) error {
	n.lifecycleMu.Lock()
	defer n.lifecycleMu.Unlock()
	if state.Revision < n.machineState.Revision {
		return errors.New("gateway machine state revision moved backwards")
	}
	if state != n.machineState {
		// Block admission before persistence. Failure cannot accidentally enable work.
		if state.Disabled || state.Unregistered {
			n.work.SetDisabled(true)
			// A probe that still runs has a ticket from before, and could record an
			// event that other machines act on.
			if !n.stopProbes() {
				slog.Warn("a monitor probe has not ended yet; an event it was already writing may still appear")
			}
		}
		if err := store.Write(filepath.Join(n.Config.DataDir, "machine-state.json"), state); err != nil {
			return err
		}
		n.machineState = state
		n.work.SetDisabled(n.startupPending || state.Disabled || state.Unregistered)
		if state.Unregistered {
			return ErrUnregistered
		}
	}
	return nil
}

// Policy polling is signed gateway HTTP from every node. Gateway hints make the
// fast rate necessary only while disconnected or talking to an older gateway.
const (
	machineStatePoll       = 2 * time.Second
	machineStatePushedPoll = 30 * time.Second
)

func (n *Node) runMachineState(ctx context.Context) {
	// Start already checked policy after connecting. Wait for a fresh hint or
	// the fallback deadline instead of immediately repeating that request.
	timer := time.NewTimer(n.machineStateInterval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-n.Peer.MachineStateWake():
		}
		if err := n.syncMachineState(ctx); errors.Is(err, ErrUnregistered) {
			n.cancel()
			if n.shutdown != nil {
				n.shutdown()
			}
			return
		} else if err != nil && ctx.Err() == nil {
			slog.Debug("machine state refresh", "error", err)
		}
		timer.Reset(n.machineStateInterval())
	}
}

func (n *Node) machineStateInterval() time.Duration {
	if n.Peer.MachineStatePushed() {
		return machineStatePushedPoll
	}
	return machineStatePoll
}

func (n *Node) currentMachineState() model.MachineState {
	n.lifecycleMu.Lock()
	defer n.lifecycleMu.Unlock()
	return n.machineState
}
