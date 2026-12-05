package node

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

const (
	eventPulls         = 4 // Concurrent pulls, at most one per source.
	eventPullPages     = 8
	eventPullPause     = time.Second // Between two rounds of eventPullPages.
	eventPullTimeout   = 15 * time.Second
	eventAcceptTimeout = 10 * time.Second

	eventRetryMin          = 5 * time.Second
	eventRetryMax          = 5 * time.Minute
	eventReconcileInterval = 5 * time.Minute

	// maxHintedSources bounds sources scheduled only because some subscription
	// follows every source. Named sources are bounded by the subscriptions.
	maxHintedSources = model.MaxEventSubscriptionSources

	// maxEventPageBytes bounds one answer of events.read, which a source keeps
	// for a single event as well.
	maxEventPageBytes = 1 << 20

	// eventClockTolerance allows for a source's clock being set back a little
	// after an event. It does not limit how far two machines' clocks differ.
	// The age of an event that is further ahead of its source's clock is unknown.
	eventClockTolerance = time.Minute

	// A standing rule uses what the gateway allowed for standingFresh without
	// asking again, and for standingGrace while the gateway does not answer.
	standingFresh = 10 * time.Second
	standingGrace = time.Hour
	// standingPatience is how long a pull waits for one rule's decision.
	standingPatience = time.Second
	// maxStandingPatience is how long it waits for all of them.
	maxStandingPatience = model.MaxEventSubscriptions * standingPatience
)

// standingRule is what the fleet lock has to allow when a subscription or monitor
// is about to act with no caller present.
type standingRule struct {
	owner     string
	principal *standingPrincipal
	version   uint64          // Of the definition.
	live      context.Context // Ends with the definition.
	expires   *time.Time      // Ends it as well.
	memory    *standingMemory
}

// context ends a request with the rule.
func (r standingRule) context(ctx context.Context) (context.Context, context.CancelFunc) {
	if r.expires == nil {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, *r.expires)
}

// standingMemory holds when the gateway last allowed one rule to act, by the other
// machines involved. The decision depends on nothing else, in particular on no
// event. It belongs to the rule's live record and is never stored. The zero value
// is ready.
type standingMemory struct {
	mu      sync.Mutex
	version uint64
	allowed map[string]standingAllowance
	denials uint64
	// late is a request that took too long for the pull that made it, and goes on
	// to refresh the memory. There is never more than one.
	late *standingRequest
}

// standingAllowance is when a decision was made, by two clocks. The monotonic one
// can stand still while the machine is suspended, and the other can be set.
type standingAllowance struct{ awake, wall time.Time }

func allowanceAt(now time.Time) standingAllowance {
	return standingAllowance{awake: now, wall: now.Round(0)}
}

// within reports whether a decision is younger than window.
func (a standingAllowance) within(window time.Duration, now time.Time) bool {
	awake, wall := now.Sub(a.awake), now.Round(0).Sub(a.wall)
	// The wall clock is behind only when it was set back since. A second allows
	// for its ordinary corrections, but never for a time before the decision.
	return awake < window && wall < window && wall >= max(0, awake-time.Second)
}

// standingUse is the allowance in a rule's memory that a rule acts on, and the
// window it is used in. There may be none while the gateway does not advertise
// checks.
type standingUse struct {
	node    *Node
	memory  *standingMemory
	version uint64
	key     string
	window  time.Duration
}

func (u standingUse) holds() bool {
	u.memory.mu.Lock()
	defer u.memory.mu.Unlock()
	allowance, ok := u.memory.allowed[u.key]
	return ok && u.memory.version == u.version && allowance.within(u.window, time.Now())
}

// stillAllowed reports whether a standing rule that was admitted may act now,
// after it had to wait for something else. It asks nobody. Checks can have become
// required since. A rule of the local API has a nil binding and needs none.
func (b *fleetVaultBinding) stillAllowed() bool {
	return b == nil || !b.used.node.fleetVaultEnforced() || b.used.holds()
}

// standingRequest asks the gateway for one rule and set of machines.
type standingRequest struct {
	key      string
	version  uint64
	denials  uint64
	started  time.Time
	cancel   context.CancelFunc
	recorded bool          // Protected by the memory's mu.
	done     chan struct{} // Closed after err is set.
	err      error
}

// standingAnswer is what one pull learned about a rule. It asks only once.
type standingAnswer struct {
	version uint64
	at      standingAllowance
	err     error
	waited  time.Duration // For this rule.
}

// standingPull bounds what one pull asks the gateway.
type standingPull struct {
	answers map[*standingMemory]standingAnswer
	// waited is how long this pull has waited for answers. Each rule gets its
	// share of that only once, also if its definition changes meanwhile.
	waited time.Duration
	// late tracks the requests that outlive the pull. They end with its context.
	late *sync.WaitGroup
}

// errAskAgain ends a rule's part in a pull whose answer does not hold any more.
var errAskAgain = errors.New("the fleet lock decision has to be renewed")

// beginLocked makes the memory that of a version. Versions only increase. Caller
// holds mu.
func (m *standingMemory) beginLocked(version uint64) bool {
	if version > m.version || m.allowed == nil {
		m.version, m.allowed = version, map[string]standingAllowance{}
	}
	return version == m.version
}

// record stores a decision, unless the definition it is about has ended, or
// another decision that was made since denied the rule.
func (m *standingMemory) record(r *standingRequest, rule standingRule) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.recorded = true
	if m.late == r {
		m.late = nil
	}
	now := time.Now()
	if rule.live.Err() != nil || rule.expires != nil && !now.Before(*rule.expires) || m.version != r.version {
		return
	}
	switch {
	case fleetVaultRefused(r.err):
		clear(m.allowed)
		m.denials++
	case r.err == nil && r.denials == m.denials:
		maps.DeleteFunc(m.allowed, func(_ string, a standingAllowance) bool { return !a.within(standingGrace, now) })
		if _, known := m.allowed[r.key]; !known && len(m.allowed) >= model.MaxEventSubscriptionSources {
			oldest := ""
			for other, at := range m.allowed {
				if oldest == "" || at.awake.Before(m.allowed[oldest].awake) {
					oldest = other
				}
			}
			delete(m.allowed, oldest)
		}
		m.allowed[r.key] = allowanceAt(now)
	}
}

