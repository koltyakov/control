package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/screen"
	"github.com/koltyakov/control/internal/transport"
)

const maxForwards = 32
const maxForwardConnections = 128
const DefaultProxyConnections = 256
const MaxProxyConnections = 384

type ForwardSpec struct {
	Node    string `json:"node"`
	Address string `json:"address"`
	Listen  string `json:"listen,omitempty"`
	Reverse bool   `json:"reverse,omitempty"`
	// SOCKS reads each socket's destination from a SOCKS5 CONNECT request
	// instead of Address. AllowNonLoopback opts in to an open proxy listener.
	SOCKS            bool `json:"socks,omitempty"`
	HTTPSProxy       bool `json:"httpsProxy,omitempty"`
	Screen           bool `json:"screen,omitempty"` // Serves the node's live screen; see screenView.
	AllowNonLoopback bool `json:"allowNonLoopback,omitempty"`
	MaxConnections   int  `json:"maxConnections,omitempty"` // Browser proxies only; zero selects the default.
}

type ForwardInfo struct {
	ID                 string `json:"id"`
	Node               string `json:"node"`
	NodeID             string `json:"nodeId,omitempty"`
	Address            string `json:"address,omitempty"`
	Listen             string `json:"listen"`
	Reverse            bool   `json:"reverse,omitempty"`
	SOCKS              bool   `json:"socks,omitempty"`
	HTTPSProxy         bool   `json:"httpsProxy,omitempty"`
	ProxyURL           string `json:"proxyUrl,omitempty"`
	ProxySPKI          string `json:"proxySpki,omitempty"`
	Screen             bool   `json:"screen,omitempty"`
	URL                string `json:"url,omitempty"` // Opens the screen; it admits any browser on this host.
	Active             int    `json:"activeConnections"`
	ConnectionLimit    int    `json:"connectionLimit,omitempty"`
	WaitingConnections int    `json:"waitingConnections,omitempty"`
	CapacityRejections uint64 `json:"capacityRejections"`
	LastError          string `json:"lastError,omitempty"`
}

type resources struct {
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	closed   bool
	forwards map[string]*Forward
	finished []string
	starting int
	starts   sync.WaitGroup
	done     chan struct{}
}

func newResources(ctx context.Context) *resources {
	ctx, cancel := context.WithCancel(ctx)
	r := &resources{ctx: ctx, cancel: cancel, forwards: map[string]*Forward{}, done: make(chan struct{})}
	context.AfterFunc(ctx, r.close)
	return r
}

func (r *resources) close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		<-r.done
		return
	}
	r.closed = true
	r.cancel()
	fs := make([]*Forward, 0, len(r.forwards))
	for _, f := range r.forwards {
		fs = append(fs, f)
	}
	r.mu.Unlock()
	for _, f := range fs {
		f.Close()
	}
	r.starts.Wait()
	close(r.done)
}

type Forward struct {
	info        ForwardInfo
	expired     func() bool // If set and true, ends the forward instead of accepting a socket.
	ctx         context.Context
	cancel      context.CancelFunc
	listener    net.Listener
	mu          sync.Mutex
	connections map[net.Conn]net.Conn
	socksSlots  chan struct{} // When non-nil, connections also includes bounded SOCKS waiters.
	httpsProxy  *httpsForwardProxy
	screen      *screenView
	wg          sync.WaitGroup
	done        chan struct{}
	once        sync.Once
	retire      func()
}

func (f *Forward) Info() ForwardInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	info := f.info
	info.Active = len(f.connections)
	if f.socksSlots != nil {
		info.Active = len(f.socksSlots)
		info.WaitingConnections = len(f.connections) - info.Active
	}
	if f.httpsProxy != nil {
		info.Active = len(f.httpsProxy.slots)
		info.WaitingConnections = len(f.httpsProxy.waiters)
	}
	return info
}

func (f *Forward) Done() <-chan struct{} { return f.done }

func (f *Forward) closeConnections() {
	_ = f.listener.Close()
	if f.httpsProxy != nil {
		_ = f.httpsProxy.server.Close()
	}
	if f.screen != nil {
		f.screen.close()
	}
	f.mu.Lock()
	connections := make([]net.Conn, 0, 2*len(f.connections))
	for local, remote := range f.connections {
		connections = append(connections, local)
		if remote != nil {
			connections = append(connections, remote)
		}
	}
	f.mu.Unlock()
	for _, conn := range connections {
		transport.Reset(conn)
	}
}

