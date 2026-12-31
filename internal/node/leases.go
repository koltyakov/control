package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

const maxLeaseTTL = 24 * time.Hour

// nodeLeased is the code for work refused because of a lease.
const nodeLeased = "node_leased"

func (n *Node) loadLease() error {
	path := filepath.Join(n.Config.DataDir, "lease.json")
	var lease *model.Lease
	err := store.Read(path, &lease)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil && lease != nil && (lease.ID == "" || lease.Owner == "" || lease.Expires.IsZero()) {
		err = &store.DamagedError{Path: path, Err: errors.New("lease without an ID, owner or expiry")}
	}
	if store.Damaged(err) {
		return n.replaceDamagedLease(path, err)
	}
	if err != nil {
		return err
	}
	n.lease = lease
	return nil
}

// replaceDamagedLease keeps the node reserved for as long as the lost lease can
// have lasted, because its holder may count on exclusive use. This node's own
// identity holds the replacement, so it can be released on this machine.
func (n *Node) replaceDamagedLease(path string, damage error) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	written := info.ModTime()
	if now := time.Now(); written.After(now) {
		written = now
	}
	if err := store.MoveAside(path); err != nil {
		return err
	}
	expires := written.Add(maxLeaseTTL).UTC()
	if !time.Now().Before(expires) {
		slog.Warn("the lease record is damaged; moved it aside, and any lease in it has expired", "error", damage)
		return nil
	}
	lease := &model.Lease{ID: identity.NewID(), Owner: n.Identity.ID, Expires: expires}
	if err := store.Write(path, lease); err != nil {
		return err
	}
	n.lease = lease
	slog.Error("the lease record is damaged; moved it aside and keeping this node leased until the lost lease must have expired", "error", damage, "leaseId", lease.ID, "expires", expires)
	return nil
}

// Called with n.mu held. Expiry never permits overlapping a still-running task,
// including one whose acceptance is being written.
func (n *Node) leaseBusy() bool {
	if n.lease == nil {
		return false
	}
	for id := range n.cancels {
		if task := n.tasks[id]; task != nil && task.Spec.LeaseID == n.lease.ID {
			return true
		}
	}
	for _, pending := range n.accepting {
		if pending.leaseID == n.lease.ID {
			return true
		}
	}
	return false
}

