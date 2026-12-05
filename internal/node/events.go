package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
)

const (
	eventHintInterval = 250 * time.Millisecond
	eventHintTimeout  = 10 * time.Second
)

func eventsDescription() map[string]any {
	return map[string]any{
		"protocol":          model.EventsProtocol,
		"methods":           []string{model.EventsEmit, model.EventsRead, model.EventsShare, model.EventsShares, model.EventsUnshare, model.EventsSubscribe, model.EventsSubscriptions, model.EventsUnsubscribe, model.EventsPause, model.MonitorsSet, model.MonitorsList, model.MonitorsRemove, model.MonitorsPause},
		"maxDataBytes":      model.MaxEventDataBytes,
		"maxRetainedEvents": model.MaxRetainedEvents,
		"consoleShares":     true,
	}
}

func (n *Node) eventMethod(ctx context.Context, caller, owner, method string, args json.RawMessage) (any, error) {
	switch method {
	case model.EventsEmit:
		var q model.EventEmitRequest
		if err := model.DecodeParams(args, &q); err != nil {
			return nil, fmt.Errorf("invalid event: %w", err)
		}
		return n.emitEvent(ctx, q.Type, q.Data, q.ID, "api", q.Hops)
	case model.EventsRead:
		var q model.EventReadRequest
		if err := model.DecodeParams(args, &q); err != nil {
			return nil, fmt.Errorf("invalid event read: %w", err)
		}
		if err := q.Validate(); err != nil {
			return nil, err
		}
		return n.events.read(ctx, q, func() (eventAccess, error) {
			// Every look at the log needs a fleet lock decision that is newer than
			// what it sees. The one that admitted this request is older.
			return n.eventAccess(withFleetVaultMemo(ctx), caller)
		})
	case model.EventsShare:
		var share model.EventShare
		if err := model.DecodeParams(args, &share); err != nil {
			return nil, fmt.Errorf("invalid event share: %w", err)
		}
		return n.eventShares.set(ctx, owner, standingPrincipalFor(ctx), share)
	case model.EventsShares:
		if err := model.DecodeParams(args, &struct{}{}); err != nil {
			return nil, fmt.Errorf("invalid event share listing: %w", err)
		}
		return n.eventShares.list(), nil
	case model.EventsUnshare:
		var q model.EventUnshareRequest
		if err := model.DecodeParams(args, &q); err != nil {
			return nil, fmt.Errorf("invalid event share removal: %w", err)
		}
		if err := q.Validate(); err != nil {
			return nil, err
		}
		removed, err := n.eventShares.remove(ctx, q)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"removed": removed}, nil
	case model.EventsSubscribe:
		var sub model.EventSubscription
		if err := model.DecodeParams(args, &sub); err != nil {
			return nil, fmt.Errorf("invalid event subscription: %w", err)
		}
		return n.subscribeEvents(ctx, caller, owner, sub)
	case model.EventsSubscriptions:
		if err := model.DecodeParams(args, &struct{}{}); err != nil {
			return nil, fmt.Errorf("invalid event subscription listing: %w", err)
		}
		return n.eventSubs.list(), nil
	case model.EventsUnsubscribe:
		var q model.EventUnsubscribeRequest
		if err := model.DecodeParams(args, &q); err != nil {
			return nil, fmt.Errorf("invalid event subscription removal: %w", err)
		}
		if err := q.Validate(); err != nil {
			return nil, err
		}
		removed, err := n.eventSubs.remove(ctx, q)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"removed": removed}, nil
	case model.EventsPause:
		var q model.EventPauseRequest
		if err := model.DecodeParams(args, &q); err != nil {
			return nil, fmt.Errorf("invalid event subscription pause: %w", err)
		}
		if err := q.Validate(); err != nil {
			return nil, err
		}
		return n.pauseEvents(ctx, owner, q)
	}
	return nil, errors.New("unknown event method")
}

