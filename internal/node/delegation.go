package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sort"
	"sync/atomic"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/screen"
	"github.com/koltyakov/control/internal/transport"
	"github.com/koltyakov/control/internal/upload"
)

const delegationIdleTimeout = time.Hour
const maxDelegations = 4096

type delegationState struct {
	grant        model.Delegation
	ctx          context.Context
	cancel       context.CancelFunc
	lastActivity time.Time
	expiresAt    time.Time // Absolute limit for derived artifact access.
	activeTasks  int
	used         bool
	asked        bool // Whether a request named the grant, even if it was refused.
	// vault is the receiver-owned fleet vault principal and machine set.
	vault *fleetVaultBinding
	node  *Node // Set with the grant's admission.
}

// authorityEnded reports why a request may no longer change anything, by the
// same test of its grant that admits a request.
func authorityEnded(ctx context.Context) error {
	a, _ := ctx.Value(authorityContextKey{}).(authority)
	if a.grant == nil {
		return requestEnded(ctx)
	}
	a.grant.node.delegationMu.Lock()
	defer a.grant.node.delegationMu.Unlock()
	return a.grant.node.authorityEndedLocked(ctx, a.grant)
}

func requestEnded(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return model.OperationError(err, model.OutcomeNotAccepted)
	}
	return nil
}

// Caller holds delegationMu.
func (n *Node) authorityEndedLocked(ctx context.Context, s *delegationState) error {
	if err := requestEnded(ctx); err != nil {
		return err
	}
	if !n.delegationLiveLocked(s, time.Now()) {
		return &model.RPCError{Code: model.EventNotAuthorized, Outcome: model.OutcomeNotAccepted, Message: "delegation was revoked or expired"}
	}
	return nil
}

// delegationPublication is a step in progress whose effect outlives its grant.
type delegationPublication struct {
	owner string
	done  chan struct{}
}

// beginPublication admits one step whose effect outlives the request's grant.
// Steps of one grant exclude each other, and whether the request and the grant
// still have authority is decided after the wait, together with the admission. A
// revocation of the grant returns only after end. Other grants are not affected,
// however long the step takes.
func beginPublication(ctx context.Context) (end func(), err error) {
	a, _ := ctx.Value(authorityContextKey{}).(authority)
	if a.grant == nil {
		return func() {}, requestEnded(ctx)
	}
	n, id := a.grant.node, a.grant.grant.ID
	for {
		n.delegationMu.Lock()
		err := n.authorityEndedLocked(ctx, a.grant)
		other := n.publications[id]
		if err == nil && other == nil {
			p := &delegationPublication{owner: a.grant.grant.Owner, done: make(chan struct{})}
			n.publications[id] = p
			n.delegationMu.Unlock()
			return func() {
				n.delegationMu.Lock()
				delete(n.publications, id)
				n.delegationMu.Unlock()
				close(p.done)
			}, nil
		}
		n.delegationMu.Unlock()
		if err != nil {
			return nil, err
		}
		select {
		case <-other.done:
		case <-ctx.Done():
		}
	}
}

type authorityContextKey struct{}
type authority struct {
	owner string
	grant *delegationState
	// vault is a direct account client's checked principal. Delegated
	// authority uses grant.vault instead.
	vault *fleetVaultBinding
	// lifetime ends when a standing rule, such as an event subscription, is
	// removed. Tasks the rule started are then cancelled, as a revoked grant's
	// tasks are. It is nil for requests that have a caller.
	lifetime context.Context
	// accept decides for a standing rule whether a task may still be accepted,
	// directly before its record is stored. The rule then waits with every
	// change until settled is called.
	accept func() (settled func(), err error)
}

func (a authority) executionLifetime() context.Context {
	if a.grant != nil {
		return a.grant.ctx
	}
	return a.lifetime
}

