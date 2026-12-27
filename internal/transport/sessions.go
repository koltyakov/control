package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/koltyakov/control/internal/model"
	"github.com/pion/webrtc/v4"
)

// Lanes isolate long-lived and bulk traffic from short control RPCs. Each lane
// has its own authenticated TLS/yamux session, including on legacy receivers.
type Lane string

const (
	ControlLane     Lane = "control"
	BulkLane        Lane = "bulk"
	InteractiveLane Lane = "interactive"
	IncomingLane    Lane = "incoming"
)

type sessionKey struct {
	remote string
	lane   Lane
}

type incomingSetup struct {
	remote         string
	cancel         context.CancelFunc
	candidates     chan webrtc.ICECandidateInit
	candidateCount int
}
type sessionDial struct {
	refresh    *peerSession
	generation uint64
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	session    *peerSession
	err        error
}
type peerSession struct {
	draining            bool          // Protected by the peer mutex; new streams use the replacement.
	used                atomic.Uint64 // See touch.
	mux                 *yamux.Session
	link                *link
	id, remote, mode    string
	lane                Lane
	extendedInteractive bool
	outgoing, incoming  chan struct{}
}

// Called with p.mu held. A disconnected carrier is not evidence of reachability,
// even while its multiplexer is waiting for failure detection to close it.
func (s *peerSession) usableLocked() bool {
	return !s.mux.IsClosed() && (s.link == nil || (s.link.conn.ctx.Err() == nil &&
		(s.link.carrier == nil || (!s.link.carrier.closed && !s.link.carrier.disconnected))))
}

func (p *Peer) worker(fn func()) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.workerLocked(fn)
}

// Called with p.mu held.
func (p *Peer) workerLocked(fn func()) bool {
	if p.closed || p.ctx == nil || p.ctx.Err() != nil {
		return false
	}
	p.wg.Add(1)
	go func() { defer p.wg.Done(); fn() }()
	return true
}

func (p *Peer) registerSession(s *peerSession) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.closed || p.ctx.Err() != nil:
		return errors.New("peer stopped during setup")
	case s.mode == "relay" && s.lane != IncomingLane && p.relayDrainingLocked(s.remote):
		return transientSetup("gateway relay is draining for maintenance")
	case s.link != nil && (s.link.generation != p.networkGeneration || s.link.conn.ctx.Err() != nil):
		return transientSetup("network changed during peer setup")
	}
	p.touch(s)
	p.allSessions[s.id] = s
	return nil
}

func (p *Peer) serve(s *peerSession) {
	defer func() {
		_ = s.mux.Close()
		p.sessionEnded(s)
		p.mu.Lock()
		delete(p.allSessions, s.id)
		key := sessionKey{s.remote, s.lane}
		if p.sessions[key] == s {
			delete(p.sessions, key)
		}
		p.mu.Unlock()
	}()
	slots := p.streamSlots
	if s.extendedInteractive {
		slots = p.interactiveIncomingSlots
	}
	for {
		stream, err := s.mux.AcceptStream()
		if err != nil {
			return
		}
		if release, ok := tryIncomingSlots(s.incoming, slots); ok {
			p.dispatchStream(s, stream, release)
		} else if s.extendedInteractive {
			p.queueInteractiveStream(s, stream, slots)
		} else {
			abortStream(stream)
		}
	}
}

func (p *Peer) dispatchStream(s *peerSession, stream net.Conn, release func()) {
	conn := &sessionStream{Conn: stream, mode: s.mode, session: s, release: release}
	if !p.worker(func() {
		defer func() { _ = conn.Close() }()
		if p.handler != nil {
			p.handler(s.remote, conn)
		}
	}) {
		_ = conn.Close()
	}
}

func abortStream(conn net.Conn) {
	_ = conn.SetDeadline(time.Now())
	_ = conn.Close()
}

type sessionStream struct {
	net.Conn
	mode    string
	session *peerSession
	once    sync.Once
	release func()
}

