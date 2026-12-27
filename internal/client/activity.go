package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

// poolActivityCache reuses peer observations for a few seconds. The dashboard
// refreshes gateway status on every poll, but fanning out an RPC to every node
// on sub-five-second intervals only repeats work; direct Activities calls are
// never cached. An account client keeps a reading per machine, so that one that
// does not answer delays neither the poll nor the readings of others. A local
// API answers for the whole pool at once, which makes one reading.
type poolActivityCache struct {
	mu       sync.Mutex
	key      string
	readings map[string]*activityReading
	ctx      context.Context
	cancel   context.CancelFunc
	// Machines that did not answer last time have a separate queue.
	normal, silent observationQueue
	next           int // First machine to consider after a full queue.
}

type observationQueue struct {
	running int
	waiting []func()
}

type activityReading struct {
	data    []byte // Encoded once; callers never share mutable storage.
	err     error
	ready   bool      // Whether data comes from the machine, not from its failure to answer.
	at      time.Time // When the observation of data began.
	asked   time.Time // When the pending observation began.
	pending chan struct{}
}

const (
	poolActivityTTL = 5 * time.Second
	// An expired reading is shown while its successor takes longer than the
	// patience, up to the maximum age. Gateway health may override parts of it.
	poolActivityPatience = time.Second
	poolActivityMaxAge   = 30 * time.Second

	poolObservationLimit   = 8
	poolObservationQueue   = 8 * poolObservationLimit
	poolObservationTimeout = 10 * time.Second
	peerObservationTimeout = 6 * time.Second
)

var errObservationQueueFull = errors.New("dashboard observation queue full")

// readLocked observes subject unless a reading of it is fresh or pending. The result
// waits for that observation, but only shortly if there is a recent reading to
// show, and not at all if the subject did not answer the last time.
func (p *poolActivityCache) readLocked(c Client, subject string, observe func(context.Context) ([]byte, bool, error)) func(context.Context) ([]byte, error) {
	r := p.readings[subject]
	if r == nil {
		r = &activityReading{}
	}
	shown, age := r.data, time.Since(r.at)
	if age >= poolActivityMaxAge {
		shown = nil
	}
	if shown != nil && age < poolActivityTTL {
		return func(context.Context) ([]byte, error) { return shown, nil }
	}
	scope := p.ctx
	if r.pending == nil {
		queue := &p.normal
		if r.data != nil && !r.ready {
			queue = &p.silent
		}
		if len(queue.waiting) >= poolObservationQueue {
			if shown != nil {
				return func(context.Context) ([]byte, error) { return shown, nil }
			}
			return func(context.Context) ([]byte, error) { return nil, errObservationQueueFull }
		}
		p.readings[subject] = r
		r.pending, r.asked = make(chan struct{}), time.Now()
		p.enqueueLocked(c, queue, func() {
			if scope.Err() != nil {
				return
			}
			started := time.Now()
			data, ready, err := observe(scope)
			p.mu.Lock()
			defer p.mu.Unlock()
			r.data, r.ready, r.err, r.at = data, ready, err, started
			close(r.pending)
			r.pending = nil
		})
	}
	pending, patience := r.pending, r.asked
	if r.ready {
		patience = patience.Add(poolActivityPatience)
	}
	return func(ctx context.Context) ([]byte, error) {
		var enough <-chan time.Time
		if shown != nil {
			timer := time.NewTimer(time.Until(patience))
			defer timer.Stop()
			enough = timer.C
		}
		select {
		case <-pending:
		case <-enough:
		case <-ctx.Done():
		case <-scope.Done():
			return nil, scope.Err()
		}
		// Waiting for another machine may have taken all the time meanwhile.
		select {
		case <-pending:
			p.mu.Lock()
			defer p.mu.Unlock()
			return r.data, r.err
		default:
		}
		if shown != nil {
			return shown, nil
		}
		return nil, ctx.Err()
	}
}

// Each worker takes the next queued observation before retiring. The limits
// include workers still returning from a canceled refresh.
func (p *poolActivityCache) enqueueLocked(c Client, queue *observationQueue, job func()) {
	if queue.running == poolObservationLimit {
		queue.waiting = append(queue.waiting, job)
		return
	}
	queue.running++
	c.background(func() {
		for {
			job()
			p.mu.Lock()
			if len(queue.waiting) == 0 {
				queue.running--
				p.mu.Unlock()
				return
			}
			job = queue.waiting[0]
			queue.waiting[0] = nil
			queue.waiting = queue.waiting[1:]
			p.mu.Unlock()
		}
	})
}

func (p *poolActivityCache) scopeLocked(c Client, key string) {
	if p.key != key {
		p.expireLocked()
		p.key = key
		p.next = 0
	}
	if p.readings == nil {
		p.readings = make(map[string]*activityReading)
	}
	if p.ctx == nil {
		parent := context.Background()
		if c.resources != nil {
			parent = c.resources.ctx
		}
		p.ctx, p.cancel = context.WithCancel(parent)
	}
}