// lockLeaseSettled returns with n.mu held, so a new mutation cannot start
// between waiting for persistence and checking admission.
func (n *Node) lockLeaseSettled(ctx context.Context) error {
	for {
		n.mu.Lock()
		if !n.leasePending {
			if err := ctx.Err(); err != nil {
				n.mu.Unlock()
				return err
			}
			return nil
		}
		settled := n.leaseSettled
		n.mu.Unlock()
		select {
		case <-settled:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// reserveLeaseSensitiveStream orders uploads, clipboard, and interactive
// shells against lease acquisition. Artifact, TCP and live screen streams
// deliberately do not use this guard. Maintenance admission must already be held.
func (n *Node) reserveLeaseSensitiveStream(ctx context.Context) (func(), error) {
	if err := n.lockLeaseSettled(ctx); err != nil {
		return nil, err
	}
	defer n.mu.Unlock()
	if n.lease != nil && (time.Now().Before(n.lease.Expires) || n.leaseBusy()) {
		return nil, &model.RPCError{Code: nodeLeased, Outcome: model.OutcomeNotAccepted, Message: "node is leased; this stream requires an unleased node"}
	}
	// The check and reservation share n.mu with leases.acquire. Neither side
	// can pass admission in the gap between the other's check and publication.
	n.activeInvocations++
	return sync.OnceFunc(func() {
		n.mu.Lock()
		n.activeInvocations--
		n.mu.Unlock()
	}), nil
}

// enterBackground admits work that this node starts by itself and that gives way
// to maintenance and to a lease. Holding the ticket before looking at the lease
// orders the two: acquiring one either finds the ticket, cancels it and waits for
// its release, or has already made this check wait or refuse.
func (n *Node) enterBackground(ctx context.Context) (context.Context, func(), error) {
	ctx, release, err := n.work.EnterBackground(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("this node is not accepting work: %w", err)
	}
	if err := n.lockLeaseSettled(ctx); err != nil {
		release()
		return nil, nil, errGaveWay
	}
	leased := n.leasedLocked()
	n.mu.Unlock()
	if leased {
		release()
		return nil, nil, errors.New("node is leased")
	}
	return ctx, release, nil
}

// leasedLocked reports whether only work of the lease may start. Caller holds mu.
func (n *Node) leasedLocked() bool {
	return n.lease != nil && (time.Now().Before(n.lease.Expires) || n.leaseBusy())
}

var errGaveWay = errors.New("gave way to maintenance or a lease")

func (n *Node) leaseMethod(owner, method string, args json.RawMessage) (_ any, err error) {
	// Until probes are stopped or the lease is written, an error changed nothing.
	acting := false
	defer func() {
		if err != nil && !acting {
			err = model.OperationError(err, model.OutcomeNotAccepted)
		}
	}()
	var q struct {
		ID         string `json:"id"`
		TTLSeconds int    `json:"ttlSeconds"`
	}
	if err := json.Unmarshal(args, &q); err != nil {
		return nil, err
	}
	if q.TTLSeconds == 0 {
		q.TTLSeconds = 300
	}
	if q.TTLSeconds < 1 || q.TTLSeconds > int(maxLeaseTTL/time.Second) {
		return nil, errors.New("lease TTL must be 1..86400 seconds")
	}
	if method == "leases.get" {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.lease == nil {
			return nil, nil
		}
		return *n.lease, nil
	}
	// Serialize lease mutations on leaseMu so the durable write below can
	// run without holding n.mu; lease-sensitive callers wait on the
	// pending flag instead of contending for n.mu through the sync.
	n.leaseMu.Lock()
	defer n.leaseMu.Unlock()
	n.mu.Lock()
	muHeld := true
	defer func() {
		if muHeld {
			n.mu.Unlock()
		}
	}()
	var next *model.Lease
	switch method {
	case "leases.acquire":
		if n.activeInvocations > 0 {
			return nil, errors.New("node has active invocations")
		}
		if n.lease != nil && (time.Now().Before(n.lease.Expires) || n.leaseBusy()) {
			return nil, &model.RPCError{Code: nodeLeased, Outcome: model.OutcomeNotAccepted, Message: "node is already leased"}
		}
		// Every non-terminal task has a cancel function; reservations are tasks
		// whose acceptance is still being written.
		if len(n.cancels) != 0 || len(n.accepting) != 0 {
			return nil, errors.New("node has active tasks")
		}
		next = &model.Lease{ID: identity.NewID(), Owner: owner}
	case "leases.renew", "leases.release":
		if n.lease == nil || n.lease.ID != q.ID || n.lease.Owner != owner {
			return nil, errors.New("lease not found or owned by another caller")
		}
		if method == "leases.renew" {
			if time.Now().After(n.lease.Expires) {
				return nil, errors.New("lease has expired")
			}
			copy := *n.lease
			copy.Expires = time.Now().Add(time.Duration(q.TTLSeconds) * time.Second).UTC()
			next = &copy
		} else if n.leaseBusy() {
			return nil, errors.New("lease still has active tasks")
		}
	}
	settled := make(chan struct{})
	n.leasePending, n.leaseSettled, acting = true, settled, true
	n.mu.Unlock()
	muHeld = false
	if method == "leases.acquire" {
		if !n.stopProbes() {
			// The pending lease keeps new probes waiting, like other invocations.
			// Publishing it now would let the one still ending overlap its work.
			n.mu.Lock()
			muHeld = true
			n.leasePending = false
			close(settled)
			return nil, errors.New("node has active invocations: a monitor probe has not ended yet")
		}
		// Waiting for probes must not use up the lease.
		next.Expires = time.Now().Add(time.Duration(q.TTLSeconds) * time.Second).UTC()
	}
	writeErr := store.Write(filepath.Join(n.Config.DataDir, "lease.json"), next)
	n.mu.Lock()
	muHeld = true
	n.leasePending = false
	close(settled)
	if writeErr != nil {
		return nil, writeErr
	}
	n.lease = next
	if next == nil {
		return nil, nil
	}
	return *next, nil
}