func (s *sessionStream) Close() error {
	s.once.Do(func() { abortStream(s.Conn); s.release() })
	return nil
}

func (p *Peer) Open(ctx context.Context, target string) (net.Conn, error) {
	return p.OpenLane(ctx, target, ControlLane)
}

func (p *Peer) OpenLane(ctx context.Context, target string, lane Lane) (net.Conn, error) {
	if lane != ControlLane && lane != BulkLane && lane != InteractiveLane {
		return nil, errors.New("invalid outgoing traffic lane")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for {
		s, err := p.session(ctx, target, lane)
		if err != nil {
			return nil, err
		}
		conn, err := p.openStream(ctx, s)
		if !errors.Is(err, errSessionRetired) {
			return conn, err
		}
	}
}

// Prepare establishes or reuses a lane session without opening a stream or
// sending a request, so callers can overlap connection setup with other work.
func (p *Peer) Prepare(ctx context.Context, target string, lane Lane) error {
	if lane != ControlLane && lane != BulkLane && lane != InteractiveLane {
		return errors.New("invalid outgoing traffic lane")
	}
	_, err := p.session(ctx, target, lane)
	return err
}

func (p *Peer) session(ctx context.Context, target string, lane Lane) (*peerSession, error) {
	p.mu.Lock()
	if p.closed || p.ctx == nil || p.ctx.Err() != nil {
		p.mu.Unlock()
		return nil, errors.New("peer is not running")
	}
	id := p.resolved[target]
	if id == "" {
		id = target
	}
	key := sessionKey{id, lane}
	if s := p.sessions[key]; s != nil && !s.draining && s.usableLocked() {
		if s.mode == "relay" && !p.cfg.RelayOnly && p.pending[key] == nil && p.directAvailableLocked(s.remote, time.Now()) {
			// Keep the relay available while a bounded setup probes a better path.
			// Only new streams switch; existing bytes are never replayed.
			if d := p.beginDialLocked(s.remote, key); d != nil {
				d.refresh, d.waiters = s, 1
				p.directRetry[s.remote] = time.Now().Add(directRetryInterval)
			}
		}
		p.touch(s)
		p.mu.Unlock()
		return s, nil
	}
	d := p.pending[key]
	if d == nil {
		d = p.beginDialLocked(target, key)
		if d == nil {
			p.mu.Unlock()
			return nil, transientSetup("peer setup limit reached")
		}
	}
	d.waiters++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.releaseDialWaiterLocked(d)
		p.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	case <-d.done:
		err := d.err
		if ctx.Err() != nil || p.ctx.Err() != nil {
			return d.session, err
		}
		// The shared setup has its own deadline. If it expired or was stopped
		// while this caller and the peer are still running, the request was
		// never sent and a later setup can succeed. The same holds when the
		// gateway did not answer a lookup or its connection broke.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			err = transientSetupCause(err)
		}
		if err == nil {
			p.touch(d.session)
		}
		return d.session, setupFailure(err)
	}
}

func (p *Peer) releaseDialWaiterLocked(d *sessionDial) {
	d.waiters--
	if d.waiters != 0 {
		return
	}
	d.cancel()
	// A later caller must not attach to an already-cancelled setup while its
	// network cleanup is still finishing.
	for key, pending := range p.pending {
		if pending == d {
			delete(p.pending, key)
		}
	}
}

// Called with p.mu held, including while assigning a refresh before the worker starts.
func (p *Peer) beginDialLocked(target string, key sessionKey) *sessionDial {
	select {
	case p.pendingSlots[key.lane] <- struct{}{}:
	default:
		return nil
	}
	dialCtx, cancel := context.WithTimeout(p.ctx, dialTimeout)
	d := &sessionDial{done: make(chan struct{}), cancel: cancel, generation: p.networkGeneration}
	p.pending[key] = d
	p.wg.Add(1)
	go func() { defer p.wg.Done(); defer cancel(); p.establish(dialCtx, target, key, d) }()
	return d
}

const directRetryInterval = 30 * time.Second

