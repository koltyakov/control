package client

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
	"github.com/koltyakov/control/internal/transport"
)

// tunnelExpiryCheck bounds how long a tunnel that expired while the host slept
// keeps its sockets after it wakes. It accepts no new ones by then.
const tunnelExpiryCheck = 5 * time.Second

type retainedTunnel struct {
	info    PersistentTunnelInfo // Protected by tunnelService.mu.
	forward *Forward
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
}

type tunnelService struct {
	ctx     context.Context
	cancel  context.CancelFunc
	dir     string
	cfg     StandaloneConfig
	mu      sync.Mutex
	entries map[string]*retainedTunnel
	wg      sync.WaitGroup
	// expiryWake re-arms the expiry timer after a tunnel is added.
	expiryWake chan struct{}
	// shared is the account client of every running tunnel; see client.
	shared  *Client
	running int
}

// RunTunnelService owns the retained listeners independently of CLI/MCP processes.
// It must run under a user service manager for host-login and crash recovery.
// Peer options apply only to this invocation, never to the saved profile.
func RunTunnelService(ctx context.Context, dir string, peerOptions ...transport.Options) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	lock := flock.New(filepath.Join(dir, "service.lock"))
	defer func() { _ = lock.Close() }()
	held, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !held {
		return errors.New("tunnel service is already running")
	}
	endpointPath := filepath.Join(dir, "endpoint.json")
	// Keep the endpoint until owned forwards have finished shutting down.
	defer func() { _ = os.Remove(endpointPath) }()
	var cfg StandaloneConfig
	if err = store.Read(filepath.Join(dir, "service.json"), &cfg); err != nil {
		return err
	}
	if !cfg.AccountRouting || cfg.Gateway.URL == "" || cfg.Gateway.Key == "" || cfg.StateDir == "" || filepath.Base(dir) != tunnelScope(cfg) {
		return errors.New("invalid tunnel service profile")
	}
	cfg.PeerOptions = peerOptions
	m, err := newTunnelService(ctx, dir, cfg)
	if err != nil {
		return err
	}
	defer m.close()
	listener, err := m.listenEndpoint(net.Listen)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	endpoint := tunnelEndpoint{Address: listener.Addr().String(), Token: identity.NewID() + identity.NewID(), PID: os.Getpid()}
	if err = store.Write(endpointPath, endpoint); err != nil {
		return err
	}
	server := &http.Server{Handler: m.handler(endpoint.Token), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		BaseContext: func(net.Listener) context.Context { return m.ctx }}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	err = server.Serve(listener)
	_ = server.Close()
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Retained local forwards may not have rebound yet during startup. Keep the
// ephemeral management listener from taking one of their fixed ports.
func (m *tunnelService) listenEndpoint(listen func(string, string) (net.Listener, error)) (net.Listener, error) {
	m.mu.Lock()
	reserved := map[string]bool{}
	for _, entry := range m.entries {
		if !entry.info.Reverse {
			_, port, _ := net.SplitHostPort(entry.info.Listen)
			reserved[port] = true
		}
	}
	m.mu.Unlock()
	var held []net.Listener
	defer func() {
		for _, listener := range held {
			_ = listener.Close()
		}
	}()
	// Holding rejected candidates prevents the kernel from picking them again.
	for range len(reserved) + 1 {
		listener, err := listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		_, port, _ := net.SplitHostPort(listener.Addr().String())
		if !reserved[port] {
			return listener, nil
		}
		held = append(held, listener)
	}
	return nil, errors.New("could not allocate tunnel service endpoint outside retained ports")
}

func newTunnelService(ctx context.Context, dir string, cfg StandaloneConfig) (*tunnelService, error) {
	ctx, cancel := context.WithCancel(ctx)
	m := &tunnelService{ctx: ctx, cancel: cancel, dir: dir, cfg: cfg, entries: map[string]*retainedTunnel{}, expiryWake: make(chan struct{}, 1)}
	var infos []PersistentTunnelInfo
	if err := store.Read(filepath.Join(dir, "tunnels.json"), &infos); err != nil && !os.IsNotExist(err) {
		cancel()
		return nil, err
	}
	if len(infos) > maxForwards {
		cancel()
		return nil, errors.New("too many retained tunnels")
	}
	for _, info := range infos {
		if err := validatePersistentTunnel(info.PersistentTunnelSpec); err != nil || len(info.NodeID) != 64 || info.Created.IsZero() || m.entries[info.ID] != nil {
			cancel()
			return nil, errors.New("invalid retained tunnel state")
		}
		m.entries[info.ID] = m.entry(info)
	}
	m.mu.Lock()
	for _, entry := range m.entries {
		m.startLocked(entry)
	}
	m.mu.Unlock()
	m.wg.Add(1)
	go m.expire()
	return m, nil
}