func (f *Forward) Close() {
	f.once.Do(func() {
		f.cancel()
		f.closeConnections()
		f.wg.Wait()
		if f.screen != nil {
			f.screen.wait()
		}
		if f.retire != nil {
			f.retire()
		}
		close(f.done)
	})
}

// forwardMachine resolves target in the directory without connecting to it, so
// that a forward can start while its machine is offline.
func (c Client) forwardMachine(ctx context.Context, target string) (id string, instructionOnly bool, err error) {
	peer, err := c.backend(ctx)
	if err != nil {
		return "", false, err
	}
	if peer != nil {
		destination, err := peer.Lookup(ctx, target)
		return destination.ID, destination.InstructionOnly, err
	}
	data, err := c.Machines(ctx, MachineQuery{Node: target, Compact: true})
	if err != nil {
		return "", false, err
	}
	var machines []machineSummary
	if err := json.Unmarshal(data, &machines); err != nil {
		return "", false, err
	}
	if len(machines) != 1 {
		return "", false, fmt.Errorf("%d machines are named %q", len(machines), target)
	}
	return machines[0].ID, machines[0].InstructionOnly, nil
}

func (c Client) StartForward(ctx context.Context, spec ForwardSpec) (*Forward, error) {
	return c.startForward(ctx, spec, nil)
}