// Called with p.mu held. A healthy shared carrier need not repeat ICE checks.
func (p *Peer) directAvailableLocked(remote string, now time.Time) bool {
	c := p.carriers[remote]
	return (c != nil && c.pc != nil && !c.closed && !c.disconnected && c.pc.ConnectionState() == webrtc.PeerConnectionStateConnected) || !now.Before(p.directRetry[remote])
}

func (p *Peer) establish(ctx context.Context, target string, key sessionKey, d *sessionDial) {
	var s *peerSession
	var err error
	defer func() {
		p.mu.Lock()
		<-p.pendingSlots[key.lane]
		d.session, d.err = s, err
		for alias, entry := range p.pending {
			if entry == d {
				delete(p.pending, alias)
			}
		}
		close(d.done)
		p.mu.Unlock()
	}()
	p.mu.Lock()
	directoryGeneration := p.directoryGeneration
	networkGeneration := d.generation
	p.mu.Unlock()
	node, resolveErr := p.Resolve(ctx, target)
	if resolveErr != nil {
		err = resolveErr
		return
	}
	if p.cfg.Client && !node.ClientSessions {
		err = fmt.Errorf("node %s does not support client sessions; upgrade the target node before standalone CLI use", node.Name)
		return
	}
	if p.cfg.ClientOwner != nil && !node.ClientOwners {
		err = fmt.Errorf("node %s does not support concurrent client owners; upgrade the target node", node.Name)
		return
	}
	if p.cfg.RequireDelegation && !node.InstructionDelegation {
		err = errors.New("target does not support instruction-bound delegation; upgrade it before executing work")
		return
	}
	actualKey := sessionKey{node.ID, key.lane}
	p.mu.Lock()
	if ctx.Err() != nil || networkGeneration != p.networkGeneration {
		p.mu.Unlock()
		err = transientSetup("network changed during peer lookup")
		return
	}
	other := p.pending[actualKey]
	if other != nil && other != d {
		other.waiters++
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			p.releaseDialWaiterLocked(other)
			p.mu.Unlock()
		}()
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-other.done:
			s, err = other.session, other.err
		}
		return
	}
	p.pending[actualKey] = d
	p.mu.Unlock()
	p.mu.Lock()
	channelSupport := p.cfg.Node.PeerChannels
	p.mu.Unlock()
	if d.refresh == nil && key.lane != ControlLane && node.PeerChannels && channelSupport && !p.cfg.RelayOnly {
		// Establish one carrier, then add channels without another ICE handshake.
		if _, err = p.session(ctx, node.ID, ControlLane); err != nil {
			return
		}
	}
	// Names and IDs can race on their first lookup. Reuse an already established
	// lane after resolution without replacing a session carrying active work.
	p.mu.Lock()
	cached := p.sessions[actualKey]
	// A draining session refuses new streams, so it must not satisfy a new
	// establish even while long-lived streams keep its mux open.
	usable := cached != nil && !cached.draining && cached.usableLocked()
	if usable && d.refresh == nil && directoryGeneration == p.directoryGeneration {
		p.resolved[target], p.resolved[node.Name] = node.ID, node.ID
	}
	p.mu.Unlock()
	if usable && d.refresh == nil {
		s = cached
		return
	}
	if key.lane != ControlLane && d.refresh == nil {
		// Long transfers and tunnels stay on the path they start with, so they
		// wait for a direct attempt that a control session did not wait for.
		p.awaitLateDirect(ctx, node.ID)
	}
	// Do not hold a TLS/ICE slot while waiting for another lane's setup. A
	// full batch of bulk callers must still let their control carriers start.
	select {
	case p.dialSetups <- struct{}{}:
	case <-ctx.Done():
		err = ctx.Err()
		return
	}
	setupHeld := true
	defer func() {
		if setupHeld {
			<-p.dialSetups
		}
	}()
	p.mu.Lock()
	tryDirect := !p.cfg.RelayOnly && (d.refresh != nil || p.directAvailableLocked(node.ID, time.Now()))
	if tryDirect {
		p.directRetry[node.ID] = time.Now().Add(directRetryInterval)
	}
	stunConfigured := len(p.iceServers) != 0
	p.mu.Unlock()
	if !tryDirect && !p.cfg.RelayOnly {
		p.attempts.skip(node.ID, node.Name)
	}
	install := sessionInstall{key: actualKey, name: node.Name, target: target, networkGeneration: networkGeneration, directoryGeneration: directoryGeneration, refresh: d.refresh}
	var attempt *directAttempt
	if tryDirect {
		trigger := triggerInitial
		if d.refresh != nil {
			trigger = triggerRefresh
		}
		attempt = p.attempts.begin(node.ID, node.Name, roleOfferer, trigger, key.lane, stunConfigured)
		if d.refresh == nil && key.lane == ControlLane {
			var late chan directResult
			if s, late, err = p.dialWithHeadStart(ctx, node.ID, node.Name, attempt); late != nil {
				// The relay is ready first. The direct attempt keeps its setup
				// slot, and replaces the relay session once that is installed.
				replace, lateAttempt, finished := install, attempt, p.trackLateDirect(node.ID)
				replace.refresh, attempt, setupHeld = s, nil, false
				defer func() {
					finish := func() { finished(); <-p.dialSetups }
					if !p.worker(func() { defer finish(); p.finishLateDirect(<-late, replace, lateAttempt) }) {
						finish()
					}
				}()
			}
		} else {
			directCtx, cancel := context.WithTimeout(ctx, p.cfg.DirectTimeout)
			s, err = p.dialDirect(directCtx, node.ID, node.Name, key.lane, attempt)
			cancel()
		}
		if err != nil {
			attempt = nil // dial recorded its own failure.
		}
	}
	if d.refresh != nil && (s == nil || err != nil) {
		// A failed probe does not tear down or recreate the working relay.
		p.mu.Lock()
		usable := d.refresh.usableLocked() && networkGeneration == p.networkGeneration
		p.mu.Unlock()
		if usable {
			s, err = d.refresh, nil
		} else if err == nil {
			err = transientSetup("relay unavailable after direct probe")
		}
		return
	}
	if s == nil || err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
			return
		}
		s, err = p.dial(ctx, node.ID, "relay", key.lane)
	}
	if err != nil {
		return
	}
	if err = p.install(ctx, s, install, attempt); err != nil {
		s = nil
	}
}

