package client

import (
	"context"
	"errors"
	"fmt"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

// machineIDLength is the length of a machine ID, a hex SHA-256.
const machineIDLength = 64

type targetPinKey struct{}

type targetPin struct{ name, id string }

func withTargetPin(ctx context.Context, name, id string) context.Context {
	return context.WithValue(ctx, targetPinKey{}, targetPin{name: name, id: id})
}

// pinnedTarget returns the machine that calls to target reach under ctx: the ID
// that PinTarget resolved for this name, or target itself.
func pinnedTarget(ctx context.Context, target string) string {
	if pin, ok := ctx.Value(targetPinKey{}).(targetPin); ok && pin.name == target {
		return pin.id
	}
	return target
}

func targetPinned(ctx context.Context, target string) bool {
	pin, ok := ctx.Value(targetPinKey{}).(targetPin)
	return ok && pin.name == target
}

// PinTarget resolves a machine name once for a task's submission and every
// later read of it. Under the returned context target keeps meaning that
// machine, also after a rename gives its name to another one, while messages
// still show the name. A pinned target is not resolved again. The returned
// context is usable after an error too.
//
// The local API resolves names itself and has no call for it, so the machine is
// asked for its ID. If it does not tell, calls keep using the name.
func (c Client) PinTarget(ctx context.Context, target string) (context.Context, error) {
	if target == "" || targetPinned(ctx, target) {
		return ctx, nil
	}
	peer, err := c.backend(ctx)
	if err != nil {
		return ctx, err
	}
	if peer != nil {
		destination, err := peer.Lookup(ctx, target)
		if err != nil {
			return ctx, err
		}
		return withTargetPin(ctx, target, destination.ID), nil
	}
	if len(target) == machineIDLength {
		return withTargetPin(ctx, target, target), nil
	}
	var described struct {
		ID string `json:"id"`
	}
	if err := c.call(ctx, target, "node.describe", map[string]any{}, &described); err != nil && !errors.Is(err, model.ErrReplied) {
		return ctx, err
	}
	if len(described.ID) != machineIDLength {
		described.ID = target
	}
	return withTargetPin(ctx, target, described.ID), nil
}

// PinSubmission pins the machine of a task that is about to be submitted and
// then observed. An error means that nothing was submitted.
func (c Client) PinSubmission(ctx context.Context, target string) (context.Context, error) {
	ctx, err := c.PinTarget(ctx, target)
	if err != nil {
		err = notSent(err)
	}
	return ctx, err
}

// pinAccepted pins the worker of an accepted task. The task runs on while the
// connection is lost, so resolving is retried like the reads that follow.
func (c Client) pinAccepted(ctx context.Context, target string) (context.Context, error) {
	var retry taskRetry
	for {
		pinned, err := c.PinTarget(ctx, target)
		if err == nil || !retry.again(ctx, err) {
			return pinned, err
		}
	}
}

// lookupTarget reads the directory record of target, or of the machine pinned
// for it. Errors about a pinned machine also show the name the caller used.
func lookupTarget(ctx context.Context, peer *transport.Peer, target string) (model.Node, error) {
	id := pinnedTarget(ctx, target)
	destination, err := peer.Lookup(ctx, id)
	if err != nil && id != target {
		err = fmt.Errorf("worker %q: %w", target, err)
	}
	return destination, err
}

// PinTarget resolves a machine name once, as Client.PinTarget does, through the
// broker's machine list.
func (v *Vault) PinTarget(ctx context.Context, target string) (context.Context, error) {
	if target == "" || targetPinned(ctx, target) {
		return ctx, nil
	}
	if len(target) == machineIDLength {
		return withTargetPin(ctx, target, target), nil
	}
	id, err := v.machineID(ctx, target)
	if err != nil {
		return ctx, err
	}
	return withTargetPin(ctx, target, id), nil
}

// PinSubmission pins the machine of a new task as Client.PinSubmission does. A
// broker's authorization error is returned as it is.
func (v *Vault) PinSubmission(ctx context.Context, target string) (context.Context, error) {
	ctx, err := v.PinTarget(ctx, target)
	if err != nil && !VaultAuthorizationError(err) {
		err = notSent(err)
	}
	return ctx, err
}
