package client

import (
	"context"
	"encoding/json"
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
	// slots bound the machines observed at a time. Those that did not answer the
	// last time have their own, and do not hold up the others.
	slots [2]chan struct{}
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
	poolObservationTimeout = 10 * time.Second
	peerObservationTimeout = 6 * time.Second
)

// read observes subject unless a reading of it is fresh or pending. The result
// waits for that observation, but only shortly if there is a recent reading to
// show, and not at all if the subject did not answer the last time.
func (p *poolActivityCache) read(c Client, key, subject string, observe func(ctx context.Context, silent bool) (data []byte, ready bool, err error)) func(context.Context) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.key != key || p.readings == nil {
		p.key, p.readings = key, map[string]*activityReading{}
	}
	r := p.readings[subject]
	if r == nil {
		r = &activityReading{}
		p.readings[subject] = r
	}
	shown, age := r.data, time.Since(r.at)
	if shown != nil && age < poolActivityTTL {
		return func(context.Context) ([]byte, error) { return shown, nil }
	}
	if r.pending == nil {
		r.pending, r.asked = make(chan struct{}), time.Now()
		silent := r.data != nil && !r.ready
		c.background(func(ctx context.Context) {
			data, ready, err := observe(ctx, silent)
			p.mu.Lock()
			defer p.mu.Unlock()
			r.data, r.ready, r.err, r.at = data, ready, err, r.asked
			close(r.pending)
			r.pending = nil
		})
	}
	pending, patience := r.pending, r.asked
	if r.ready {
		patience = patience.Add(poolActivityPatience)
	}
	if age >= poolActivityMaxAge {
		shown = nil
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

// expire makes the next read observe again, also where one is pending.
func (p *poolActivityCache) expire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readings = nil
}

// background runs work that may outlive the call that started it, but not the
// client.
func (c Client) background(run func(context.Context)) {
	r := c.resources
	if r == nil {
		go run(context.Background())
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		go run(r.ctx) // Canceled, so this only reports that.
		return
	}
	r.starts.Go(func() { run(r.ctx) })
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
	data, err := c.pool.read(c, key, "", func(ctx context.Context, _ bool) ([]byte, bool, error) {
		ctx, cancel := context.WithTimeout(ctx, poolObservationTimeout+time.Second)
		defer cancel()
		observed, err := c.Activities(ctx, query)
		if err != nil {
			return nil, false, err
		}
		return model.JSON(observed), true, nil
	})(ctx)
	if err == nil {
		err = json.Unmarshal(data, &snapshot)
	}
	return snapshot, err
}

// observedMachines returns a reading of each online machine. One without an
// answer yet is unavailable.
func (c Client) observedMachines(ctx context.Context, peer *transport.Peer, recent int, scope string, machines []model.NodeActivitySnapshot) model.PoolActivitySnapshot {
	c.pool.mu.Lock()
	for i := range c.pool.slots {
		if c.pool.slots[i] == nil {
			c.pool.slots[i] = make(chan struct{}, poolObservationLimit)
		}
	}
	slots := c.pool.slots
	c.pool.mu.Unlock()
	key := fmt.Sprintf("%s\x00%d", scope, recent)
	reads := make([]func(context.Context) ([]byte, error), len(machines))
	for i, machine := range machines {
		if !machine.Online {
			continue
		}
		reads[i] = c.pool.read(c, key, machine.ID, func(ctx context.Context, silent bool) ([]byte, bool, error) {
			// The deadline of the machine starts once it is asked.
			slot := slots[0]
			if silent {
				slot = slots[1]
			}
			snapshot := model.NodeActivitySnapshot{ID: machine.ID, Online: true}
			select {
			case slot <- struct{}{}:
				observePeer(ctx, peer, recent, &snapshot)
				<-slot
			case <-ctx.Done():
				unobserved(&snapshot, ctx.Err())
			}
			return model.JSON(snapshot), snapshot.Status == "ready", nil
		})
	}
	var pool model.PoolActivitySnapshot
	for i, read := range reads {
		if read == nil {
			continue
		}
		snapshot := model.NodeActivitySnapshot{ID: machines[i].ID, Online: true}
		data, err := read(ctx)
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