// A grant or subscription can end before its AfterFunc callback gets to
// cancel the execution context. Check both at admission and completion.
func executionErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a, _ := ctx.Value(authorityContextKey{}).(authority)
	if lifetime := a.executionLifetime(); lifetime != nil {
		return lifetime.Err()
	}
	return nil
}

var errDelegationUsed = errors.New("delegated instruction has already been used; reconcile its effects before requesting new work")

func discoveryMethod(method string) bool {
	switch method {
	case "nodes.list", "nodes.select", "node.describe", "capabilities.list":
		return true
	}
	return false
}

func (n *Node) executionOwner(ctx context.Context, caller string) string {
	if a, ok := ctx.Value(authorityContextKey{}).(authority); ok {
		return a.owner
	}
	return n.Peer.Owner(caller)
}

// acceptAuthority runs before every streaming and JSON handler. Grants never
// bypass fleet membership and are not installed as ambient worker permissions.
func (n *Node) acceptAuthority(ctx context.Context, caller string, request model.Request) (_ context.Context, _ func(), err error) {
	defer func() {
		// Nothing runs before this returns. Only a used grant leaves a question,
		// since it says nothing about the request that used it.
		if err != nil && !errors.Is(err, errDelegationUsed) {
			err = n.refusedRequest(request.Method, request.Params, eventMethodRefusal(request.Method, model.EventNotAuthorized, err))
		}
	}()
	ctx = model.WithDelegations(ctx, request.Delegations)
	// Fleet vault decisions are shared only by checks within this admission.
	ctx = withFleetVaultMemo(ctx)
	if request.Delegation == "" {
		if request.Method == "artifacts.open" {
			var q struct {
				Grant string `json:"grant"`
				ID    string `json:"id"`
			}
			if json.Unmarshal(request.Params, &q) == nil && n.validGrant(q.Grant, caller, q.ID) {
				var g artifactGrant
				if n.decodeGrant(q.Grant, &g) && g.Access != "" {
					request.Delegation = g.Access
				}
			}
		}
	}
	if request.Delegation == "" {
		if discoveryMethod(request.Method) {
			if err := n.admitFleetVaultDiscovery(ctx, caller); err != nil {
				return ctx, nil, err
			}
			return ctx, func() {}, nil
		}
		peer, err := n.lookupCaller(ctx, caller)
		if err != nil {
			return ctx, nil, err
		}
		if request.Method == model.EventsRead && eventReader(caller, peer) {
			// The only non-discovery method admitted without execution authority
			// or a grant. No authority enters the context, so dispatch limits the
			// read to types shared with this worker. Shares answer for it under a
			// fleet lock as well. The read itself decides again.
			if _, err := n.sharedEventAccess(ctx, caller); err != nil {
				return ctx, nil, err
			}
			return ctx, func() {}, nil
		}
		if !peer.ExecutionAuthority {
			return ctx, nil, errors.New("peer execution requires an account-authenticated orchestrator or an instruction-bound delegation")
		}
		if n.Config.InstructionOnly && request.Method != "access.grant" && request.Method != "access.list" && request.Method != "access.revoke" {
			return ctx, nil, errors.New("system execution requires an exact instruction-bound delegation; upgrade the client or use peers.call")
		}
		// Every new request is checked live, including reads, cancellation
		// and revocation; already admitted tasks and streams continue.
		binding := &fleetVaultBinding{issuer: caller, unchecked: !n.fleetVaultEnforced()}
		if !binding.unchecked {
			machines, err := n.fleetVaultImplicated(ctx, request.Method, request.Params)
			if err != nil {
				return ctx, nil, fleetVaultUnavailable(err)
			}
			if err := n.admitFleetVault(ctx, binding, machines); err != nil {
				return ctx, nil, err
			}
		}
		ctx = context.WithValue(ctx, authorityContextKey{}, authority{owner: n.Peer.Owner(caller), vault: binding})
		return ctx, func() {}, nil
	}
	n.delegationMu.Lock()
	s := n.delegations[request.Delegation]
	if s != nil {
		s.asked = true
	}
	if s == nil || s.ctx.Err() != nil || s.grant.Subject != caller || !s.grant.Matches(request.Method, request.Params) || !n.delegationLiveLocked(s, time.Now()) {
		n.delegationMu.Unlock()
		return ctx, nil, errors.New("delegation is missing, expired, revoked, or does not authorize this instruction")
	}
	if a, ok := ctx.Value(authorityContextKey{}).(authority); ok && a.owner != s.grant.Owner {
		n.delegationMu.Unlock()
		return ctx, nil, errors.New("delegation belongs to another orchestrator")
	}
	checkInputs := request.Method == "tasks.start" && len(s.grant.InputsFrom) != 0
	checkVault := n.fleetVaultEnforced()
	if checkInputs || checkVault {
		// Validate signed output provenance and ask for the fleet vault
		// decision outside the grant lock, then recheck its lifetime before
		// admitting the instruction. The recheck uses the issuer's principal
		// recorded with this grant, never the calling worker's credentials.
		grant, binding := s.grant, s.vault
		n.delegationMu.Unlock()
		if checkInputs {
			var expected, actual model.TaskSpec
			_ = json.Unmarshal(grant.Params, &expected)
			_ = json.Unmarshal(request.Params, &actual)
			for i, input := range grant.InputsFrom {
				artifact := actual.Inputs[len(expected.Inputs)+i].Artifact
				peer, err := n.Peer.Lookup(ctx, input.Node)
				if checkVault && transport.RetryableDelivery(err) {
					// The gateway did not name the source, so it cannot decide
					// below either. That says nothing about the input.
					return ctx, nil, fleetVaultUnavailable(err)
				}
				var proof artifactGrant
				if err != nil || !decodeArtifactGrant(artifact.Grant, peer.PublicKey, &proof) || proof.TaskID != input.TaskID || proof.Output != input.Artifact || proof.Subject != n.Identity.ID || proof.Artifact != artifact.ID || proof.Expires <= time.Now().Unix() {
					return ctx, nil, errors.New("delegated input is not the authorized upstream task output")
				}
			}
		}
		if checkVault {
			if err := n.recheckFleetVault(ctx, binding); err != nil {
				return ctx, nil, err
			}
		}
		n.delegationMu.Lock()
		if s.ctx.Err() != nil || !n.delegationLiveLocked(s, time.Now()) {
			n.delegationMu.Unlock()
			return ctx, nil, errors.New("delegation was revoked or expired")
		}
	}
	if s.grant.Method != "tasks.start" && s.grant.Method != "artifacts.open" {
		if s.used {
			n.delegationMu.Unlock()
			return ctx, nil, errDelegationUsed
		}
		s.used = true
	}
	// Output grants are restricted to artifacts produced by this delegated task.
	if request.Method == "artifacts.grant" {
		var q struct {
			ID          string `json:"id"`
			OutputIndex *int   `json:"outputIndex"`
		}
		_ = json.Unmarshal(request.Params, &q)
		n.mu.Lock()
		task := n.tasks[s.grant.TaskID()]
		valid := false
		if task != nil && task.Owner == s.grant.Owner {
			for index, artifact := range task.Artifacts {
				if artifact.ID == q.ID && (q.OutputIndex == nil || *q.OutputIndex == index) {
					valid = true
				}
			}
		}
		n.mu.Unlock()
		if !valid {
			n.delegationMu.Unlock()
			return ctx, nil, errors.New("delegation does not authorize this artifact")
		}
	}
	s.lastActivity = time.Now()
	n.delegationMu.Unlock()
	ctx = context.WithValue(ctx, authorityContextKey{}, authority{owner: s.grant.Owner, grant: s})
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	if s.ctx.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }, nil
}