func (m *tunnelService) entry(info PersistentTunnelInfo) *retainedTunnel {
	ctx, cancel := context.WithCancel(m.ctx)
	if !info.Expires.IsZero() {
		cancel()
		ctx, cancel = context.WithDeadline(m.ctx, info.Expires)
	}
	info.State, info.LastError, info.Active = "starting", "", 0
	return &retainedTunnel{info: info, ctx: ctx, cancel: cancel, done: make(chan struct{})}
}

func (m *tunnelService) startLocked(e *retainedTunnel) {
	m.running++
	m.wg.Go(func() {
		m.run(e)
		close(e.done)
		m.release()
	})
}

// release closes the account client when no tunnel uses it any more, so an
// empty service holds no gateway connection. The next tunnel opens a new one.
func (m *tunnelService) release() {
	m.mu.Lock()
	m.running--
	var idle *Client
	if m.running == 0 {
		idle, m.shared = m.shared, nil
	}
	m.mu.Unlock()
	if idle != nil {
		_ = idle.Close()
	}
}

func (m *tunnelService) close() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.wg.Wait() // The last tunnel to stop closes the shared client.
}

// client returns the service's one account client. Every retained tunnel
// shares its gateway connection and transport identity instead of holding one
// of the account's client connections each. A failed backend setup is not
// cached by the client, so later attempts set it up again.
func (m *tunnelService) client() Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shared == nil {
		c := (Client{}).WithStandalone(m.ctx, m.cfg)
		m.shared = &c
	}
	return *m.shared
}

