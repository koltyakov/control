package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

// Events manages event logs, shares, subscriptions and monitors for one
// orchestrator. Machine names in its arguments are resolved to stable IDs
// before they enter a share or subscription, which outlive renames.
type Events struct {
	call    func(ctx context.Context, target, method string, params, result any) error
	resolve func(ctx context.Context, name string) (model.Node, error)
}

// Events uses the client's selected backend and authority.
func (c Client) Events() Events { return Events{call: c.Call, resolve: c.eventNode} }

// LocalNode returns a client for this host's own node API, whatever routing c
// has. The result shares c's lifetime and must not be closed separately.
func (c Client) LocalNode() Client {
	c.routing, c.eventSessions = nil, nil
	return c
}

// eventNode resolves a machine name or ID. An empty name is the local API's
// own node.
func (c Client) eventNode(ctx context.Context, name string) (model.Node, error) {
	peer, err := c.backend(ctx)
	if err != nil {
		return model.Node{}, err
	}
	if peer != nil {
		if name == "" {
			return model.Node{}, errors.New("a target machine is required")
		}
		node, err := peer.Lookup(ctx, name)
		if err != nil {
			// The transport reports an unknown name only as text. Other
			// failures say nothing about the name.
			if strings.HasPrefix(err.Error(), errUnknownEventNode.Error()) {
				err = fmt.Errorf("%w %q", errUnknownEventNode, name)
			}
			return model.Node{}, err
		}
		return eventMachine(node, name)
	}
	if name == "" {
		var local model.Node
		if err := c.call(ctx, "", "node.describe", map[string]any{}, &local); err != nil {
			return model.Node{}, err
		}
		return eventMachine(local, "the local node")
	}
	var nodes []model.Node
	if err := c.call(ctx, "", "nodes.list", map[string]any{}, &nodes); err != nil {
		return model.Node{}, err
	}
	return findEventNode(nodes, name)
}

func findEventNode(nodes []model.Node, name string) (model.Node, error) {
	for _, node := range nodes {
		if node.ID == name || node.Name == name {
			return eventMachine(node, name)
		}
	}
	return model.Node{}, fmt.Errorf("%w %q", errUnknownEventNode, name)
}

var errUnknownEventNode = errors.New("unknown node")

// eventMachine refuses live client sessions, which an ID lookup also finds but
// which hold no events and cannot be named by a share.
func eventMachine(node model.Node, name string) (model.Node, error) {
	if node.ClientOwner != "" || !model.ValidEventSource(node.ID) || node.ID == model.EventSourceAny {
		return model.Node{}, fmt.Errorf("%w: %q is not an enrolled machine", errUnknownEventNode, name)
	}
	return node, nil
}

// eventRefused reports a request that provably changed nothing.
func eventRefused(err error) bool {
	var rpc *model.RPCError
	return errors.As(err, &rpc) && (rpc.Outcome == "not_sent" || rpc.Outcome == model.OutcomeNotAccepted) || eventDenied(err)
}

// Nodes refuse event methods with a code. Before one, a client may have to
// describe the node or to obtain a grant, and a refusal of those is only text.
// So is the gateway's status for a login it no longer accepts.
var (
	nodeDenials    = []string{"caller is not authorized for ", "peer execution requires an account-authenticated orchestrator"}
	gatewayDenials = []string{"directory: 401 ", "directory: 403 ", "peer directory: 401 ", "peer directory: 403 "}
)

// eventDenied reports a definitive refusal of authority. Repeating the request
// cannot succeed until someone changes the node's rules or the fleet lock. An
// unavailable fleet lock decision is not one.
func eventDenied(err error) bool {
	if err == nil {
		return false
	}
	if !errors.Is(err, model.ErrReplied) && slices.ContainsFunc(gatewayDenials, func(text string) bool { return strings.HasPrefix(err.Error(), text) }) {
		return true
	}
	var rpc *model.RPCError
	if !errors.As(err, &rpc) {
		return false
	}
	switch rpc.Code {
	case model.EventNotAuthorized, model.EventsNotShared, model.FleetVaultDenied:
		return true
	}
	return notAuthorized(err)
}

// notAuthorized reports a refusal by a node's rules for a method other than an
// event method.
func notAuthorized(err error) bool {
	var rpc *model.RPCError
	return errors.As(err, &rpc) && errors.Is(err, model.ErrReplied) && slices.ContainsFunc(nodeDenials, func(text string) bool { return strings.HasPrefix(rpc.Message, text) })
}

// eventError explains a failure while keeping its code and delivery outcome.
func eventError(err error, outcome, message string) error {
	rpc := model.OperationError(err, "unknown")
	if outcome == "" {
		outcome = rpc.Outcome
	}
	return &model.RPCError{Code: rpc.Code, Outcome: outcome, Message: message + ": " + err.Error(), Cause: err}
}

func eventInput(err error) error { return model.OperationError(err, "not_sent") }

func (e Events) machine(ctx context.Context, name string) (model.Node, error) {
	node, err := e.resolve(ctx, name)
	if err != nil {
		return node, eventInput(err)
	}
	return node, nil
}