func (n *Node) delegationLiveLocked(s *delegationState, now time.Time) bool {
	if s.ctx.Err() != nil || (!s.expiresAt.IsZero() && !now.Before(s.expiresAt)) {
		n.removeDelegationLocked(s.grant.ID)
		return false
	}
	if s.activeTasks != 0 || now.Before(s.lastActivity.Add(delegationIdleTimeout)) {
		return true
	}
	n.removeDelegationLocked(s.grant.ID)
	return false
}

func (n *Node) expireDelegations(now time.Time) {
	n.delegationMu.Lock()
	defer n.delegationMu.Unlock()
	for _, s := range n.delegations {
		n.delegationLiveLocked(s, now)
	}
}

// runDelegations sweeps grants once a second while any exist, and otherwise
// sleeps until one is added.
func (n *Node) runDelegations(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		n.delegationMu.Lock()
		idle := len(n.delegations) == 0
		n.delegationMu.Unlock()
		if idle {
			select {
			case <-ctx.Done():
				return
			case <-n.delegationWake:
				ticker.Reset(time.Second)
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-n.delegationWake:
		case now := <-ticker.C:
			n.expireDelegations(now)
		}
	}
}

func (n *Node) delegationMethod(ctx context.Context, caller, method string, params json.RawMessage) (any, error) {
	a, ok := ctx.Value(authorityContextKey{}).(authority)
	if !ok || a.grant != nil || caller == n.Identity.ID {
		return nil, errors.New("only an account-authenticated orchestrator can manage delegations")
	}
	if method == "access.grant" {
		var q model.Delegation
		if err := json.Unmarshal(params, &q); err != nil {
			return nil, err
		}
		if q.Method == "" || q.Method == "workflow.run" || q.Method == "peers.call" || q.Method == model.ConnectionTestMethod || q.Method == "access.grant" || q.Method == "access.revoke" || q.Method == "access.list" || discoveryMethod(q.Method) {
			return nil, errors.New("delegate an execution instruction, not discovery, delegation management, or nested coordination")
		}
		if q.Method == model.CancelTaggedTasks {
			return nil, errors.New("tasks.cancelTagged cannot be delegated; task grants are bound to one task ID")
		}
		if err := n.authorize(ctx, caller, q.Method); err != nil {
			return nil, err
		}
		if q.Method == "tasks.start" {
			var spec model.TaskSpec
			if err := json.Unmarshal(q.Params, &spec); err != nil {
				return nil, err
			}
			if !safeID.MatchString(spec.ID) || spec.Capability == "workflow.run" || spec.Capability == "peers.call" {
				return nil, errors.New("delegated tasks require an explicit ID and cannot create further coordination")
			}
			if _, exists := n.providers[spec.Capability]; !exists {
				return nil, fmt.Errorf("unknown capability %q", spec.Capability)
			}
			if err := n.authorize(ctx, caller, spec.Capability); err != nil {
				return nil, err
			}
			for _, permission := range []string{"tasks.get", "tasks.cancel", "tasks.logs"} {
				if err := n.authorize(ctx, caller, permission); err != nil {
					return nil, err
				}
			}
			if len(q.DeliverTo) != 0 {
				if err := n.authorize(ctx, caller, "artifacts.grant"); err != nil {
					return nil, err
				}
			}
		} else if len(q.InputsFrom) != 0 || len(q.DeliverTo) != 0 {
			return nil, errors.New("input/output delegation is only supported for tasks")
		} else if q.Method == model.TaskCheckMethod {
			if err := n.authorizeTaskCheckGrant(ctx, caller, q.Params); err != nil {
				return nil, err
			}
		} else if q.Method == model.EventsSubscribe || q.Method == model.MonitorsSet {
			// The rule runs its capability later, so the grant confers it.
			capability, err := standingCapability(q.Method, q.Params)
			if err != nil {
				return nil, err
			}
			if err := n.authorize(ctx, caller, capability); err != nil {
				return nil, err
			}
		}
		if !json.Valid(q.Params) || len(q.InputsFrom) > 100 || len(q.DeliverTo) > 100 {
			return nil, errors.New("invalid delegation parameters or limits")
		}
		subject, err := n.Peer.Resolve(ctx, q.Subject)
		if err != nil {
			return nil, err
		}
		if q.Method == model.ShellOpenMethod && (!n.Config.ShellEnabled || !n.Config.InstructionOnly || subject.ID != caller) {
			return nil, errors.New("shell streams are not delegable to another worker or client")
		}
		if (subject.ClientOwner != "" || subject.ExecutionAuthority) && (!n.Config.InstructionOnly || subject.ID != caller) {
			return nil, errors.New("delegation subject must be a worker node")
		}
		// Every worker this grant lets the subject reach is checked together:
		// the destination, the subject, upstream sources and recipients.
		machines := []string{}
		if subject.ClientOwner == "" && !subject.ExecutionAuthority {
			machines = append(machines, subject.ID)
		}
		for _, input := range q.InputsFrom {
			if !filepath.IsLocal(input.Path) || !safeID.MatchString(input.TaskID) || input.Artifact < 0 {
				return nil, errors.New("delegated input paths must be workspace-relative")
			}
			peer, err := n.Peer.Lookup(ctx, input.Node)
			if err != nil || peer.ID != input.Node {
				return nil, errors.New("delegated inputs require same-fleet source identities")
			}
			machines = append(machines, peer.ID)
		}
		for i, target := range q.DeliverTo {
			peer, err := n.Peer.Lookup(ctx, target)
			if err != nil {
				return nil, err
			}
			q.DeliverTo[i] = peer.ID
			if peer.ClientOwner == "" && !peer.ExecutionAuthority {
				machines = append(machines, peer.ID)
			}
		}
		binding := &fleetVaultBinding{issuer: caller, unchecked: !n.fleetVaultEnforced()}
		if !binding.unchecked {
			implicated, err := n.fleetVaultImplicated(ctx, q.Method, q.Params)
			if err != nil {
				return nil, fleetVaultUnavailable(err)
			}
			if err := n.admitFleetVault(ctx, binding, append(machines, implicated...)); err != nil {
				return nil, err
			}
		}
		q.ID, q.Subject, q.Target, q.Owner = identity.NewID(), subject.ID, n.Identity.ID, a.owner
		q.Expires = time.Now().Add(delegationIdleTimeout).UTC()
		grantCtx, cancel := context.WithCancel(n.ctx)
		s := &delegationState{grant: q, ctx: grantCtx, cancel: cancel, lastActivity: time.Now(), vault: binding}
		if err := n.addDelegation(s); err != nil {
			return nil, err
		}
		return q, nil
	}
	if method == "access.list" {
		n.delegationMu.Lock()
		defer n.delegationMu.Unlock()
		grants := []model.Delegation{}
		for _, s := range n.delegations {
			if s.grant.Owner == a.owner && n.delegationLiveLocked(s, time.Now()) {
				q := s.grant
				q.Expires = s.lastActivity.Add(delegationIdleTimeout).UTC()
				if !s.expiresAt.IsZero() && s.expiresAt.Before(q.Expires) {
					q.Expires = s.expiresAt
				}
				grants = append(grants, q)
			}
		}
		sort.Slice(grants, func(i, j int) bool { return grants[i].ID < grants[j].ID })
		return grants, nil
	}
	var q struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(params, &q); err != nil {
		return nil, err
	}
	if err := n.revokeDelegation(ctx, a.owner, q.ID); err != nil {
		return nil, err
	}
	return map[string]bool{"revoked": true}, nil
}