// dialDirect makes one direct attempt. dial records its failure, with a
// snapshot taken before the link closes.
func (p *Peer) dialDirect(ctx context.Context, remote, name string, lane Lane, attempt *directAttempt) (*peerSession, error) {
	started, gatewaySession := time.Now(), p.gatewaySession.Load()
	s, err := p.dial(ctx, remote, "webrtc", lane, attempt)
	if err != nil {
		p.stats.relayFallbacks.Add(1)
		p.log.Debug("WebRTC setup failed; retaining relay fallback", "peer", name, "lane", lane, "elapsed", time.Since(started), "error", err)
		if p.gatewayWS.Load() == nil || p.gatewaySession.Load() != gatewaySession || errors.Is(err, errLinkLimit) {
			// Signaling was lost or no link was free, which says nothing about
			// the direct path. Do not keep the peers on the relay for
			// directRetryInterval.
			p.mu.Lock()
			delete(p.directRetry, remote)
			p.mu.Unlock()
		}
	}
	return s, err
}

type directResult struct {
	session *peerSession
	err     error
}

// relayHeadStart is how long a direct attempt runs alone. Most direct setups
// finish within it. When UDP is blocked, none does, and waiting for the whole
// DirectTimeout delayed the first response of every new client by 5 seconds.
const relayHeadStart = 750 * time.Millisecond