// standingAdmission checks the fleet lock for a standing rule that is about to
// act. machines are the other workers involved. A rule created through the trusted
// local API has this node as its owner and no principal. It acts only on its own
// node, which the lock does not cover.
//
// A decision of the last standingFresh is used as it is. Otherwise the gateway is
// asked: once by a monitor for each probe, and once for each rule by a pull, which
// waits no longer than standingPatience. If there is no answer, a decision of the
// last standingGrace allows the rule. A denial applies at once and ends that, and
// so does the rejection of this node's own credential. An error that is not
// fleet_vault_denied is no decision.
//
// Only what the memory holds at the end allows a rule, and not the answer it came
// from: a denial about another source can have ended it since.
func (n *Node) standingAdmission(ctx context.Context, rule standingRule, pull *standingPull, machines ...string) (*fleetVaultBinding, error) {
	if rule.owner == n.Identity.ID && rule.principal == nil {
		return nil, nil
	}
	binding := &fleetVaultBinding{unchecked: rule.principal == nil}
	if rule.principal != nil {
		binding.keyID, binding.ownerID = rule.principal.KeyID, rule.principal.OwnerID
	}
	m, key := rule.memory, string(model.JSON(sortedSet(machines)))
	use := func(window time.Duration) bool {
		binding.used = standingUse{n, m, rule.version, key, window}
		return binding.used.holds()
	}
	// Without enforcement nothing is decided, and what the memory holds only
	// matters if that changes before the rule acts.
	if use(standingFresh) || !n.fleetVaultEnforced() {
		return binding, nil
	}
	var err error
	if pull == nil {
		err = n.askStanding(ctx, rule, key, machines, nil)
	} else if answer, asked := pull.answers[m]; !asked || answer.version != rule.version {
		asked := time.Now()
		err = n.askStanding(ctx, rule, key, machines, &standingPatienceLeft{pull.late, min(standingPatience-answer.waited, maxStandingPatience-pull.waited)})
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		waited := time.Since(asked)
		pull.waited += waited
		pull.answers[m] = standingAnswer{version: rule.version, at: allowanceAt(time.Now()), err: err, waited: answer.waited + waited}
	} else if err = answer.err; fleetVaultRefused(err) && !answer.at.within(standingFresh, time.Now()) {
		return nil, errAskAgain
	}
	if err == nil && !use(standingFresh) {
		return nil, errAskAgain
	}
	var rpc *model.RPCError
	if errors.As(err, &rpc) && rpc.Code == model.FleetVaultUnavailable {
		if errors.As(err, new(gatewayOutage)) && use(standingGrace) {
			return binding, nil
		}
		// The ordinary message is about requests of peers.
		err = &model.RPCError{Code: rpc.Code, Outcome: rpc.Outcome, Message: fmt.Sprintf("no fleet lock decision: %v", rpc.Cause), Cause: rpc.Cause}
	}
	return binding, err
}

// standingPatienceLeft is how long a pull still waits for a rule.
type standingPatienceLeft struct {
	late *sync.WaitGroup // For a request that goes on.
	left time.Duration
}

// askStanding asks the gateway and remembers its decision. A pull waits only as long
// as it still can and then gets an outage. The request goes on if the rule has no
// other one that does.
func (n *Node) askStanding(ctx context.Context, rule standingRule, key string, machines []string, pull *standingPatienceLeft) error {
	m := rule.memory
	m.mu.Lock()
	if !m.beginLocked(rule.version) {
		m.mu.Unlock()
		return errRuleEnded
	}
	r := m.late
	if r == nil || r.key != key || r.version != rule.version {
		r = &standingRequest{key: key, version: rule.version, denials: m.denials, started: time.Now(), done: make(chan struct{})}
		var asking context.Context
		asking, r.cancel = rule.context(ctx)
		ask := func() {
			defer r.cancel()
			defer context.AfterFunc(rule.live, r.cancel)()
			r.err = n.decideStanding(asking, rule.principal, machines)
			m.record(r, rule)
			close(r.done)
		}
		if pull == nil {
			m.mu.Unlock()
			ask()
			return r.err
		}
		pull.late.Go(ask)
	}
	m.mu.Unlock()
	// What an earlier pull has waited for this request counts.
	timer := time.NewTimer(max(0, min(pull.left, standingPatience-time.Since(r.started))))
	defer timer.Stop()
	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case r.recorded:
		return r.err
	case m.late == nil:
		m.late = r
	case m.late != r:
		r.cancel()
	}
	return fleetVaultUnavailable(gatewayOutage{errors.New("the gateway has not answered yet")})
}

// decideStanding returns the gateway's decision about a rule's principal.
func (n *Node) decideStanding(ctx context.Context, principal *standingPrincipal, machines []string) error {
	// Asking without a principal tells whether the fleet is locked at all.
	q, denied := model.FleetVaultCheck{MachineIDs: append([]string{n.Identity.ID}, machines...)}, standingDenied("the fleet is locked and this rule was last written without a proven access key; its owner must create it again", nil)
	if principal != nil {
		q.KeyID, q.OwnerID, denied = principal.KeyID, principal.OwnerID, fleetVaultDenied()
	}
	decision, err := n.decideFleetVault(ctx, q)
	switch {
	case errors.Is(err, transport.ErrGatewayCredential):
		return standingDenied(transport.ErrGatewayCredential.Error(), err)
	case err == nil && !decision.Allowed:
		return denied
	}
	return err
}

func standingDenied(message string, cause error) error {
	return &model.RPCError{Code: model.FleetVaultDenied, Outcome: model.OutcomeNotAccepted, Message: message, Cause: cause}
}

func fleetVaultRefused(err error) bool {
	var rpc *model.RPCError
	return errors.As(err, &rpc) && rpc.Code == model.FleetVaultDenied
}

// startStandingTask submits a task for a standing rule. Its authority names the
// rule's owner but carries no grant: work it starts cannot call this node or
// another one without an instruction-bound delegation, and it is cancelled when
// lifetime ends. Waiting ends with admission, and accept decides in the end.
// accepted is false when the same task already existed.
func (n *Node) startStandingTask(ctx context.Context, owner string, binding *fleetVaultBinding, admission, lifetime context.Context, accept func() (func(), error), spec model.TaskSpec) (task model.Task, accepted bool, err error) {
	if !n.acceptingWork() {
		return model.Task{}, false, errNotAcceptingWork
	}
	receipt := &submissionReceipt{}
	ctx = context.WithValue(ctx, submissionReceiptKey{}, receipt)
	ctx = context.WithValue(ctx, authorityContextKey{}, authority{owner: owner, vault: binding, lifetime: lifetime, accept: accept})
	ctx, cancel := context.WithTimeout(ctx, eventAcceptTimeout)
	defer cancel()
	defer context.AfterFunc(admission, cancel)()
	task, err = n.startTaskContext(ctx, owner, spec)
	if receipt.value != nil && receipt.value.Status == "existing" {
		// Only the retained record could not be read; the task is not repeated.
		return task, false, nil
	}
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		err = temporaryRefusal{err} // Nothing else refused it.
	}
	return task, err == nil, err
}

// waitReason explains to the owner of a rule why its event has no task yet. The
// refusals of tasks.start are addressed to its callers.
func waitReason(err error) string {
	var rpc *model.RPCError
	switch {
	case errors.As(err, &rpc):
	case errors.Is(err, errNodeLeased):
		return "this node is leased"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "this node did not accept a task in time"
	}
	return err.Error()
}

var errNotAcceptingWork error = temporaryRefusal{errors.New("this node is not accepting work")}

func (n *Node) acceptingWork() bool {
	paused, disabled := n.work.Admission()
	return !paused && !disabled
}

// refusesRules reports whether no standing rule can start a task now, for a
// reason that has nothing to do with the rule.
func (n *Node) refusesRules() bool {
	if !n.acceptingWork() {
		return true
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.leasePending || n.leasedLocked() || len(n.cancels)+len(n.accepting) >= maxUnfinishedTasks
}

func (n *Node) subscribeEvents(ctx context.Context, caller, owner string, sub model.EventSubscription) (model.EventSubscription, error) {
	if err := model.ValidateEventActionCapability(sub.Action.Capability); err != nil {
		return model.EventSubscription{}, err
	}
	if err := n.authorizeStanding(ctx, caller, sub.Action.Capability); err != nil {
		return model.EventSubscription{}, err
	}
	return n.eventSubs.set(ctx, owner, standingPrincipalFor(ctx), sub)
}

// pauseEvents returns the request. Permission to pause a subscription does not
// cover reading its definition.
func (n *Node) pauseEvents(ctx context.Context, owner string, q model.EventPauseRequest) (model.EventPauseRequest, error) {
	if *q.Disabled {
		_, err := n.eventSubs.pause(ctx, q.ID)
		return q, err
	}
	_, err := n.eventSubs.resume(ctx, owner, q.ID)
	return q, err
}

// eventEngine reads events from other nodes for this node's subscriptions and
// starts the authorized action for each. Reads are not work: they hold no
// admission and never delay maintenance. It owns no more than eventPulls
// goroutines and one for each subscription, which end before run returns.
//
// Failing to read is a matter of the source and delays every rule that reads it.
// Having to wait with an event is a matter of the rule: it stays behind with its
// own position and its own retries, and the others go on.
type eventEngine struct {
	node *Node
	subs *eventSubscriptions
	wake chan struct{}
	read func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) // Tests replace it.

	late sync.WaitGroup // Fleet lock requests that outlive their pull.

	mu      sync.Mutex
	pulling int
	sources map[string]*eventSource
	// confirms bounds the reads of sources that announce less than was read from
	// them.
	confirms map[string]eventConfirm
}