// eventRuleParams leaves out the fields only the node may set.
func eventRuleParams(rule any) (map[string]json.RawMessage, error) {
	var params map[string]json.RawMessage
	raw, err := json.Marshal(rule)
	if err == nil {
		err = json.Unmarshal(raw, &params)
	}
	if err != nil {
		return nil, eventInput(err)
	}
	delete(params, "owner")
	delete(params, "created")
	delete(params, "revision")
	return params, nil
}

// Emit stores one event on node. It sends once. The ID is chosen before sending
// and named in the error after a lost reply, so the caller can look for the
// event. Repeating the request is only harmless while the node retains the
// original: after that the same ID is a new event, and subscriptions act again.
func (e Events) Emit(ctx context.Context, node string, q model.EventEmitRequest) (model.Event, error) {
	if !model.ValidEventType(q.Type) || model.ReservedEventType(q.Type) {
		return model.Event{}, eventInput(fmt.Errorf("invalid event type %q; use 1-8 dot-separated segments of lowercase letters, digits, underscores and hyphens, outside control", q.Type))
	}
	if q.ID == "" {
		q.ID = identity.NewID()
	}
	if !model.ValidEventID(q.ID) {
		return model.Event{}, eventInput(errors.New("event ID must be 1-64 ASCII letters, digits, underscores or hyphens"))
	}
	var err error
	if q.Data, err = model.NormalizeEventData(q.Data); err != nil {
		return model.Event{}, eventInput(err)
	}
	var event model.Event
	if err := e.call(ctx, node, model.EventsEmit, q, &event); err != nil {
		if eventRefused(err) {
			return model.Event{}, err
		}
		return model.Event{}, eventError(err, "", fmt.Sprintf("event %s may have been stored. Read the node's recent events, and the tasks they started, before deciding to emit it again; an ID is only recognized while its event is retained, so its absence after that proves nothing", q.ID))
	}
	return event, nil
}

// Read returns one page of node's events.
func (e Events) Read(ctx context.Context, node string, q model.EventReadRequest) (model.EventReadResult, error) {
	if err := q.Validate(); err != nil {
		return model.EventReadResult{}, eventInput(err)
	}
	var result model.EventReadResult
	err := e.call(ctx, node, model.EventsRead, q, &result)
	return result, err
}

// Share lets other workers, or the fleet owner's web console, read matching
// events from node until it is removed.
func (e Events) Share(ctx context.Context, node string, share model.EventShare) (model.EventShare, error) {
	if share.ID == "" {
		share.ID = identity.NewID()
	}
	if strings.HasPrefix(share.ID, managedSharePrefix) {
		return model.EventShare{}, eventInput(fmt.Errorf("share IDs starting with %s belong to subscriptions; choose another ID", managedSharePrefix))
	}
	share.Readers = slices.Clone(share.Readers)
	for i, reader := range share.Readers {
		machine, err := e.machine(ctx, reader)
		if err != nil {
			return model.EventShare{}, err
		}
		share.Readers[i] = machine.ID
	}
	if err := share.Validate(); err != nil {
		return model.EventShare{}, eventInput(err)
	}
	return e.setShare(ctx, node, share)
}

func (e Events) setShare(ctx context.Context, node string, share model.EventShare) (model.EventShare, error) {
	if share.IfRevision == "" && strings.HasPrefix(share.ID, managedSharePrefix) {
		return model.EventShare{}, eventInput(errors.New("a subscription's share is only changed at a known revision"))
	}
	params, err := eventRuleParams(share)
	if err != nil {
		return model.EventShare{}, err
	}
	var stored model.EventShare
	if err := e.write(ctx, node, model.EventsShare, params, "share", &stored); err != nil {
		if eventRefused(err) {
			return model.EventShare{}, err
		}
		return model.EventShare{}, eventError(err, "", fmt.Sprintf("share %s may exist; list shares before retrying with the same ID", share.ID))
	}
	return stored, nil
}

func (e Events) Shares(ctx context.Context, node string) ([]model.EventShare, error) {
	return listEvents[model.EventShare](ctx, e, node, model.EventsShares, "shares", nil)
}

// EventRemoval reports whether the named record existed.
type EventRemoval struct {
	Removed bool `json:"removed"`
	// Note says that an earlier step of the removed record had not settled.
	Note string `json:"note,omitempty"`
}

// removal sends a removal. Only an explicit answer says whether the record
// existed: a reply without one does not establish that it is gone.
func (e Events) removal(ctx context.Context, node, method, id string, q interface{ Validate() error }) (EventRemoval, error) {
	if err := q.Validate(); err != nil {
		return EventRemoval{}, eventInput(err)
	}
	var reply struct {
		Removed *bool `json:"removed"`
	}
	if err := e.write(ctx, node, method, q, "removal", &reply); err != nil {
		if note := eventStepNote(id, err); note != "" {
			return EventRemoval{Removed: true, Note: note}, nil
		}
		return EventRemoval{}, err
	}
	if reply.Removed == nil {
		return EventRemoval{}, eventUnconfirmed("removal", errors.New("it does not say whether the record was removed"))
	}
	return EventRemoval{Removed: *reply.Removed}, nil
}