// dialWithHeadStart returns the direct session, or an error after which the
// caller falls back to the relay. If the relay is ready while the direct attempt
// is still running, it returns the relay session and the attempt's result later.
func (p *Peer) dialWithHeadStart(ctx context.Context, remote, name string, attempt *directAttempt) (*peerSession, chan directResult, error) {
	// The attempt outlives this setup if the relay is faster.
	directCtx, cancel := context.WithTimeout(p.ctx, p.cfg.DirectTimeout)
	results := make(chan directResult, 1)
	if !p.worker(func() {
		defer cancel()
		s, err := p.dialDirect(directCtx, remote, name, ControlLane, attempt)
		results <- directResult{s, err}
	}) {
		cancel()
		err := errors.New("peer stopped during setup")
		p.finishAttempt(attempt, nil, nil, err)
		return nil, nil, err
	}
	timer := time.NewTimer(p.relayDelay)
	defer timer.Stop()
	abandon := func() (*peerSession, chan directResult, error) {
		cancel()
		r := <-results
		if r.err == nil {
			_ = r.session.mux.Close()
			p.finishAttempt(attempt, nil, nil, ctx.Err())
		}
		return nil, nil, ctx.Err()
	}
	select {
	case r := <-results:
		return r.session, nil, r.err
	case <-ctx.Done():
		return abandon()
	case <-timer.C:
	}
	// A relay setup can take long on a slow path. It must not hold back a direct
	// session that is ready before it.
	relayCtx, stopRelay := context.WithCancel(ctx)
	defer stopRelay()
	relays := make(chan directResult, 1)
	if !p.worker(func() {
		s, err := p.dial(relayCtx, remote, "relay", ControlLane)
		relays <- directResult{s, err}
	}) {
		<-ctx.Done() // The peer stopped, which also ends this setup.
		return abandon()
	}
	discardRelay := func() {
		stopRelay()
		p.worker(func() {
			if relay := <-relays; relay.session != nil {
				_ = relay.session.mux.Close()
			}
		})
	}
	select {
	case r := <-results:
		if r.err != nil { // Only the relay can still succeed.
			relay := <-relays
			return relay.session, nil, relay.err
		}
		discardRelay()
		return r.session, nil, nil
	case <-ctx.Done():
		discardRelay()
		return abandon()
	case relay := <-relays:
		if relay.err == nil {
			select {
			case r := <-results:
				if r.err != nil {
					return relay.session, nil, nil
				}
				_ = relay.session.mux.Close()
				return r.session, nil, nil
			default:
				return relay.session, results, nil
			}
		}
	}
	// Without a relay, only the direct attempt can still succeed.
	select {
	case r := <-results:
		return r.session, nil, r.err
	case <-ctx.Done():
		return abandon()
	}
}

// trackLateDirect lets other lanes wait for a direct attempt that is still
// running after its control session started on the relay.
func (p *Peer) trackLateDirect(remote string) (finished func()) {
	done := make(chan struct{})
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lateDirect == nil {
		p.lateDirect = map[string]chan struct{}{}
	}
	p.lateDirect[remote] = done
	return func() {
		p.mu.Lock()
		if p.lateDirect[remote] == done {
			delete(p.lateDirect, remote)
		}
		p.mu.Unlock()
		close(done)
	}
}

func (p *Peer) awaitLateDirect(ctx context.Context, remote string) {
	p.mu.Lock()
	done := p.lateDirect[remote]
	p.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// maxControlReads leaves most of a control session's streams to requests.
const maxControlReads = 32

// taskReadLane returns the lane for a read that a worker may hold. That is the
// interactive lane, unless it would wait for a direct attempt that is still
// running, which delayed the result of every first command by the rest of
// DirectTimeout. A task observer carries little data and a wait ends within a
// minute, so unlike a tunnel it does not need the better path.
func (p *Peer) taskReadLane(ctx context.Context, target string) (Lane, error) {
	if p.cfg.RelayOnly || p.usableSession(target, InteractiveLane) != nil {
		return InteractiveLane, nil
	}
	// The interactive lane needs this session anyway. Its setup tells whether a
	// direct attempt goes on.
	control, err := p.session(ctx, target, ControlLane)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lateDirect[control.remote] != nil && len(control.outgoing) < maxControlReads {
		return ControlLane, nil
	}
	return InteractiveLane, nil
}

func (p *Peer) usableSession(target string, lane Lane) *peerSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := p.resolved[target]
	if id == "" {
		id = target
	}
	if s := p.sessions[sessionKey{id, lane}]; s != nil && !s.draining && s.usableLocked() {
		return s
	}
	return nil
}