// eventConfirm is when a source may be read again to confirm whether its log was
// restored. It is forgotten eventRetryMax after that.
type eventConfirm struct {
	next  time.Time
	reads int
}

// eventSource is one source with a pull scheduled, running or backing off, or
// with rules that have to try again later. Nothing is kept for an idle source.
type eventSource struct {
	due     time.Time
	running bool
	again   bool // Hinted since the pull started, or while backing off.
	// forced makes the next pull try again what failed or had to wait, at once: it
	// was triggered by a change that may have cured that.
	forced bool
	// failures counts consecutive failed pulls since failing.
	failures int
	failing  time.Time
	// restarted is the log to catch up with after a source's log started over.
	restarted eventLogState
	// held is set while rules only wait for this node to accept tasks again. There
	// is nothing to read until then, unless the source has news.
	held bool
	// confirm is when the next pull is due at the latest because of a low hint.
	confirm time.Time
	// dormant ends the retries of a source that no subscription names, unless
	// it is hinted again before its backoff is over.
	dormant bool
}

func newEventEngine(n *Node) *eventEngine {
	e := &eventEngine{node: n, subs: n.eventSubs, wake: make(chan struct{}, 1), sources: map[string]*eventSource{}, confirms: map[string]eventConfirm{}}
	e.read, e.subs.follow = e.readSource, e.enabled
	return e
}

func (e *eventEngine) run(ctx context.Context, connected <-chan struct{}) {
	var pulls sync.WaitGroup
	defer e.late.Wait()
	defer pulls.Wait()
	reconcile := time.NewTimer(eventReconcileDelay())
	defer reconcile.Stop()
	next := time.NewTimer(0)
	defer next.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-next.C:
		case <-connected:
			// Hints sent in either direction while disconnected are lost.
			if epoch, head := e.node.eventPosition(); head > 0 {
				e.node.announceEvents(model.EventHint{Epoch: epoch, Seq: head})
			}
			e.node.consolePositions.signal()
			e.reconcile(true)
		case <-reconcile.C:
			e.reconcile(false)
			reconcile.Reset(eventReconcileDelay())
		}
		next.Reset(e.start(ctx, &pulls))
	}
}

// eventReconcileDelay spreads the reads of a fleet that started together.
func eventReconcileDelay() time.Duration {
	return eventReconcileInterval*9/10 + rand.N(eventReconcileInterval/5)
}

// reconcile reads every named source. Other sources are read only on a hint, or
// when a rule waits with their events.
func (e *eventEngine) reconcile(force bool) {
	e.subs.expireWaiting()
	named := e.subs.named()
	for _, source := range named {
		e.schedule(source, true, force)
	}
	if !force {
		return
	}
	for _, source := range e.subs.waitingFor("") {
		if _, ok := slices.BinarySearch(named, source); !ok {
			e.schedule(source, false, true)
		}
	}
}

// enabled reads a subscription's source after it was created or resumed. One for
// every source goes on with those it has unfinished events of.
func (e *eventEngine) enabled(sub model.EventSubscription) {
	switch {
	case sub.Disabled:
	case sub.Source != model.EventSourceAny:
		e.schedule(sub.Source, true, true)
	default:
		for _, source := range e.subs.waitingFor(sub.ID) {
			e.schedule(source, false, true)
		}
	}
}

// hint records that source may have events a subscription has not seen.
func (e *eventEngine) hint(source string, hint model.EventHint) {
	wanted, named, behind := e.subs.wants(source, hint)
	if wanted {
		e.schedule(source, named, false)
	} else if behind {
		e.confirm(source)
	}
}

// confirm reads a source once that announced less than a rule for every source has
// read from it. Hints can be late, but the log can also have been replaced by an
// older copy, and no timer reads such a source. Only its answer moves a position. A
// source that goes on announcing too little is read ever more rarely.
func (e *eventEngine) confirm(source string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	s, c := e.sources[source], e.confirms[source]
	switch {
	case s != nil && !s.confirm.IsZero():
		return // It will be.
	case s != nil && !s.running && s.failures != 0:
		s.again = true // As in schedule: it waits out its backoff.
		return
	case s == nil && e.forgetObsolete() >= maxHintedSources:
		return
	}
	if now.Sub(c.next) > eventRetryMax {
		c = eventConfirm{}
	}
	at := now
	if c.next.After(now) {
		at = c.next
	}
	c.reads++
	c.next = at.Add(eventRetryDelay(c.reads, nil))
	if _, known := e.confirms[source]; !known && len(e.confirms) >= maxHintedSources {
		maps.DeleteFunc(e.confirms, func(_ string, c eventConfirm) bool { return now.Sub(c.next) > eventRetryMax })
		if len(e.confirms) >= maxHintedSources {
			return
		}
	}
	e.confirms[source] = c
	if s == nil {
		s = &eventSource{due: at}
		e.sources[source] = s
	}
	// A pull that runs now can have read the source before its log was replaced.
	s.confirm = at
	if !s.running && s.due.After(at) {
		s.due = at
	}
	e.signal()
}

// schedule requests a pull. Requests merge with a pull that has not started. A
// source that is failing waits out its backoff unless force is set.
func (e *eventEngine) schedule(source string, named, force bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.sources[source]
	if s == nil {
		if others := e.forgetObsolete(); !named && others >= maxHintedSources {
			slog.Debug("event hint dropped; too many sources are scheduled", "source", source)
			return
		}
		s = &eventSource{due: time.Now()}
		e.sources[source] = s
	}
	s.dormant, s.forced, s.held = s.dormant && !force, s.forced || force, false
	switch {
	case s.running:
		s.again = true
	case s.failures != 0 && !force:
		s.again = true
	case s.due.After(time.Now()):
		s.due = time.Now()
	}
	e.signal()
}

// forgetObsolete drops sources that no live subscription reads any more. A source
// that a subscription used to name can still be wanted by one for every source,
// and then counts like a hinted one: those that have to wait longest are dropped
// beyond maxHintedSources. It returns how many of them are left. Caller holds mu.
func (e *eventEngine) forgetObsolete() int {
	wanted := e.subs.reading()
	var idle []string
	others := 0
	for source, s := range e.sources {
		used, named := wanted(source)
		switch {
		case !used && !s.running:
			delete(e.sources, source)
		case !named:
			others++
			if !s.running {
				idle = append(idle, source)
			}
		}
	}
	if excess := min(others-maxHintedSources, len(idle)); excess > 0 {
		slices.SortFunc(idle, func(a, b string) int {
			return cmp.Or(e.sources[b].due.Compare(e.sources[a].due), cmp.Compare(a, b))
		})
		for _, source := range idle[:excess] {
			delete(e.sources, source)
		}
		others -= excess
	}
	return others
}