// revokeDelegation ends a grant and waits for what it is publishing, also when it
// is repeated or the grant has expired meanwhile.
func (n *Node) revokeDelegation(ctx context.Context, owner, id string) error {
	n.delegationMu.Lock()
	s, publication := n.delegations[id], n.publications[id]
	if s != nil && s.grant.Owner != owner {
		n.delegationMu.Unlock()
		return errors.New("delegation belongs to another orchestrator")
	}
	n.removeDelegationLocked(id)
	n.delegationMu.Unlock()
	if publication == nil || publication.owner != owner {
		return nil
	}
	select {
	case <-publication.done:
		return nil
	case <-ctx.Done():
		return &model.RPCError{Code: "operation_failed", Outcome: "unknown", Cause: ctx.Err(),
			Message: "the delegation is revoked, but a change it made before is still being stored; repeat the request to wait for it"}
	}
}

// All instruction, task and artifact access records share these bounds. Scan the
// bounded table instead of maintaining a second owner index that could drift.
// Admission never evicts live authority, including accepted or uncertain tasks.
func (n *Node) addDelegation(s *delegationState) error {
	n.delegationMu.Lock()
	defer n.delegationMu.Unlock()
	owned := 0
	now := time.Now()
	for _, existing := range n.delegations {
		if n.delegationLiveLocked(existing, now) && existing.grant.Owner == s.grant.Owner {
			owned++
		}
	}
	limit := n.Config.MaxDelegationsPerOwner
	if limit == 0 {
		limit = 1024
	}
	if len(n.delegations) >= maxDelegations || owned >= limit {
		s.cancel()
		return errors.New("delegation limit reached for destination or owner")
	}
	if n.delegations[s.grant.ID] != nil {
		s.cancel()
		return errors.New("delegation ID already exists")
	}
	s.node = n
	n.delegations[s.grant.ID] = s
	select {
	case n.delegationWake <- struct{}{}:
	default:
	}
	return nil
}