func (e Events) Unshare(ctx context.Context, node, id string) (EventRemoval, error) {
	return e.unshare(ctx, node, model.EventUnshareRequest{ID: id})
}

func (e Events) unshare(ctx context.Context, node string, q model.EventUnshareRequest) (EventRemoval, error) {
	return e.removal(ctx, node, model.EventsUnshare, q.ID, q)
}

// Subscriptions lists the standing rules on node, of every orchestrator.
func (e Events) Subscriptions(ctx context.Context, node string) ([]model.EventSubscriptionEntry, error) {
	return listEvents(ctx, e, node, model.EventsSubscriptions, "subscriptions", func(entry model.EventSubscriptionEntry) any { return entry.Match })
}

// EventPauseResult is the state after pausing or resuming a rule.
type EventPauseResult struct {
	ID       string `json:"id"`
	Disabled bool   `json:"disabled"`
	// Note says that an earlier step of the record had not settled.
	Note string `json:"note,omitempty"`
}

func (e Events) pause(ctx context.Context, node, method, id string, disabled bool) (EventPauseResult, error) {
	q := model.EventPauseRequest{ID: id, Disabled: &disabled}
	if err := q.Validate(); err != nil {
		return EventPauseResult{}, eventInput(err)
	}
	var result EventPauseResult
	err := e.call(ctx, node, method, q, &result)
	if note := eventStepNote(id, err); note != "" {
		return EventPauseResult{ID: id, Disabled: disabled, Note: note}, nil
	}
	return result, err
}

// Pause stops a subscription from acting on events, or resumes it.
func (e Events) Pause(ctx context.Context, node, id string, disabled bool) (EventPauseResult, error) {
	return e.pause(ctx, node, model.EventsPause, id, disabled)
}

// EventMonitorResult is a stored monitor.
type EventMonitorResult struct {
	model.EventMonitor
	// Note says that an earlier step of the monitor had not settled.
	Note string `json:"note,omitempty"`
}

// SetMonitor creates or replaces a periodic probe on node. An empty ID is
// generated. Owner and Created are ignored.
func (e Events) SetMonitor(ctx context.Context, node string, m model.EventMonitor) (EventMonitorResult, error) {
	if m.ID == "" {
		m.ID = identity.NewID()
	}
	if err := m.Validate(); err != nil {
		return EventMonitorResult{}, eventInput(err)
	}
	params, err := eventRuleParams(m)
	if err != nil {
		return EventMonitorResult{}, err
	}
	var stored model.EventMonitor
	if err := e.call(ctx, node, model.MonitorsSet, params, &stored); err != nil {
		if note := eventStepNote(m.ID, err); note != "" {
			stored, readErr := e.storedMonitor(ctx, node, m)
			if readErr == nil {
				return EventMonitorResult{EventMonitor: stored, Note: note}, nil
			}
			if eventReplyUnconfirmed(readErr) {
				err = readErr
			}
			return EventMonitorResult{}, eventError(err, "unknown", fmt.Sprintf("%s. Reading monitor %s back did not confirm it (%v); list the monitors before changing it again", note, m.ID, readErr))
		}
		if eventRefused(err) {
			return EventMonitorResult{}, err
		}
		return EventMonitorResult{}, eventError(err, "", fmt.Sprintf("monitor %s may exist; list monitors before retrying with the same ID", m.ID))
	}
	return EventMonitorResult{EventMonitor: stored}, nil
}

// storedMonitor reads m back after a node said that it is in effect.
func (e Events) storedMonitor(ctx context.Context, node string, m model.EventMonitor) (model.EventMonitor, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventShareTimeout)
	defer cancel()
	entries, err := e.Monitors(ctx, node)
	if err != nil {
		return model.EventMonitor{}, err
	}
	entry, err := selectEvent(entries, "monitors", m.ID, func(entry model.EventMonitorEntry) string { return entry.ID }, func(entry model.EventMonitorEntry) error { return entry.Validate() })
	if err != nil {
		return model.EventMonitor{}, err
	}
	form := func(m model.EventMonitor) []byte {
		m = m.Normalize()
		m.Owner, m.Created = "", time.Time{}
		return model.JSON(m)
	}
	if entry == nil || !bytes.Equal(form(entry.EventMonitor), form(m)) {
		return model.EventMonitor{}, errors.New("the node lists no such definition, so it was changed or removed since")
	}
	return entry.EventMonitor, nil
}

func (e Events) Monitors(ctx context.Context, node string) ([]model.EventMonitorEntry, error) {
	return listEvents[model.EventMonitorEntry](ctx, e, node, model.MonitorsList, "monitors", nil)
}

func (e Events) RemoveMonitor(ctx context.Context, node, id string) (EventRemoval, error) {
	return e.removal(ctx, node, model.MonitorsRemove, id, model.EventIDRequest{ID: id})
}

func (e Events) PauseMonitor(ctx context.Context, node, id string, disabled bool) (EventPauseResult, error) {
	return e.pause(ctx, node, model.MonitorsPause, id, disabled)
}