func (e *eventEngine) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// start launches due pulls, longest waiting first, and returns when to look
// again. Without admission there is nothing to read events for: they would be
// left where they are.
func (e *eventEngine) start(ctx context.Context, pulls *sync.WaitGroup) time.Duration {
	accepting, refused := e.node.acceptingWork(), e.node.refusesRules()
	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.forgetObsolete()
	var due []string
	wait := eventReconcileInterval
	for source, s := range e.sources {
		switch {
		case s.running:
		case s.due.After(now):
			wait = min(wait, s.due.Sub(now))
		case s.dormant && !s.again:
			delete(e.sources, source)
		case s.held && refused:
			s.due = now.Add(eventRetryMin)
			wait = min(wait, eventRetryMin)
		default:
			due = append(due, source)
		}
	}
	if len(due) != 0 && !accepting {
		return min(wait, eventRetryMin)
	}
	slices.SortFunc(due, func(a, b string) int { return e.sources[a].due.Compare(e.sources[b].due) })
	for _, source := range due {
		if e.pulling == eventPulls {
			break // A finishing pull signals.
		}
		s := e.sources[source]
		restarted, forced := s.restarted, s.forced
		s.running, s.again, s.forced, s.dormant, s.confirm = true, false, false, false, time.Time{}
		e.pulling++
		pulls.Go(func() {
			result, err := e.pull(ctx, source, restarted, forced)
			e.finish(ctx, source, result, err)
		})
	}
	return wait
}

func (e *eventEngine) finish(ctx context.Context, source string, result eventPull, err error) {
	if err != nil && ctx.Err() == nil {
		slog.Debug("read events", "source", source, "error", err)
	}
	named, maxAge := e.subs.interest(source)
	retry, held := e.subs.retry(source)
	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pulling--
	e.signal()
	s := e.sources[source]
	s.running = false
	if err == nil {
		// Only having caught up ends a series of failures.
		switch s.restarted = result.restarted; {
		case result.more:
			s.due = now.Add(eventPullPause)
		case s.again:
			s.due, s.failures, s.restarted = now, 0, eventLogState{}
		case !retry.IsZero() && (s.confirm.IsZero() || retry.Before(s.confirm)):
			// Until then a hint reads for the other rules at once.
			s.due, s.held, s.failures, s.restarted = retry, held, 0, eventLogState{}
		case !s.confirm.IsZero():
			s.due, s.failures, s.restarted = s.confirm, 0, eventLogState{}
		default:
			delete(e.sources, source)
		}
		return
	}
	if errors.Is(err, errNotAcceptingWork) {
		// Nothing failed. start looks whether that has ended.
		s.restarted, s.due = result.restarted, now.Add(eventRetryMin)
		return
	}
	// A log that started over has to be caught up with before it may do so again,
	// also across a failure. Refusing that is paid for with a longer backoff, and
	// then allows one more, so that a source can recover.
	s.restarted = result.restarted
	if errors.Is(err, errEventLogRestarted) {
		s.restarted = eventLogState{}
	}
	if s.failures == 0 {
		s.failing = now
	}
	s.failures++
	if s.forced {
		s.due = now
		return
	}
	s.due = now.Add(eventRetryDelay(s.failures, err))
	s.dormant = !named && (eventsWithheld(err) || now.Sub(s.failing) > maxAge)
}

func eventsNotShared(err error) bool {
	var rpc *model.RPCError
	return errors.As(err, &rpc) && rpc.Code == model.EventsNotShared
}

// eventsWithheld reports that a source lets this node read nothing. Under a fleet
// lock it does not say whether anything is shared.
func eventsWithheld(err error) bool {
	var rpc *model.RPCError
	return eventsNotShared(err) || errors.As(err, &rpc) && rpc.Code == model.FleetVaultDenied
}

func eventRetryDelay(failures int, err error) time.Duration {
	if eventsWithheld(err) {
		return eventRetryMax
	}
	return min(eventRetryMax, eventRetryMin<<min(failures-1, 8))
}

// readSource asks another node for events as this worker, which the source
// admits only through a share. A node reads its own log directly: only owners
// with execution authority here create subscriptions.
func (e *eventEngine) readSource(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
	ctx, cancel := context.WithTimeout(ctx, eventPullTimeout)
	defer cancel()
	n := e.node
	if source == n.Identity.ID {
		return n.events.read(ctx, q, func() (eventAccess, error) { return eventAccess{types: []string{"*"}}, nil })
	}
	conn, data, err := n.open(ctx, source, model.EventsRead, q)
	if err != nil {
		return model.EventReadResult{}, err
	}
	_ = conn.Close()
	return decodeEventPage(data, q.Limit)
}

// decodeEventPage decodes an answer from another machine. Both the answer and
// the number of events are bounded before anything is built from them.
func decodeEventPage(data []byte, limit int) (model.EventReadResult, error) {
	var result model.EventReadResult
	if len(data) > maxEventPageBytes {
		return result, fmt.Errorf("source returned an invalid event page: %d bytes exceed %d", len(data), maxEventPageBytes)
	}
	var page struct {
		Events json.RawMessage `json:"events"`
		model.EventReadResult
	}
	if err := json.Unmarshal(data, &page); err != nil {
		return result, fmt.Errorf("source returned an invalid event page: %w", err)
	}
	result = page.EventReadResult
	events := json.NewDecoder(bytes.NewReader(page.Events))
	if token, err := events.Token(); err != nil || token != json.Delim('[') {
		return result, errors.New("source returned an invalid event page: events must be an array")
	}
	for events.More() {
		if len(result.Events) == limit {
			return result, fmt.Errorf("source returned an invalid event page: more than %d events", limit)
		}
		var event model.Event
		if err := events.Decode(&event); err != nil {
			return result, fmt.Errorf("source returned an invalid event page: %w", err)
		}
		result.Events = append(result.Events, event)
	}
	return result, nil
}

// sourceName is the fleet name of a source as far as it is known. It is only for
// display, so nothing waits for the gateway to tell it.
func (e *eventEngine) sourceName(source string) string {
	name := e.node.Peer.KnownName(source)
	if name == "" && source == e.node.Identity.ID {
		name = e.node.Config.Name
	}
	return printable(name, maxSourceNameBytes)
}

// eventPull is how a pull ended without an error.
type eventPull struct {
	more bool // It stopped with events remaining.
	// restarted is set when the source's log started over since this node caught
	// up.
	restarted eventLogState
}

// eventLogState is a source's log and the newest event it was seen to have.
type eventLogState struct {
	epoch string
	head  uint64
	// restored holds the rules that began again because the log was an older copy.
	// That happens to each once.
	restored []*eventSubscription
}

var errEventLogRestarted = errors.New("source restarted its event log again before its events were read")

// pullProgress is what one pull has done so far.
type pullProgress struct {
	forced bool
	pages  int
	ends   []string // Positions at which nothing was left to read.
	lock   standingPull
}