// expire makes the next read observe again, also where one is pending.
func (p *poolActivityCache) expire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expireLocked()
}

func (p *poolActivityCache) expireLocked() {
	if p.cancel != nil {
		p.cancel()
		p.ctx, p.cancel = nil, nil
	}
	p.normal.waiting, p.silent.waiting = nil, nil
	p.readings = nil
}

// background runs work that may outlive the call that started it, but not the
// client.
func (c Client) background(run func()) {
	r := c.resources
	if r == nil {
		go run()
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		go run() // The scope is canceled, so this only retires the worker.
		return
	}
	r.starts.Go(run)
}

// observedActivities reuses the answer of a local API.
func (c Client) observedActivities(ctx context.Context, query model.PoolActivityQuery, scope string) (model.PoolActivitySnapshot, error) {
	if c.pool == nil {
		return c.Activities(ctx, query)
	}
	var snapshot model.PoolActivitySnapshot
	if err := ctx.Err(); err != nil {
		return snapshot, err
	}
	key := scope + "\x00" + c.URL + "\x00" + c.Token + "\x00" + string(model.JSON(query))
	c.pool.mu.Lock()
	c.pool.scopeLocked(c, key)
	read := c.pool.readLocked(c, "", func(ctx context.Context) ([]byte, bool, error) {
		ctx, cancel := context.WithTimeout(ctx, poolObservationTimeout+time.Second)
		defer cancel()
		observed, err := c.Activities(ctx, query)
		if err != nil {
			return nil, false, err
		}
		return model.JSON(observed), true, nil
	})
	c.pool.mu.Unlock()
	data, err := read(ctx)
	if err == nil {
		err = json.Unmarshal(data, &snapshot)
	}
	return snapshot, err
}

// observedMachines returns a reading of each online machine. One without an
// answer yet is unavailable.
func (c Client) observedMachines(ctx context.Context, peer *transport.Peer, recent int, scope string, machines []model.NodeActivitySnapshot) model.PoolActivitySnapshot {
	key := fmt.Sprintf("%s\x00%d", scope, recent)
	reads := make([]func(context.Context) ([]byte, error), len(machines))
	p := c.pool
	p.mu.Lock()
	p.scopeLocked(c, key)
	generation := p.ctx
	schedule := func(id string) func(context.Context) ([]byte, error) {
		return p.readLocked(c, id, func(ctx context.Context) ([]byte, bool, error) {
			snapshot := model.NodeActivitySnapshot{ID: id, Online: true}
			observePeer(ctx, peer, recent, &snapshot)
			return model.JSON(snapshot), snapshot.Status == "ready", nil
		})
	}
	start := p.next
	p.next = 0
	for offset := range machines {
		i := (start + offset) % len(machines)
		machine := machines[i]
		if !machine.Online {
			continue
		}
		reads[i] = schedule(machine.ID)
		if p.next == 0 && (len(p.normal.waiting) == poolObservationQueue || len(p.silent.waiting) == poolObservationQueue) {
			p.next = i + 1
		}
	}
	p.mu.Unlock()
	var pool model.PoolActivitySnapshot
	for i, read := range reads {
		if read == nil {
			continue
		}
		snapshot := model.NodeActivitySnapshot{ID: machines[i].ID, Online: true}
		data, err := read(ctx)
		// A large fleet can fill the queue even when every machine is fast.
		// Admit previously skipped work if earlier reads made room meanwhile.
		if err == errObservationQueueFull && ctx.Err() == nil {
			p.mu.Lock()
			if generation.Err() == nil {
				read = schedule(snapshot.ID)
			}
			p.mu.Unlock()
			data, err = read(ctx)
		}
		if err == nil {
			err = json.Unmarshal(data, &snapshot)
		}
		if err != nil {
			unobserved(&snapshot, err)
		}
		if snapshot.Status != "ready" {
			snapshot.System = machines[i].System
		}
		pool.Nodes = append(pool.Nodes, snapshot)
	}
	limitActivities(pool.Nodes)
	c.pool.mu.Lock()
	defer c.pool.mu.Unlock()
	maps.DeleteFunc(c.pool.readings, func(_ string, r *activityReading) bool {
		return r.pending == nil && time.Since(r.at) > poolActivityMaxAge // Of a removed machine.
	})
	return pool
}

func (c Client) Activities(ctx context.Context, query model.PoolActivityQuery) (model.PoolActivitySnapshot, error) {
	var snapshot model.PoolActivitySnapshot
	err := c.Call(ctx, "", "activities.pool", query, &snapshot)
	return snapshot, err
}

// DashboardFresh observes every machine again for an explicit refresh. The next
// automatic poll reuses that and cannot restore old detail.
func (c Client) DashboardFresh(ctx context.Context, gateway Admin, query model.PoolActivityQuery) (model.PoolActivitySnapshot, error) {
	if c.pool != nil {
		c.pool.expire()
	}
	return c.Dashboard(ctx, gateway, query)
}