// standingCapability returns the capability that a request to store a standing
// rule runs later, or nothing for any other method.
func standingCapability(method string, params json.RawMessage) (string, error) {
	switch method {
	case model.EventsSubscribe:
		var sub model.EventSubscription
		if err := model.DecodeParams(params, &sub); err != nil {
			return "", fmt.Errorf("invalid event subscription: %w", err)
		}
		return sub.Action.Capability, nil
	case model.MonitorsSet:
		var m model.EventMonitor
		if err := model.DecodeParams(params, &m); err != nil {
			return "", fmt.Errorf("invalid event monitor: %w", err)
		}
		return m.Probe.Capability, nil
	}
	return "", nil
}

// eventReader reports whether a caller is an enrolled worker, the only kind of
// peer that event shares can admit. peer is the gateway's record for caller.
// ClientSessions is the positive signal: every worker that can read events
// registers it, and the gateway refuses a client session that claims it,
// including one whose key has no execution permission and no separate owner.
func eventReader(caller string, peer model.Node) bool {
	return peer.ID == caller && peer.ClientSessions && peer.ClientOwner == "" && !peer.ExecutionAuthority
}

// authorizeStanding requires for a rule's capability exactly what tasks.start
// does.
func (n *Node) authorizeStanding(ctx context.Context, caller, capability string) error {
	if err := n.authorize(ctx, caller, capability); err != nil {
		return eventRefusal(model.EventNotAuthorized, err)
	}
	if _, ok := n.providers[capability]; !ok {
		return eventRefused(model.EventCapabilityUnknown, fmt.Sprintf("unknown capability %q", capability))
	}
	return nil
}

// sharedEventAccess returns what live shares let a worker read, or a refusal.
//
// A read by another worker has no account client behind it. Under a fleet lock
// the orchestrator that shared the events answers for it: one of its allowances
// has to cover this node and the reader together. Every share counts for itself.
// If a decision is missing the whole read is refused, because its cursor would
// otherwise pass events that the missing share covers.
func (n *Node) sharedEventAccess(ctx context.Context, reader string) (eventAccess, error) {
	access := n.eventShares.access(reader)
	if n.fleetVaultEnforced() {
		// Asking without a principal tells whether the fleet is locked at all. A
		// worker without a share gets that answer too, so an excluded one cannot
		// tell whether a share names it.
		shares := access.shares
		if len(shares) == 0 {
			shares = []storedEventShare{{}}
		}
		allowed := map[standingPrincipal]bool{}
		locked := true
		access.types = nil
		for _, share := range shares {
			var principal standingPrincipal
			if share.Principal != nil {
				principal = *share.Principal
			}
			if _, decided := allowed[principal]; !decided {
				decision, err := n.decideFleetVault(ctx, model.FleetVaultCheck{KeyID: principal.KeyID, OwnerID: principal.OwnerID, MachineIDs: []string{n.Identity.ID, reader}})
				if err != nil {
					return eventAccess{}, err
				}
				allowed[principal] = decision.Allowed
			}
			if allowed[principal] {
				locked = false
				access.types = append(access.types, share.Types...)
			}
		}
		if locked {
			return eventAccess{}, &model.RPCError{Code: model.FleetVaultDenied, Outcome: model.OutcomeNotAccepted, Message: "the fleet lock allows no event share to be read by this node; an orchestrator whose allowance covers both machines has to share the events"}
		}
		access.types = sortedSet(access.types)
	}
	if len(access.types) == 0 {
		return eventAccess{}, eventRefused(model.EventsNotShared, "events are not shared with this node")
	}
	return access, nil
}

// eventAccess follows how the request was admitted. Only the local API, an
// account client or an exact grant sees everything. Any other caller was
// admitted by a share and stays limited to it.
func (n *Node) eventAccess(ctx context.Context, caller string) (eventAccess, error) {
	if _, ok := ctx.Value(authorityContextKey{}).(authority); ok || caller == n.Identity.ID {
		return eventAccess{types: []string{"*"}}, nil
	}
	return n.sharedEventAccess(ctx, caller)
}

// emitEvent durably stores an event in this node's log and announces it.
// origin is "api" or "monitor:<id>"; callers have already been authorized. An
// id that is still retained returns the stored event when type and data agree.
func (n *Node) emitEvent(ctx context.Context, typ string, data json.RawMessage, id, origin string, hops int) (model.Event, error) {
	return n.emitEventWhile(ctx, nil, typ, data, id, origin, hops)
}