// pull reads source until nothing is left for the rules that do not have to wait,
// or it had its share of pages. An error means the source has to be read again
// from the same positions later.
//
// A log can start over when its file was lost or restored. That moves the
// position back, which a source could repeat to be read forever. So it may
// happen once until this node has caught up; after that the source backs off.
// Rules at several positions find out about the same restart one by one.
func (e *eventEngine) pull(ctx context.Context, source string, restarted eventLogState, forced bool) (result eventPull, err error) {
	progress := &pullProgress{forced: forced, lock: standingPull{answers: map[*standingMemory]standingAnswer{}, late: &e.late}}
	defer func() {
		e.subs.release(source)
		if ctx.Err() == nil && (err != nil || progress.pages != 0) {
			e.subs.pulled(source, err)
		}
	}()
	result.restarted = restarted
	for {
		// Without this, retries would go on to start tasks whose accounting exists only
		// in memory. A pull of another source that has a page by then stops in it.
		if err := e.subs.flush(ctx); err != nil {
			return result, err
		}
		page := e.subs.page(source, progress, e.node.refusesRules())
		if len(page.readers) == 0 {
			return eventPull{}, nil
		}
		if progress.pages == eventPullPages {
			result.more = true
			return result, nil
		}
		progress.pages++
		answer, err := e.read(ctx, source, page.request)
		if err != nil {
			return result, err
		}
		page.received, page.sourceNow = e.subs.now().Round(0), answer.Now
		end, again, err := checkEventPage(source, page.request, answer)
		if err != nil {
			return result, fmt.Errorf("source returned an invalid event page: %w", err)
		}
		restored := e.subs.restored(page, answer)
		again = again || len(restored) != 0
		log := result.restarted
		if again && log.epoch != "" && (end.Epoch != log.epoch || answer.Head < log.head || slices.ContainsFunc(restored, func(rec *eventSubscription) bool { return slices.Contains(log.restored, rec) })) {
			return result, errEventLogRestarted
		}
		if again || end.Epoch == log.epoch {
			log = eventLogState{end.Epoch, max(answer.Head, log.head), slices.Concat(log.restored, restored)}
		}
		if !e.subs.begin(page, answer, end) {
			continue // The request no longer covers every definition.
		}
		if err := e.process(ctx, page, answer, end); err != nil {
			return result, err // A restart that was not followed is seen again.
		}
		result.restarted = log
		if !answer.HasMore {
			progress.ends = append(progress.ends, end.String())
		}
	}
}

// checkEventPage validates what another machine returned before any of it is
// used. It reports whether the source's log started over since the request's
// position. Every page
//   - ends in the log it names, at the newest event, or before it with more to
//     come and at least one event;
//   - lies after the request's position, unless the source says with truncated
//     that the log has another epoch or is shorter than that;
//   - holds events of this source in order.
//
// Event times are not checked. A machine whose clock was wrong keeps such events
// for days, and the ones after them must not wait for that.
func checkEventPage(source string, q model.EventReadRequest, result model.EventReadResult) (end model.EventCursor, restarted bool, err error) {
	if end, err = model.ParseEventCursor(result.Cursor); err != nil {
		return end, false, err
	}
	if end.Epoch != result.Epoch || len(result.Events) > model.DefaultEventReadLimit ||
		result.HasMore && (len(result.Events) == 0 || end.Seq >= result.Head) || !result.HasMore && end.Seq != result.Head {
		return end, false, errors.New("inconsistent position")
	}
	var last uint64
	if start, err := model.ParseEventCursor(q.Cursor); err == nil {
		if restarted = start.Epoch != end.Epoch || start.Seq > result.Head; !restarted {
			last = start.Seq
		} else if !result.Truncated {
			return end, restarted, errors.New("log started over without saying so")
		}
	}
	if end.Seq < last {
		return end, restarted, errors.New("position moved backwards")
	}
	for _, event := range result.Events {
		if err := event.Validate(); err != nil {
			return end, restarted, err
		}
		if event.Source != source || event.Seq <= last || event.Seq > end.Seq {
			return end, restarted, errors.New("unexpected event source or sequence number")
		}
		last = event.Seq
	}
	return end, restarted, nil
}

// process gives every event of a page an outcome for every reader, and then
// moves their cursors. A reader whose event has to wait stays behind with its
// cursor, does not repeat what it already decided, and holds up no other.
func (e *eventEngine) process(ctx context.Context, page *eventPage, result model.EventReadResult, end model.EventCursor) error {
	if len(result.Events) != 0 && e.subs.unnamed(page) {
		// Tasks contain the source's name. Store it before the first one, so
		// that the same event always produces the same task.
		if err := e.subs.name(ctx, page, e.sourceName(page.source)); err != nil {
			return err
		}
	}
	for _, event := range result.Events {
		for _, rec := range page.readers {
			if err := e.decide(ctx, page, rec, occurrenceOf(end.Epoch, event), event); err != nil {
				return err
			}
		}
	}
	if !e.node.acceptingWork() {
		// Reserved or disabled since the read began. No position moves.
		return cmp.Or(e.subs.commit(ctx, page, model.EventCursor{}, ""), errNotAcceptingWork)
	}
	return e.subs.commit(ctx, page, end, e.sourceName(page.source))
}

// decide gives one event its outcome for one subscription, or notes why it has to
// wait for one. It returns an error only when the node is stopping.
func (e *eventEngine) decide(ctx context.Context, page *eventPage, rec *eventSubscription, o eventOccurrence, event model.Event) error {
	for {
		due := e.subs.consider(page, rec, o, event)
		if due == nil {
			return nil
		}
		binding, err := e.node.standingAdmission(ctx, standingRule{due.Owner, due.Principal, due.version, due.admission, due.Expires, &rec.lock}, &page.progress.lock, page.source)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil && due.admission.Err() != nil:
			page.stopped[rec] = true // As in submit.
			return nil
		case fleetVaultRefused(err):
			e.subs.decided(page, rec, o, eventDenied, err)
			return nil
		case err != nil:
			e.subs.postpone(page, rec, o, false, err)
			return nil
		}
		if done, err := e.fire(ctx, page, rec, o, event, due.version, binding); done || err != nil {
			return err
		}
	}
}

// fire waits for the rule's turn and starts the action, if the event is still due
// then. Nobody is asked while the turn lasts: other sources of the rule wait for it.
// If what was allowed does not hold any more it returns false, to be asked again
// without the turn. A pull asks only once.
func (e *eventEngine) fire(ctx context.Context, page *eventPage, rec *eventSubscription, o eventOccurrence, event model.Event, version uint64, binding *fleetVaultBinding) (done bool, err error) {
	select {
	case rec.firing <- struct{}{}:
		defer func() { <-rec.firing }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	due := e.subs.consider(page, rec, o, event)
	if due == nil {
		return true, nil
	}
	if due.version != version || !binding.stillAllowed() {
		return false, nil
	}
	return true, e.submit(ctx, page, rec, o, event, due, binding)
}

// submit starts the action for an event that is due. Caller holds firing.
func (e *eventEngine) submit(ctx context.Context, page *eventPage, rec *eventSubscription, o eventOccurrence, event model.Event, due *dueEvent, binding *fleetVaultBinding) error {
	spec, err := eventTaskSpec(due.EventSubscription, due.sourceName, o.Epoch, event)
	var task model.Task
	accepted := false
	if err == nil {
		task, accepted, err = e.node.startStandingTask(ctx, due.Owner, binding, due.admission, rec.lifetime, e.subs.accept(rec, due.version, due.expires, binding), spec)
	}
	if errors.Is(err, errRuleEnded) || err != nil && due.admission.Err() != nil {
		// Replaced, paused, removed or expired. The event has no outcome for what
		// the subscription is now, and this page was not read for that.
		page.stopped[rec] = true
		return nil
	}
	if errors.Is(err, errEventTooOld) {
		e.subs.decided(page, rec, o, eventExpired, nil)
		return nil
	}
	if node := errors.As(err, new(temporaryRefusal)); node || errors.Is(err, errAskAgain) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.subs.postpone(page, rec, o, node, err)
		return nil
	}
	if err != nil {
		e.subs.decided(page, rec, o, eventFailed, err)
		return nil
	}
	e.subs.acted(page, rec, o, due.Revision, spec.ID, task.Created, accepted)
	return nil
}

func eventError(o eventOccurrence, err error) string {
	return printable(fmt.Sprintf("event %s (sequence %d): %v", o.ID, o.Seq, err), maxEventErrorBytes)
}