// saveLocked commits desired state before acknowledging creation or disposal.
func (m *tunnelService) saveLocked() error {
	infos := make([]PersistentTunnelInfo, 0, len(m.entries))
	for _, e := range m.entries {
		info := e.info
		info.State, info.LastError, info.Active = "", "", 0
		infos = append(infos, info)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
	return store.Write(filepath.Join(m.dir, "tunnels.json"), infos)
}

func (m *tunnelService) list() []PersistentTunnelInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	infos := []PersistentTunnelInfo{}
	for _, e := range m.entries {
		info := e.info
		if info.expired() {
			continue
		}
		if e.forward != nil {
			f := e.forward.Info()
			info.Active, info.LastError = f.Active, f.LastError
		}
		infos = append(infos, info)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
	return infos
}

func (m *tunnelService) create(ctx context.Context, spec PersistentTunnelSpec) (PersistentTunnelInfo, error) {
	if err := validatePersistentTunnel(spec); err != nil {
		return PersistentTunnelInfo{}, err
	}
	// Answer a repeated request without a gateway lookup.
	if info, done, err := m.existing(spec); done {
		return info, err
	}
	// Resolve the target without holding the lock, so list and tunnel state
	// updates are not blocked by a slow gateway. Recheck under the lock.
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var nodes []model.Node
	if err := m.cfg.Gateway.JSON(lookup, http.MethodGet, "/v1/nodes", nil, &nodes); err != nil {
		return PersistentTunnelInfo{}, err
	}
	var target model.Node
	for _, n := range nodes {
		if n.Name == spec.Node || n.ID == spec.Node {
			target = n
			break
		}
	}
	if target.ID == "" || !target.Online || target.Disabled || target.ControlPending {
		return PersistentTunnelInfo{}, errors.New("target machine is unknown, offline, disabled, or awaiting policy acknowledgement")
	}
	if !target.InstructionDelegation || !target.ClientOwners || !target.ClientSessions {
		return PersistentTunnelInfo{}, errors.New("target needs an upgrade for account-client tunnels")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if info, done, err := m.existingLocked(spec); done {
		return info, err
	}
	for _, e := range m.entries {
		if e.info.Listen == spec.Listen && e.info.Reverse == spec.Reverse && (!spec.Reverse || e.info.NodeID == target.ID) {
			return PersistentTunnelInfo{}, errors.New("another retained tunnel already uses that listener")
		}
	}
	info := PersistentTunnelInfo{PersistentTunnelSpec: spec, NodeID: target.ID, Created: time.Now().UTC()}
	if spec.TTLSeconds > 0 {
		info.Expires = info.Created.Add(time.Duration(spec.TTLSeconds) * time.Second)
	}
	e := m.entry(info)
	m.entries[spec.ID] = e
	select {
	case m.expiryWake <- struct{}{}:
	default:
	}
	if err := m.saveLocked(); err != nil {
		delete(m.entries, spec.ID)
		e.cancel()
		return PersistentTunnelInfo{}, err
	}
	m.startLocked(e)
	return e.info, nil
}

// existing reports a stopping service, an identical retained tunnel, a
// conflicting ID or a full table. done is false when creation may proceed.
func (m *tunnelService) existing(spec PersistentTunnelSpec) (PersistentTunnelInfo, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.existingLocked(spec)
}

func (m *tunnelService) existingLocked(spec PersistentTunnelSpec) (PersistentTunnelInfo, bool, error) {
	if m.ctx.Err() != nil {
		return PersistentTunnelInfo{}, true, errors.New("tunnel service is stopping")
	}
	if e := m.entries[spec.ID]; e != nil {
		if e.info.PersistentTunnelSpec != spec {
			return PersistentTunnelInfo{}, true, errors.New("tunnel ID already has a different specification")
		}
		if e.info.expired() {
			return PersistentTunnelInfo{}, true, errors.New("tunnel with this ID has expired and is being removed; start it again to create a new one")
		}
		return e.info, true, nil
	}
	if len(m.entries) >= maxForwards {
		return PersistentTunnelInfo{}, true, errors.New("retained tunnel limit reached")
	}
	return PersistentTunnelInfo{}, false, nil
}

func (m *tunnelService) dispose(id string) error {
	return m.disposeEntry(id, nil)
}

func (m *tunnelService) disposeEntry(id string, expected *retainedTunnel) error {
	m.mu.Lock()
	e := m.entries[id]
	if e == nil || (expected != nil && e != expected) {
		m.mu.Unlock()
		return nil
	}
	delete(m.entries, id)
	if err := m.saveLocked(); err != nil {
		m.entries[id] = e
		m.mu.Unlock()
		return err
	}
	e.cancel()
	m.mu.Unlock()
	<-e.done
	return nil
}

// expire removes tunnels whose TTL has passed. It looks at the clock now and
// then, since a timer for the whole TTL is late by the time the host slept.
// Tunnels without a TTL need no timer at all.
func (m *tunnelService) expire() {
	defer m.wg.Done()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		m.mu.Lock()
		var next time.Time
		for _, e := range m.entries {
			if expires := e.info.Expires; !expires.IsZero() && (next.IsZero() || expires.Before(next)) {
				next = expires
			}
		}
		m.mu.Unlock()
		var due <-chan time.Time
		if !next.IsZero() {
			// A past deadline means the last disposal failed; retry each second.
			wait := min(time.Until(next), tunnelExpiryCheck)
			if wait <= 0 {
				wait = time.Second
			}
			timer.Reset(wait)
			due = timer.C
		}
		select {
		case <-m.ctx.Done():
			return
		case <-m.expiryWake:
			timer.Stop()
		case <-due:
			m.mu.Lock()
			expired := map[string]*retainedTunnel{}
			for id, e := range m.entries {
				if e.info.expired() {
					expired[id] = e
				}
			}
			m.mu.Unlock()
			for id, entry := range expired {
				entry.cancel() // Its deadline may be late too, and the write may fail.
				// A concurrently disposed/recreated ID must not expire its replacement.
				_ = m.disposeEntry(id, entry) // Failed writes retry.
			}
		}
	}
}

func (m *tunnelService) run(e *retainedTunnel) {
	expired := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return e.info.expired()
	}
	delay := time.Second
	for e.ctx.Err() == nil && !expired() {
		// The target is an immutable ID, never a replacement using the same name.
		c := m.client()
		setup, cancel := context.WithTimeout(e.ctx, 15*time.Second)
		var description struct{ ID string }
		// The identity check needs no runbook catalog.
		err := c.call(setup, e.info.NodeID, "node.describe", map[string]any{}, &description)
		var forward *Forward
		if err == nil && description.ID != e.info.NodeID {
			err = errors.New("tunnel target identity changed")
		}
		if err == nil {
			spec := e.info.ForwardSpec
			spec.Node = e.info.NodeID
			forward, err = c.startForward(setup, spec, expired)
		}
		cancel()
		if err == nil {
			m.mu.Lock()
			e.forward, e.info.State, e.info.LastError = forward, "active", ""
			m.mu.Unlock()
			select {
			case <-e.ctx.Done():
			case <-forward.Done():
			}
			forward.Close()
			err = errors.New("listener disconnected; restoring for new connections")
			delay = time.Second
		}
		m.mu.Lock()
		e.forward, e.info.State = nil, "retrying"
		if err != nil {
			message := err.Error()
			if len(message) > 512 {
				message = message[:512]
			}
			e.info.LastError = message
		}
		m.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-e.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(30*time.Second, delay*2)
	}
}

func (m *tunnelService) handler(token string) http.Handler {
	slots := make(chan struct{}, 32)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "tunnel management request limit reached", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		var err error
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			result = map[string]bool{"ready": true}
		case r.Method == http.MethodGet && r.URL.Path == "/tunnels":
			result = m.list()
		case r.Method == http.MethodPost && r.URL.Path == "/tunnels":
			var spec PersistentTunnelSpec
			d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
			d.DisallowUnknownFields()
			if err = d.Decode(&spec); err == nil {
				result, err = m.create(r.Context(), spec)
			}
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/tunnels/"):
			err = m.dispose(strings.TrimPrefix(r.URL.Path, "/tunnels/"))
			result = map[string]bool{"disposed": err == nil}
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, fmt.Sprint(err), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(result)
	})
}