// Dashboard observes the gateway directly. Peer activity is optional enrichment;
// an unavailable execution backend does not hide a reachable gateway or directory.
func (c Client) Dashboard(ctx context.Context, gateway Admin, query model.PoolActivityQuery) (model.PoolActivitySnapshot, error) {
	var pool model.PoolActivitySnapshot
	if err := gateway.JSON(ctx, http.MethodGet, "/v1/status", nil, &pool); err != nil {
		return pool, fmt.Errorf("gateway status: %w", err)
	}
	if pool.Gateway == nil {
		return pool, fmt.Errorf("gateway did not return status metadata; upgrade the gateway")
	}
	pool.Gateway.URL = strings.TrimRight(gateway.URL, "/")
	selected := make(map[string]bool, len(query.Nodes))
	for _, name := range query.Nodes {
		selected[name] = false
	}
	filtered := make([]model.NodeActivitySnapshot, 0, len(pool.Nodes))
	for _, n := range pool.Nodes {
		_, byID := selected[n.ID]
		_, byName := selected[n.Name]
		if len(selected) > 0 && !byID && !byName {
			continue
		}
		if byID {
			selected[n.ID] = true
		}
		if byName {
			selected[n.Name] = true
		}
		filtered = append(filtered, n)
	}
	pool.Nodes = filtered
	c.addTunnelCounts(&pool)
	for name, found := range selected {
		if !found {
			return pool, fmt.Errorf("unknown node %q", name)
		}
	}
	if len(pool.Nodes) == 0 {
		return pool, nil
	}
	for _, n := range pool.Nodes {
		if n.Online && n.Status != "summary" && n.Status != "update" {
			pool.Notice = "Live machine health unavailable; showing gateway presence and cached metrics."
			break
		}
	}
	if c.routing == nil && (c.URL == "" || c.Token == "") {
		return pool, nil
	}
	peerCtx, cancel := context.WithTimeout(ctx, 11*time.Second)
	defer cancel()
	scope := gateway.URL + "\x00" + gateway.Key
	peer, err := c.backend(peerCtx)
	if err != nil {
		return pool, nil
	}
	var observed model.PoolActivitySnapshot
	if peer != nil && c.pool != nil {
		observed = c.observedMachines(peerCtx, peer, query.Recent, scope, pool.Nodes)
	} else if observed, err = c.observedActivities(peerCtx, query, scope); err != nil {
		return pool, nil
	}
	byID := make(map[string]model.NodeActivitySnapshot, len(observed.Nodes))
	for _, n := range observed.Nodes {
		byID[n.ID] = n
	}
	missing := false
	for i, n := range pool.Nodes {
		if n.Status == "update" {
			continue // Peer observations must not replace gateway update status.
		}
		if live, ok := byID[n.ID]; ok && n.Online && live.Online && (live.Status == "ready" || n.Status != "summary") {
			// The directly authenticated directory defines fleet membership and
			// identity metadata, even if this CLI targets another node's API.
			live.Name, live.OS, live.Labels, live.LastSeen = n.Name, n.OS, n.Labels, n.LastSeen
			live.Software, live.Disabled, live.ControlPending = n.Software, n.Disabled, n.ControlPending
			live.RunAs, live.HybridID, live.HybridRole = n.RunAs, n.HybridID, n.HybridRole
			live.RetainedTunnels = n.RetainedTunnels
			live.GatewayProxy = n.GatewayProxy
			if n.Status == "summary" && n.ObservedAt.After(live.ObservedAt) {
				// Cached detail must not replace a more recent health aggregate.
				live.ActiveCount, live.System = n.ActiveCount, n.System
				mergeNewerLease(&live, n)
				// Older nodes report neither of these in their health.
				if n.ConnectionRoutes != nil {
					live.ConnectionRoutes, live.DirectSessions, live.RelaySessions = n.ConnectionRoutes, n.DirectSessions, n.RelaySessions
				}
				if n.Tunnels != nil {
					live.Tunnels = n.Tunnels
				}
			}
			if live.Status == "ready" && live.Tunnels == nil {
				live.Tunnels = model.ActiveTunnelCounts(live.Active)
			}
			pool.Nodes[i] = live
		} else if n.Online && n.Status != "summary" {
			missing = true
		} else if live, ok := byID[n.ID]; ok && n.Online && live.Error != "" {
			// Fresh health describes work, not reachability from this client.
			pool.Nodes[i].Error = live.Error
		}
	}
	if !missing {
		pool.Notice = ""
	}
	return pool, nil
}

// mergeNewerLease applies the lease state of newer health to older peer detail.
// Health names no owner, so the known one stays only while its lease can still
// be the current one.
func mergeNewerLease(live *model.NodeActivitySnapshot, health model.NodeActivitySnapshot) {
	if !health.Leased || !health.ObservedAt.Before(live.LeaseExpires) {
		live.LeaseOwner, live.LeaseExpires = "", time.Time{}
	}
	live.Leased = health.Leased
	if health.Leased && !health.LeaseExpires.IsZero() {
		live.LeaseExpires = health.LeaseExpires
	}
}