// eventPage is one read and the subscriptions it is for.
type eventPage struct {
	source   string
	request  model.EventReadRequest
	readers  []*eventSubscription
	versions map[*eventSubscription]uint64 // The definitions the request is for.
	stopped  map[*eventSubscription]bool   // Changed, ended or had to wait within the page.
	revision uint64
	progress *pullProgress
	waited   bool // A reader has to wait with another event than before.
	// received and sourceNow are one moment by this node's clock and the
	// source's.
	received, sourceNow time.Time
}

// occurred returns when an event happened by this node's clock, or false when
// that cannot be told because the source's clock was set back since. The two
// clocks can differ by any amount, so only the event's age is taken from the
// source. Without the source's clock its event times have to do.
func (p *eventPage) occurred(event model.Event) (time.Time, bool) {
	if p.sourceNow.IsZero() || !model.ValidEventTime(p.sourceNow) {
		return event.Time, true
	}
	age := p.sourceNow.Sub(event.Time)
	return p.received.Add(-max(0, age)), age >= -eventClockTolerance
}

// tooOld reports whether a rule does nothing about an event that happened at a time
// by the source's clock, and returns that time by this node's.
func (p *eventPage) tooOld(rec *eventSubscription, happened, now time.Time) (time.Time, bool) {
	occurred, known := p.occurred(model.Event{Time: happened})
	return occurred, !known || occurred.Before(rec.Created) || now.Sub(occurred) > time.Duration(rec.MaxAgeSeconds)*time.Second
}

// dueEvent is a decision to run a subscription's action for one event.
type dueEvent struct {
	storedEventSubscription
	version    uint64
	admission  context.Context // Ends when this definition no longer applies.
	expires    time.Time       // When the event is too old, by this node's clock.
	sourceName string
}

// reading returns a test for the sources that live subscriptions read, and
// whether one names it.
func (s *eventSubscriptions) reading() func(source string) (used, named bool) {
	sources := s.named()
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	others := false
	for _, rec := range s.records {
		others = others || rec.Source == model.EventSourceAny && !rec.Disabled && !rec.Expired(now)
	}
	return func(source string) (bool, bool) {
		_, named := slices.BinarySearch(sources, source)
		return named || others && source != s.self, named
	}
}

// named lists the sources that live subscriptions name.
func (s *eventSubscriptions) named() []string {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var sources []string
	for _, rec := range s.records {
		if rec.Source != model.EventSourceAny && s.covers(rec, rec.Source, now) {
			sources = append(sources, rec.Source)
		}
	}
	return sortedSet(sources)
}

// wants reports whether a hint may announce an event that a live subscription
// has not read, and whether one names source. behind is set if it announces less
// than one for every source has read.
func (s *eventSubscriptions) wants(source string, hint model.EventHint) (wanted, named, behind bool) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		if !s.covers(rec, source, now) || !rec.state.admits(source, rec.reading) {
			continue
		}
		if cursor := rec.state.Sources[source].cursor(); cursor.Reached(hint.Epoch, hint.Seq) {
			behind = behind || rec.Source == model.EventSourceAny && cursor.Seq > hint.Seq
			continue
		}
		if len(hint.Types) == 0 || slices.ContainsFunc(hint.Types, func(typ string) bool { return model.EventPatternsMatch(rec.Types, typ) }) {
			wanted, named = true, named || rec.Source == source
		}
	}
	return wanted, named, behind
}

// interest reports whether a live subscription names source, and how long its
// events matter to any.
func (s *eventSubscriptions) interest(source string) (named bool, maxAge time.Duration) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		if s.covers(rec, source, now) {
			named = named || rec.Source == source
			maxAge = max(maxAge, time.Duration(rec.MaxAgeSeconds)*time.Second)
		}
	}
	return named, maxAge
}

// page prepares the next read of source for the live subscriptions that do not
// have to wait, or has no readers when nothing is left for them.
//
// Rules can be at different positions: one that had to wait, was paused or is new
// is behind. A read begins at one of these positions, and every rule that is
// there or further takes part, skipping what it has already read. Reads that
// begin at the newest position take turns with those for the rules that were
// served longest ago, so that neither holds up the other. Positions of another
// epoch, and rules without a position, cannot be compared and have their own.
func (s *eventSubscriptions) page(source string, progress *pullProgress, refused bool) *eventPage {
	now, clock := s.now(), time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	page := &eventPage{source: source, progress: progress, versions: map[*eventSubscription]uint64{}, stopped: map[*eventSubscription]bool{}, revision: s.revision}
	var ready []*eventSubscription
	for _, rec := range s.records {
		if s.covers(rec, source, now) && rec.state.Sources[source].ready(rec.Revision, progress, clock, refused) && rec.state.admits(source, rec.reading) {
			ready = append(ready, rec)
		}
	}
	// Decide overlapping subscriptions in a stable order.
	slices.SortFunc(ready, func(a, b *eventSubscription) int { return cmp.Compare(a.ID, b.ID) })
	at := func(rec *eventSubscription) model.EventCursor { return rec.state.Sources[source].cursor() }
	used := func(rec *eventSubscription) time.Time { return rec.state.Sources[source].Used }
	var first, latest *eventSubscription // Where to begin.
	for _, rec := range ready {
		if slices.Contains(progress.ends, rec.state.Sources[source].Cursor) {
			continue
		}
		if latest == nil || cmp.Or(used(rec).Compare(used(latest)), cmp.Compare(at(rec).Seq, at(latest).Seq)) > 0 {
			latest = rec
		}
		if first == nil || cmp.Or(used(rec).Compare(used(first)), cmp.Compare(at(rec).Seq, at(first).Seq)) < 0 {
			first = rec
		}
	}
	if first == nil {
		return page
	}
	if progress.pages%2 == 0 {
		first = latest
		for _, rec := range ready {
			if at(rec).Epoch == at(first).Epoch && at(rec).Seq > at(first).Seq && !slices.Contains(progress.ends, at(rec).String()) {
				first = rec
			}
		}
	}
	start := at(first)
	for _, rec := range ready {
		if at(rec).Epoch != start.Epoch || at(rec).Seq < start.Seq {
			continue
		}
		page.readers = append(page.readers, rec)
		page.versions[rec] = rec.version
		rec.reading[source] = true
		page.request.Types = append(page.request.Types, rec.Types...)
		page.request.MaxAgeSeconds = max(page.request.MaxAgeSeconds, rec.MaxAgeSeconds)
	}
	if start.Epoch != "" {
		page.request.Cursor = start.String()
	}
	page.request.Limit = model.DefaultEventReadLimit
	page.request.Types = sortedSet(page.request.Types)
	if slices.Contains(page.request.Types, "*") || len(page.request.Types) > model.MaxEventReadTypes {
		page.request.Types = nil // Everything shared; Selects still decides.
	}
	return page
}

// ready reports whether a definition can take part in a pull. It is tried once in
// each, and before its time only when the pull is forced.
func (p eventSourceState) ready(rule string, progress *pullProgress, now time.Time, refused bool) bool {
	r := p.retry
	switch {
	case !p.waits(rule):
		return true
	case r.pull == progress:
		return false
	case progress.forced:
		return true
	case r.node && refused:
		return false
	}
	return !now.Before(r.due)
}