// finishLateDirect moves new control streams to a direct session that was set
// up after the relay. Streams on the relay stay there.
func (p *Peer) finishLateDirect(r directResult, install sessionInstall, attempt *directAttempt) {
	if r.err != nil {
		return
	}
	p.mu.Lock()
	current := p.sessions[install.key]
	superseded := current != nil && current != install.refresh && !current.draining && current.usableLocked()
	p.mu.Unlock()
	if superseded {
		_ = r.session.mux.Close()
		p.finishAttempt(attempt, nil, nil, errors.New("another session was established first"))
		return
	}
	_ = p.install(p.ctx, r.session, install, attempt)
}

// sessionInstall says where a new session goes. A session that replaces refresh
// takes over new streams only.
type sessionInstall struct {
	key                                    sessionKey
	name, target                           string
	networkGeneration, directoryGeneration uint64
	refresh                                *peerSession
}

// install registers and serves a session, or closes it.
func (p *Peer) install(ctx context.Context, s *peerSession, to sessionInstall, attempt *directAttempt) (err error) {
	defer func() {
		if err == nil {
			return
		}
		_ = s.mux.Close()
		// A direct session that was discarded after setup did not establish.
		if s.mode != "webrtc" || attempt == nil || attempt.finished.Load() {
			return
		}
		p.mu.Lock()
		changed := to.networkGeneration != p.networkGeneration
		p.mu.Unlock()
		if changed {
			attempt.fail(failureNetwork)
		}
		p.finishAttempt(attempt, nil, nil, err)
	}()
	p.mu.Lock()
	changed := to.networkGeneration != p.networkGeneration
	p.mu.Unlock()
	if changed || ctx.Err() != nil {
		return transientSetup("peer setup interrupted by cancellation or network change")
	}
	if s.mode == "relay" {
		p.stats.relaySessions.Add(1)
	} else {
		p.stats.directSessions.Add(1)
	}
	if err = p.registerSession(s); err != nil {
		return err
	}
	p.mu.Lock()
	if s.link != nil && s.link.generation != p.networkGeneration {
		delete(p.allSessions, s.id)
		p.mu.Unlock()
		return transientSetup("network changed during peer setup")
	}
	// Without refresh, this can still displace a session whose carrier is only
	// disconnected. If that recovers, nothing else would ever close it.
	var replaced []*peerSession
	for _, old := range []*peerSession{to.refresh, p.sessions[to.key]} {
		if old != nil && old != s && !old.draining {
			old.draining = true
			replaced = append(replaced, old)
		}
	}
	p.sessions[to.key] = s
	if s.mode == "webrtc" {
		delete(p.directRetry, s.remote)
	}
	if to.directoryGeneration == p.directoryGeneration {
		p.resolved[to.target], p.resolved[to.name] = s.remote, s.remote
	}
	p.mu.Unlock()
	route := s.route()
	p.log.Debug("peer session established", "peer", to.name, "lane", to.key.lane, "transport", s.mode, "route", route.Kind, "localCandidate", route.LocalCandidate, "remoteCandidate", route.RemoteCandidate)
	if attempt != nil && s.mode == "webrtc" {
		attempt.mark("established")
		// The snapshot waits for the ICE agent; never delay the new session.
		link := s.link
		if !p.worker(func() { p.finishAttempt(attempt, link, route, nil) }) {
			p.finishAttempt(attempt, nil, route, nil)
		}
	}
	for _, old := range replaced {
		p.worker(func() { p.drainSession(old) })
	}
	if !p.worker(func() { p.serve(s) }) {
		return errors.New("peer stopped during setup")
	}
	return nil
}