func (c Client) startForward(ctx context.Context, spec ForwardSpec, expired func() bool) (_ *Forward, err error) {
	// Only a reverse forward asks the machine for anything before it exists.
	asked := false
	defer func() {
		if !asked {
			err = unsent(err)
		}
	}()
	if c.resources == nil {
		return nil, errors.New("forwarding requires a client lifetime; use WithLifetime and Close")
	}
	if spec.Node == "" {
		return nil, errors.New("forwarding requires a target machine")
	}
	switch {
	case spec.SOCKS && spec.HTTPSProxy:
		return nil, errors.New("socks and httpsProxy are mutually exclusive")
	case spec.Screen && (spec.SOCKS || spec.HTTPSProxy):
		return nil, errors.New("screen and browser proxies are mutually exclusive")
	case spec.Screen:
		if err := validateScreenForward(spec); err != nil {
			return nil, err
		}
	case spec.SOCKS:
		if err := validateSOCKSForward(spec); err != nil {
			return nil, err
		}
	case spec.HTTPSProxy:
		if err := validateHTTPSForward(spec); err != nil {
			return nil, err
		}
	case spec.MaxConnections != 0:
		return nil, errors.New("maxConnections applies only to browser proxies")
	case spec.AllowNonLoopback:
		return nil, errors.New("allowNonLoopback applies only to SOCKS forwards")
	default:
		if _, _, err := net.SplitHostPort(spec.Address); err != nil {
			return nil, fmt.Errorf("destination address: %w", err)
		}
	}
	// Select the backend before publishing a local port. Never create a dummy
	// remote TCP connection just to probe readiness or replay a failed stream.
	peer, err := c.backend(ctx)
	if err != nil {
		return nil, err
	}
	if spec.Screen && peer == nil {
		return nil, errScreenAccount
	}
	// Resolve the name once. A machine that takes it over later must not receive
	// this forward's sockets. A reverse forward holds one stream to its machine.
	var machineID string
	if !spec.Reverse {
		var instructionOnly bool
		var err error
		if machineID, instructionOnly, err = c.forwardMachine(ctx, spec.Node); err != nil {
			return nil, err
		}
		// openProxyPeerTCP repeats this check for every destination socket.
		if instructionOnly && (spec.SOCKS || spec.HTTPSProxy) {
			return nil, errProxyInstructionOnly
		}
	}
	if spec.Listen == "" {
		spec.Listen = "127.0.0.1:0"
	}
	r := c.resources
	r.mu.Lock()
	if r.closed || r.ctx.Err() != nil {
		r.mu.Unlock()
		return nil, errors.New("client is closed")
	}
	if len(r.forwards)+r.starting >= maxForwards {
		r.mu.Unlock()
		return nil, errors.New("port forward limit reached")
	}
	r.starting++
	r.starts.Add(1)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.starting--
		r.mu.Unlock()
		r.starts.Done()
	}()
	forwardCtx, cancel := context.WithCancel(r.ctx)
	var listener net.Listener
	if spec.Reverse {
		asked = true
		// Request cancellation may abort setup, but not the established forward.
		// The remote listener receives only the process lifetime's deadline.
		stop := context.AfterFunc(ctx, cancel)
		listener, err = c.reverseListener(forwardCtx, spec.Node, spec.Listen)
		stop()
	} else {
		listener, err = net.Listen("tcp", spec.Listen)
		if err == nil && (spec.HTTPSProxy || spec.Screen || spec.SOCKS && !spec.AllowNonLoopback) && !loopbackListener(listener.Addr()) {
			_ = listener.Close()
			err = errSOCKSNonLoopback
			if spec.HTTPSProxy {
				err = errHTTPSProxyNonLoopback
			} else if spec.Screen {
				err = errScreenNonLoopback
			}
		}
	}
	if err != nil {
		cancel()
		return nil, err
	}
	var certificate tls.Certificate
	var pin string
	if spec.HTTPSProxy {
		certificate, pin, err = newHTTPSProxyCertificate(listener.Addr().(*net.TCPAddr).IP)
		if err != nil {
			_ = listener.Close()
			cancel()
			return nil, err
		}
	}
	var view *screenView
	if spec.Screen {
		asked = true
		view = newScreenView(forwardCtx, listener.Addr(), func(ctx context.Context, request screen.OpenRequest) (net.Conn, json.RawMessage, error) {
			return c.openScreen(ctx, peer, machineID, request)
		})
		// Report a missing or stopped screen host now, not in the browser.
		if _, err := view.signIn(ctx); err != nil {
			_ = listener.Close()
			cancel()
			return nil, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || forwardCtx.Err() != nil {
		_ = listener.Close()
		cancel()
		return nil, errors.New("client closed during forward setup")
	}
	f := &Forward{expired: expired, ctx: forwardCtx, cancel: cancel, listener: listener, connections: map[net.Conn]net.Conn{}, done: make(chan struct{}),
		info: ForwardInfo{ID: identity.NewID(), Node: spec.Node, NodeID: machineID, Address: spec.Address, Listen: listener.Addr().String(), Reverse: spec.Reverse, SOCKS: spec.SOCKS}}
	if spec.SOCKS || spec.HTTPSProxy {
		limit := spec.MaxConnections
		if limit == 0 {
			limit = DefaultProxyConnections
		}
		f.info.ConnectionLimit = limit
		if spec.SOCKS {
			f.socksSlots = make(chan struct{}, limit)
		} else {
			f.info.HTTPSProxy = true
			f.info.ProxyURL = "https://" + f.info.Listen
			f.info.ProxySPKI = pin
			f.httpsProxy = newHTTPSForwardProxy(c, f, limit, certificate)
		}
	}
	if view != nil {
		f.screen, view.failed = view, f.recordError
		f.info.Screen, f.info.URL = true, view.url()
		view.server.ConnState = func(conn net.Conn, state http.ConnState) {
			f.trackHTTPConn(conn, state, screenConnections, "screen view connection limit reached")
		}
	}
	r.forwards[f.info.ID] = f
	f.retire = func() {
		r.mu.Lock()
		delete(r.forwards, f.info.ID)
		if !r.closed {
			if len(r.finished) == maxForwards {
				r.finished = r.finished[1:]
			}
			r.finished = append(r.finished, f.info.ID)
		}
		r.mu.Unlock()
	}
	f.wg.Add(1)
	switch {
	case f.httpsProxy != nil:
		go f.serveHTTPSProxy()
	case f.screen != nil:
		go f.serveScreen()
	default:
		go f.serve(c)
	}
	return f, nil
}

func (f *Forward) serveScreen() {
	defer f.wg.Done()
	defer func() { go f.Close() }()
	err := f.screen.server.Serve(f.listener)
	if err != nil && f.ctx.Err() == nil && !errors.Is(err, http.ErrServerClosed) {
		f.recordError(err)
	}
	f.cancel()
}

func (f *Forward) serve(c Client) {
	defer f.wg.Done()
	defer func() { go f.Close() }()
	stop := context.AfterFunc(f.ctx, f.closeConnections)
	defer stop()
	var backoff time.Duration
	for {
		local, err := f.listener.Accept()
		if err != nil {
			if f.ctx.Err() == nil {
				f.mu.Lock()
				f.info.LastError = err.Error()
				f.mu.Unlock()
				// A local listener survives errors such as descriptor
				// exhaustion, so one failed accept must not end the forward. A
				// remote listener reports only the loss of its session.
				if !f.info.Reverse && !errors.Is(err, net.ErrClosed) {
					backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
					select {
					case <-f.ctx.Done():
					case <-time.After(backoff):
						continue
					}
				}
			}
			f.cancel()
			return
		}
		backoff = 0
		expired := f.expired != nil && f.expired()
		f.mu.Lock()
		if expired || f.ctx.Err() != nil {
			f.mu.Unlock()
			_ = local.Close()
			return
		}
		admitted := false
		switch {
		case f.socksSlots != nil:
			select {
			case f.socksSlots <- struct{}{}:
				admitted = true
			default:
				if len(f.connections) >= cap(f.socksSlots)+socksWaiters {
					f.info.CapacityRejections++
					f.info.LastError = "SOCKS connection limit reached and wait queue full"
					f.mu.Unlock()
					// One bounded reply path in the accept loop avoids spawning
					// unbounded additional handshakes during an overflow.
					if _, err := socksHandshake(local, socksOverflowTimeout); err == nil {
						writeSOCKSCapacityReply(local)
					}
					_ = local.Close()
					continue
				}
			}
		case len(f.connections) >= maxForwardConnections:
			f.info.LastError = "forward connection limit reached or closing"
			f.mu.Unlock()
			_ = local.Close()
			continue
		}
		f.connections[local] = nil
		f.wg.Add(1)
		f.mu.Unlock()
		if f.info.SOCKS {
			go f.bridgeSOCKS(c, local, admitted)
		} else {
			go f.bridge(c, local)
		}
	}
}

func (f *Forward) bridge(c Client, local net.Conn) {
	defer f.wg.Done()
	defer func() {
		_ = local.Close()
		f.mu.Lock()
		delete(f.connections, local)
		f.mu.Unlock()
	}()
	var remote net.Conn
	var err error
	if f.info.Reverse {
		remote, err = (&net.Dialer{Timeout: 10 * time.Second}).DialContext(f.ctx, "tcp", f.info.Address)
	} else {
		remote, err = c.Tunnel(f.ctx, f.info.NodeID, f.info.Address)
	}
	if err != nil {
		f.mu.Lock()
		message := err.Error()
		if len(message) > 512 {
			message = message[:512]
		}
		f.info.LastError = message
		f.mu.Unlock()
		return
	}
	f.mu.Lock()
	f.connections[local] = remote
	f.mu.Unlock()
	defer func() { _ = remote.Close() }()
	transport.Bridge(f.ctx, local, remote)
}

func (c Client) Forwards() []ForwardInfo {
	infos := []ForwardInfo{}
	if c.resources == nil {
		return infos
	}
	c.resources.mu.Lock()
	defer c.resources.mu.Unlock()
	for _, f := range c.resources.forwards {
		infos = append(infos, f.Info())
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
	return infos
}

func (c Client) StopForward(id string) error {
	if c.resources == nil {
		return unsent(errors.New("port forward not found in this process"))
	}
	r := c.resources
	r.mu.Lock()
	f := r.forwards[id]
	if f == nil {
		if index := slices.Index(r.finished, id); index >= 0 {
			r.finished = slices.Delete(r.finished, index, index+1)
			r.mu.Unlock()
			return nil
		}
	}
	r.mu.Unlock()
	if f == nil {
		return unsent(errors.New("port forward not found in this process"))
	}
	f.Close()
	r.mu.Lock()
	delete(r.forwards, id)
	if index := slices.Index(r.finished, id); index >= 0 {
		r.finished = slices.Delete(r.finished, index, index+1)
	}
	r.mu.Unlock()
	return nil
}