// emitEventWhile is emitEvent with a last check, see eventLog.emitWhile.
func (n *Node) emitEventWhile(ctx context.Context, live func() (func(), error), typ string, data json.RawMessage, id, origin string, hops int) (model.Event, error) {
	if !model.ValidEventType(typ) {
		return model.Event{}, fmt.Errorf("invalid event type %q; use 1-8 dot-separated segments of lowercase letters, digits, underscores and hyphens", bounded(typ, 128))
	}
	if model.ReservedEventType(typ) {
		return model.Event{}, errors.New("event types control and control.* are reserved")
	}
	if id != "" && !model.ValidEventID(id) {
		return model.Event{}, errors.New("event ID must be 1-64 ASCII letters, digits, underscores or hyphens")
	}
	if hops < 0 {
		return model.Event{}, errors.New("event hops cannot be negative")
	}
	if hops > model.MaxEventHops {
		return model.Event{}, eventRefused(model.EventLoop, fmt.Sprintf("event is %d steps into a chain of events; the limit is %d", hops, model.MaxEventHops))
	}
	data, err := model.NormalizeEventData(data)
	if err != nil {
		return model.Event{}, err
	}
	if n.ctx != nil && n.ctx.Err() != nil {
		return model.Event{}, errEventsClosed
	}
	event, _, err := n.events.emitWhile(ctx, model.Event{ID: id, Type: typ, Data: data, Origin: origin, Hops: hops}, live)
	if err != nil {
		return model.Event{}, err
	}
	return event, nil
}

// eventCommitted queues the hint for a stored event while the log still holds
// its writer, so hints are queued in sequence order with the right types.
func (n *Node) eventCommitted(event model.Event) {
	hint := model.EventHint{Epoch: n.events.epoch, Seq: event.Seq, Types: []string{event.Type}}
	n.announceEvents(hint)
	n.consolePositions.signal()
	// The gateway does not return a node's own hints.
	n.eventEngine.hint(n.Identity.ID, hint)
}

// eventPosition returns the log's epoch and newest sequence number, 0 when the
// log has never held an event.
func (n *Node) eventPosition() (epoch string, head uint64) { return n.events.position() }

// setEventAnnouncer installs the function that tells the fleet about new
// events. Without one, announcements are discarded.
func (n *Node) setEventAnnouncer(send func(context.Context, model.EventHint) error) {
	n.eventHints.mu.Lock()
	n.eventHints.send = send
	n.eventHints.mu.Unlock()
}

// announceEvents queues a best-effort hint without blocking. Hints queued
// before the next send merge into one; a hint without types means any type.
func (n *Node) announceEvents(hint model.EventHint) { n.eventHints.add(hint) }

// eventAnnouncer sends the first hint immediately and then at most one per
// interval, carrying the newest position.
type eventAnnouncer struct {
	mu      sync.Mutex
	send    func(context.Context, model.EventHint) error
	pending *model.EventHint
	newest  uint64 // Highest sequence number queued; one process has one epoch.
	wake    chan struct{}
}

func (a *eventAnnouncer) add(hint model.EventHint) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.send == nil {
		return
	}
	// A head read before a concurrent event was queued must not announce an
	// older position after it.
	a.newest = max(a.newest, hint.Seq)
	hint.Seq = a.newest
	if a.pending == nil {
		hint.Types = slices.Clone(hint.Types)
		a.pending = &hint
	} else {
		p := a.pending
		p.Seq = hint.Seq
		if len(p.Types) == 0 || len(hint.Types) == 0 {
			p.Types = nil
		} else {
			p.Types = sortedSet(append(p.Types, hint.Types...))
		}
	}
	// No types means unspecified, including for every hint merged later.
	if len(a.pending.Types) > model.MaxEventHintTypes {
		a.pending.Types = nil
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *eventAnnouncer) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		}
		a.mu.Lock()
		hint, send := a.pending, a.send
		a.pending = nil
		a.mu.Unlock()
		if hint == nil || send == nil {
			continue
		}
		sendCtx, cancel := context.WithTimeout(ctx, eventHintTimeout)
		err := send(sendCtx, *hint)
		cancel()
		if err != nil {
			slog.Debug("announce events", "error", err)
		}
		timer := time.NewTimer(eventHintInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