func (p *Peer) openStream(ctx context.Context, s *peerSession) (net.Conn, error) {
	waitCtx := ctx
	if bounded, _ := ctx.Value(tcpSlotWaitKey{}).(bool); bounded {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeoutCause(ctx, tcpStreamSlotWait, ErrStreamCapacity)
		defer cancel()
	}
	return p.openStreamWithWait(ctx, waitCtx, s)
}

func (p *Peer) openStreamWithWait(ctx, waitCtx context.Context, s *peerSession) (net.Conn, error) {
	release, err := reserveStreamSlots(waitCtx, p.ctx, s.outgoing, p.outgoingSlots[s.lane])
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	draining := s.draining
	replacement := p.sessions[sessionKey{s.remote, s.lane}]
	p.mu.Unlock()
	if draining {
		release()
		if replacement == nil || replacement == s {
			return nil, errSessionRetired
		}
		return p.openStreamWithWait(ctx, waitCtx, replacement)
	}
	type result struct {
		conn net.Conn
		err  error
	}
	ready := make(chan result)
	if !p.worker(func() {
		stream, err := s.mux.OpenStream()
		var conn net.Conn
		if err == nil {
			conn = &sessionStream{Conn: stream, mode: s.mode, session: s, release: func() { p.touch(s); release() }}
		} else {
			release()
		}
		select {
		case ready <- result{conn, err}:
		case <-ctx.Done():
			if conn != nil {
				_ = conn.Close()
			}
		case <-p.ctx.Done():
			if conn != nil {
				_ = conn.Close()
			}
		}
	}) {
		release()
		return nil, errors.New("peer is closed")
	}
	select {
	case r := <-ready:
		if r.err != nil && ctx.Err() == nil && p.ctx.Err() == nil {
			// The session broke. At most the empty stream reached the other
			// side, so the request was never sent and a new session can carry it.
			return nil, transientSetupCause(r.err)
		}
		return r.conn, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	}
}

func (p *Peer) drainSession(s *peerSession) {
	// A stream that just closed is gone after about one round trip. Others can
	// stay open for days.
	for wait := linkRoomPoll; ; wait = min(2*wait, time.Second) {
		if len(s.outgoing) == 0 && len(s.incoming) == 0 && s.mux.NumStreams() == 0 {
			_ = s.mux.Close()
			return
		}
		select {
		case <-s.mux.CloseChan():
			return
		case <-p.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// SessionStats lists usable sessions with peer names and, on relay sessions,
// the latest direct attempt.
func (p *Peer) SessionStats() []model.PeerSession { return p.sessionStats(true) }

func (p *Peer) sessionStats(enrich bool) []model.PeerSession {
	p.mu.Lock()
	var sessions []*peerSession
	for _, s := range p.allSessions {
		if s.usableLocked() {
			sessions = append(sessions, s)
		}
	}
	names := map[string]string{}
	retry := map[string]time.Time{}
	if enrich {
		for _, entry := range p.lookups {
			names[entry.node.ID] = entry.node.Name
		}
		for _, s := range sessions {
			if until, ok := p.directRetry[s.remote]; ok && s.mode == "relay" {
				retry[s.remote] = until
			}
		}
	}
	p.mu.Unlock()
	result := []model.PeerSession{}
	for _, s := range sessions {
		session := model.PeerSession{ID: s.id, Peer: s.remote, PeerName: names[s.remote], Lane: string(s.lane), Mode: s.mode, Outgoing: len(s.outgoing), Incoming: len(s.incoming), Route: s.route()}
		if enrich && p.attempts != nil {
			brief, name := p.attempts.brief(s.remote)
			if session.PeerName == "" {
				session.PeerName = name
			}
			if brief != nil && s.mode == "relay" {
				if until, ok := retry[s.remote]; ok && until.After(time.Now()) {
					t := until.UTC()
					brief.RetryAfter = &t
				}
				session.LastDirect = brief
			}
		}
		result = append(result, session)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}