// Caller holds delegationMu. Cancellation also withdraws derived artifact access.
func (n *Node) removeDelegationLocked(id string) {
	if s := n.delegations[id]; s != nil {
		s.cancel()
		delete(n.delegations, id)
	}
}

// Grant activity is driven by real stream IO, not discovery or keepalives.
type delegationConn struct {
	net.Conn
	node  *Node
	state *delegationState
	// touched is this stream's last renewal, in Unix nanoseconds. Renewing
	// at most once a second keeps the shared lock off the bulk IO path; the
	// idle timeout is an hour.
	touched atomic.Int64
}

func (c *delegationConn) touch(size int) {
	if size <= 0 {
		return
	}
	now := time.Now().UnixNano()
	if last := c.touched.Load(); last != 0 && now-last < int64(time.Second) || !c.touched.CompareAndSwap(last, now) {
		return
	}
	c.node.delegationMu.Lock()
	if c.state.ctx.Err() == nil {
		c.state.lastActivity = time.Now()
	}
	c.node.delegationMu.Unlock()
}
func (c *delegationConn) Read(b []byte) (int, error) {
	size, err := c.Conn.Read(b)
	c.touch(size)
	return size, err
}
func (c *delegationConn) Write(b []byte) (int, error) {
	size, err := c.Conn.Write(b)
	c.touch(size)
	return size, err
}
func (c *delegationConn) CloseWrite() error          { return transport.CloseWrite(c.Conn) }
func (c *delegationConn) Settle(ctx context.Context) { transport.Settle(ctx, c.Conn) }

func (n *Node) peerCall(ctx context.Context, args json.RawMessage, _ Execution) (any, error) {
	var q struct {
		Target string          `json:"target"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(args, &q); err != nil {
		return nil, err
	}
	if q.Target == "" || q.Method == "" {
		return nil, errors.New("target and method are required")
	}
	if q.Method == "artifacts.open" || q.Method == "tcp.open" || q.Method == "tcp.listen" || q.Method == "clipboard.open" || q.Method == "clipboard.paste" || q.Method == upload.OpenMethod || q.Method == screen.OpenMethod || q.Method == model.ShellOpenMethod {
		return nil, errors.New("peers.call supports JSON instructions, not raw streaming methods")
	}
	var result json.RawMessage
	receipt, err := n.callWithReceipt(ctx, q.Target, q.Method, q.Params, &result)
	if q.Method == "tasks.start" && receipt != nil {
		recordSubmission(ctx, receipt.TaskID, receipt.Status)
	}
	return result, err
}