// postpone leaves an event and those after it for later, for one subscription.
// node means that this node accepts no task of any rule.
func (s *eventSubscriptions) postpone(page *eventPage, rec *eventSubscription, o eventOccurrence, node bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.currentLocked(page, rec)
	page.stopped[rec] = true
	if !current {
		return
	}
	position := rec.state.Sources[page.source]
	now := time.Now()
	retry := eventRetry{failures: position.retry.failures, renewed: position.retry.renewed, since: now, pull: page.progress, node: node,
		text: printable(fmt.Sprintf("event %s (sequence %d) waits: %s", o.ID, o.Seq, waitReason(err)), maxEventErrorBytes)}
	switch {
	case errors.Is(err, errAskAgain) && !retry.renewed:
		retry.renewed, retry.due = true, now // By the next pull, which follows at once.
	case node:
		retry.failures, retry.due = 0, now.Add(eventRetryMin)
	default:
		retry.failures++
		retry.due = now.Add(eventRetryDelay(retry.failures, nil))
	}
	position.retry = retry
	o.Happened, _ = page.tooOld(rec, o.Time, s.now())
	page.waited = page.waited || !slices.ContainsFunc(position.Waiting, o.same)
	for _, dropped := range position.wait(o) {
		rec.expireLocked(&position, dropped, s.now())
	}
	s.keepLocked(page, rec, position)
}

// keepLocked stores what is known about a position in memory. The file gets it with
// the next write. Caller holds mu.
func (s *eventSubscriptions) keepLocked(page *eventPage, rec *eventSubscription, position eventSourceState) {
	s.touched++
	rec.state.Sources[page.source] = position
}

// retry returns when to read a source for a subscription that has to wait, or
// zero if none has to, and whether all of them wait only for this node.
func (s *eventSubscriptions) retry(source string) (due time.Time, held bool) {
	now, clock := s.now(), time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	held = true
	for _, rec := range s.records {
		position := rec.state.Sources[source]
		if !s.covers(rec, source, now) || !position.waits(rec.Revision) {
			continue
		}
		at := position.retry.due
		held = held && position.retry.node
		if position.retry.node && !at.After(clock) {
			at = clock.Add(eventRetryMin) // Still refused.
		}
		if at.IsZero() {
			at = clock // Not tried since this node started.
		}
		if due.IsZero() || at.Before(due) {
			due = at
		}
	}
	return due, held
}

// waitingFor lists the sources with events that a subscription waits with, or any of
// them. One that was replaced meanwhile has yet to decide these.
func (s *eventSubscriptions) waitingFor(id string) []string {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var sources []string
	for _, rec := range s.records {
		for source, position := range rec.state.Sources {
			if len(position.Waiting) != 0 && (id == "" || rec.ID == id) && s.covers(rec, source, now) {
				sources = append(sources, source)
			}
		}
	}
	return sortedSet(sources)
}

// release ends a pull. Until then the positions it may still write are not
// evicted.
func (s *eventSubscriptions) release(source string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		delete(rec.reading, source)
	}
}

// restored lists the readers for which a page shows that the source's log was
// replaced by an older copy, also if the read began at a position it still has.
func (s *eventSubscriptions) restored(page *eventPage, result model.EventReadResult) (readers []*eventSubscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range page.readers {
		if rec.state.Sources[page.source].restored(result.Epoch, result.Head, result.Events) {
			readers = append(readers, rec)
		}
	}
	return readers
}

// begin accepts a result, unless a definition changed while it was read. Events
// that a new definition selects may then be missing from it.
func (s *eventSubscriptions) begin(page *eventPage, result model.EventReadResult, end model.EventCursor) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revision != page.revision {
		return false
	}
	// Where the answer begins shows up to where events may be missing.
	first := end.Seq + 1
	if len(result.Events) != 0 {
		first = result.Events[0].Seq
	}
	start, _ := model.ParseEventCursor(page.request.Cursor)
	for _, rec := range page.readers {
		position, known := rec.state.Sources[page.source]
		if !known {
			continue
		}
		position.renew(rec.Revision)
		cursor := position.cursor()
		restored := position.restored(end.Epoch, result.Head, result.Events)
		missed := restored || position.Cursor != "" && (cursor.Epoch != end.Epoch || result.Truncated && (position.Cursor == page.request.Cursor || cursor.Seq+1 < first))
		// An event that the log does not have any more ends here for this rule. If it
		// was decided, a later event with its number is another one.
		gone := func(o eventOccurrence) bool {
			return o.Epoch != end.Epoch || o.Seq > result.Head || o.replacedIn(end.Epoch, result.Events)
		}
		rec.passOverLocked(&position, now, func(o eventOccurrence) (passed, lost bool) { return gone(o), gone(o) })
		position.Decided = slices.DeleteFunc(slices.Clone(position.Decided), func(d eventDecision) bool { return gone(d.eventOccurrence) })
		if passed := position.passed(); restored || passed.Epoch != end.Epoch {
			position.Passed = ""
		}
		if restored {
			// The source went back to an older copy of its log. Its sequence
			// numbers are being assigned again. If this read began at a position
			// the log still has, it does not hold everything this reader has to
			// see now, which then starts over with a read of its own.
			page.stopped[rec] = page.request.Cursor != "" && start.Seq <= result.Head
			position.Cursor, position.Since = "", now.UTC()
		}
		if missed {
			rec.state.LastError = fmt.Sprintf("source %s no longer had every event since the last read; some may have been missed", page.source)
		}
		s.keepLocked(page, rec, position)
	}
	return true
}

// passOverLocked goes through the events a rule waits with that a page does not
// have. One that it passed counts as expired if it is too old by now: a source
// leaves out what is too old. One that is lost will not come again. Caller holds mu.
func (rec *eventSubscription) passOverLocked(position *eventSourceState, now time.Time, judge func(eventOccurrence) (passed, lost bool)) {
	for i, o := range position.Waiting {
		passed, lost := judge(o)
		switch {
		case passed && rec.expireLocked(position, o, now):
			if i == 0 {
				position.retry = eventRetry{}
			}
		case lost:
			position.Waiting = slices.DeleteFunc(slices.Clone(position.Waiting), o.same)
		}
	}
}

// expireLocked counts an event that a rule waited with if it is too old. Caller
// holds mu.
func (rec *eventSubscription) expireLocked(position *eventSourceState, o eventOccurrence, now time.Time) bool {
	if now.Sub(o.Happened) <= time.Duration(rec.MaxAgeSeconds)*time.Second {
		return false
	}
	rec.state.count(position, o, rec.Revision, eventExpired)
	return true
}

// expireWaiting ends the waits for events that are too old by now. A source that can
// be read does that when it is. One that has gone would keep its place for good.
func (s *eventSubscriptions) expireWaiting() {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		for source, position := range rec.state.Sources {
			if len(position.Waiting) == 0 || rec.reading[source] || !s.covers(rec, source, now) {
				continue
			}
			if position.Rule == rec.Revision {
				rec.passOverLocked(&position, now, func(eventOccurrence) (passed, lost bool) { return true, false })
			} else {
				// The present definition has not seen them, and will not act on them.
				position.Waiting = slices.DeleteFunc(slices.Clone(position.Waiting), func(o eventOccurrence) bool {
					return now.Sub(o.Happened) > time.Duration(rec.MaxAgeSeconds)*time.Second
				})
			}
			rec.state.Sources[source] = position
			s.touched++
		}
	}
}

// unnamed reports whether a reader has never stored a position in the source.
func (s *eventSubscriptions) unnamed(page *eventPage) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(page.readers, func(rec *eventSubscription) bool {
		_, ok := rec.state.Sources[page.source]
		return !ok
	})
}

// name stores the source's name for readers that have none yet.
func (s *eventSubscriptions) name(ctx context.Context, page *eventPage, name string) error {
	return s.saveStates(ctx, func() func(*eventSubscription, *storedEventState) {
		positions := map[*eventSubscription]eventSourceState{}
		for _, rec := range page.readers {
			if _, ok := rec.state.Sources[page.source]; !ok {
				now := s.now().UTC()
				positions[rec] = eventSourceState{Name: name, Since: now, Used: now}
			}
		}
		if len(positions) == 0 {
			return nil
		}
		return func(rec *eventSubscription, state *storedEventState) {
			if next, ok := positions[rec]; ok {
				state.put(page.source, next, rec.reading)
			}
		}
	})
}

// commit moves every reader that followed a page to its end, together with what
// the page did. An empty name keeps the one stored before. An event that a reader
// began to wait with is stored even if nobody moves: after a crash nothing else
// tells a rule for every source to read this one again. With a zero end there is
// only that to store. What cannot be stored is left to flush.
func (s *eventSubscriptions) commit(ctx context.Context, page *eventPage, end model.EventCursor, name string) error {
	c := eventCheckpoint{page, end, name}
	err := s.saveStates(ctx, func() func(*eventSubscription, *storedEventState) {
		if move := s.moveLocked(c); move != nil || !page.waited {
			return move
		}
		return keepStates()
	})
	if errors.As(err, new(eventStateError)) {
		s.mu.Lock()
		s.unstored = append(s.unstored, c)
		s.mu.Unlock()
	}
	return err
}

// flush stores what commit could not, and tries whether the file can be written
// again after any other failure. It succeeds only if it can, even if nothing is left
// to change.
func (s *eventSubscriptions) flush(ctx context.Context) error {
	s.mu.Lock()
	stored := !s.holdsBackLocked()
	s.mu.Unlock()
	if stored {
		return nil
	}
	var flushed []eventCheckpoint
	err := s.saveStates(ctx, func() func(*eventSubscription, *storedEventState) {
		if !s.holdsBackLocked() {
			return nil // Another pull was faster.
		}
		flushed = slices.Clone(s.unstored)
		var moves []func(*eventSubscription, *storedEventState)
		for _, c := range flushed {
			if move := s.moveLocked(c); move != nil {
				moves = append(moves, move)
			}
		}
		return func(rec *eventSubscription, state *storedEventState) {
			for _, move := range moves {
				move(rec, state)
			}
		}
	})
	if err == nil && len(flushed) != 0 {
		// Another pull can have stored the same ones, or added its own.
		s.mu.Lock()
		s.unstored = slices.DeleteFunc(s.unstored, func(c eventCheckpoint) bool { return slices.Contains(flushed, c) })
		s.mu.Unlock()
	}
	return err
}

// moveLocked returns the change that a finished page makes, or nil. Caller holds
// mu.
func (s *eventSubscriptions) moveLocked(c eventCheckpoint) func(*eventSubscription, *storedEventState) {
	if c.end == (model.EventCursor{}) {
		return nil
	}
	source := c.page.source
	positions := map[*eventSubscription]eventSourceState{}
	for _, rec := range c.page.readers {
		position, known := rec.state.Sources[source]
		if !s.currentLocked(c.page, rec) || position.cursor().Reached(c.end.Epoch, c.end.Seq) {
			continue
		}
		now := s.now().UTC()
		if !known {
			position.Since = now
		} else {
			position.renew(rec.Revision)
			rec.passOverLocked(&position, now, func(o eventOccurrence) (passed, lost bool) {
				behind := o.Epoch != c.end.Epoch || o.Seq <= c.end.Seq
				return behind, behind
			})
			s.keepLocked(c.page, rec, position)
		}
		positions[rec] = position.after(c.end, c.name, now)
	}
	if len(positions) == 0 {
		return nil
	}
	return func(rec *eventSubscription, state *storedEventState) {
		if next, ok := positions[rec]; ok {
			state.Firings = recentFirings(state.Firings, next.Used)
			state.put(source, next, rec.reading)
		}
	}
}

// currentLocked reports whether a page was read for what a subscription still
// is, and gave it an outcome for every event so far. Caller holds mu.
func (s *eventSubscriptions) currentLocked(page *eventPage, rec *eventSubscription) bool {
	return !page.stopped[rec] && s.records[rec.ID] == rec && rec.version == page.versions[rec] && s.covers(rec, page.source, s.now())
}

// consider returns the action to run for an event, or nil when the event
// already has an outcome, gets one here or will not get one from this page.
func (s *eventSubscriptions) consider(page *eventPage, rec *eventSubscription, o eventOccurrence, event model.Event) *dueEvent {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	position, ok := rec.state.Sources[page.source]
	// Once a position could not be stored, nothing else is begun for any source.
	if !ok || s.holdsBackLocked() || !s.currentLocked(page, rec) {
		page.stopped[rec] = true
		return nil
	}
	position.renew(rec.Revision)
	// The page goes on behind these without having had them. Those that are not too
	// old yet stay, to be counted once they are.
	rec.passOverLocked(&position, now, func(w eventOccurrence) (passed, lost bool) { return w.Seq < o.Seq, false })
	defer func() { s.keepLocked(page, rec, position) }()
	if position.cursor().Reached(o.Epoch, o.Seq) || position.has(o, rec.Revision) || !rec.Selects(page.source, event) {
		return nil
	}
	rec.state.LastEventAt = event.Time.UTC()
	occurred, old := page.tooOld(rec, event.Time, now)
	switch {
	case old:
		position.retry = eventRetry{}
		rec.state.count(&position, o, rec.Revision, eventExpired)
	case rec.state.limited(rec.EventSubscription, now):
		position.retry = eventRetry{}
		rec.state.count(&position, o, rec.Revision, eventSkipped)
	default:
		return &dueEvent{storedEventSubscription: rec.storedEventSubscription, version: rec.version, admission: rec.admission, expires: occurred.Add(time.Duration(rec.MaxAgeSeconds) * time.Second), sourceName: position.Name}
	}
	return nil
}

// decided stores the outcome of an event that was due and has no task. It does
// not hold for a definition that replaced the one it is about.
func (s *eventSubscriptions) decided(page *eventPage, rec *eventSubscription, o eventOccurrence, outcome eventOutcome, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	position, ok := rec.state.Sources[page.source]
	if !ok || !s.currentLocked(page, rec) {
		page.stopped[rec] = true
		return
	}
	position.retry = eventRetry{}
	rec.state.count(&position, o, rec.Revision, outcome)
	if err != nil {
		rec.state.LastError = eventError(o, err)
	}
	s.keepLocked(page, rec, position)
}

// acted accounts for an event that has a task, whatever became of the definition
// since. A task that was found to exist was started by a run of this node that
// stopped before it stored that, and the limits still count it. But if it is older
// than the position, the position was evicted or begun again, and what it had done
// was counted then.
func (s *eventSubscriptions) acted(page *eventPage, rec *eventSubscription, o eventOccurrence, rule, task string, created time.Time, accepted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The pull that reads a source keeps its position from being evicted.
	position := rec.state.Sources[page.source]
	position.retry = eventRetry{}
	if first := position.decide(o, rule, eventActed); first && (accepted || !created.Before(position.Since)) {
		rec.state.LastTaskID = task
		if accepted {
			rec.state.Fired++
			created = s.now()
		}
		rec.state.fired(created, accepted)
	}
	s.keepLocked(page, rec, position)
}

// pulled records for the subscriptions that use a source whether it could be
// followed, as far as that is not a matter of one of them.
func (s *eventSubscriptions) pulled(source string, err error) {
	if errors.Is(err, errNotAcceptingWork) {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		if err == nil {
			if rec.unread.source == source {
				rec.unread = sourceProblem{}
			}
			continue
		}
		if eventsWithheld(err) && rec.Source == model.EventSourceAny {
			continue // Following every source means every one that shares.
		}
		if s.covers(rec, source, now) {
			text := err.Error()
			if !errors.As(err, new(eventStateError)) {
				text = fmt.Sprintf("read events from %s: %v", source, err)
			}
			rec.unread = sourceProblem{source, printable(text, maxEventErrorBytes)}
		}
	}
}
