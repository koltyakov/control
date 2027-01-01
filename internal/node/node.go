// Package node implements the enrolled execution service. A node can coordinate
// work as an orchestrator and execute requested work as a worker. These are roles
// within an operation, not distinct runtime types. AI agents are optional providers.
package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/clipboard"
	"github.com/koltyakov/control/internal/gatewayroute"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/processutil"
	"github.com/koltyakov/control/internal/runbooks"
	"github.com/koltyakov/control/internal/screen"
	"github.com/koltyakov/control/internal/store"
	"github.com/koltyakov/control/internal/system"
	"github.com/koltyakov/control/internal/transport"
	"github.com/koltyakov/control/internal/update"
	"github.com/koltyakov/control/internal/upload"
	"github.com/koltyakov/control/internal/wire"
	"github.com/koltyakov/control/internal/wol"
	"github.com/koltyakov/control/internal/workgate"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Execution struct {
	Dir   string
	Log   io.Writer
	Owner string
}

// Providers share this interface whether built in or backed by a subprocess.
type Provider interface {
	Capability() model.Capability
	Run(context.Context, json.RawMessage, Execution) (any, error)
}

type provider struct {
	cap model.Capability
	run func(context.Context, json.RawMessage, Execution) (any, error)
}

func (p provider) Capability() model.Capability { return p.cap }
func (p provider) Run(ctx context.Context, args json.RawMessage, e Execution) (any, error) {
	return p.run(ctx, args, e)
}

// Node owns a machine's capabilities, tasks, artifacts, and peer connections.
type Node struct {
	Config           Config
	Identity         *identity.Identity
	Peer             *transport.Peer
	ctx              context.Context
	cancel           context.CancelFunc
	lastHealth       healthReport
	root             *os.Root
	providers        map[string]Provider
	mu               sync.Mutex
	tasks            map[string]*model.Task
	coldTasks        map[string]*coldTask
	recentTasks      []model.Activity // Newest terminal task metadata, protected by mu.
	cancels          map[string]context.CancelFunc
	notifiers        map[string]*taskNotifier
	accepting        map[string]*acceptance
	tombstones       map[string]taskTombstone
	taskIDs          map[string]string // ASCII case-folded retained and pending IDs, protected by mu.
	damagedTasks     map[string]bool   // IDs whose record was moved aside at startup; read-only afterwards.
	pruneMu          sync.Mutex
	executionPool    *providerPool
	operationsPool   *providerPool
	desktopPool      *providerPool
	inputStagingPool *providerPool
	publicationPool  *providerPool
	wg               sync.WaitGroup
	mcpMu            sync.Mutex
	mcpSessions      map[string]*mcp.ClientSession
	mcpPending       map[string]*mcpSetup
	artifactMu       sync.Mutex
	transfers        map[string]*transferLock
	artifactBudgetMu sync.Mutex
	// browserVersion remembers a compatible agent-browser executable.
	browserVersion browserVersionCache
	screenSignIn   chan struct{} // One TailRemote sign-in at a time.
	bloodDesk      *screen.BloodDesk
	// artifactMetadata caches decoded metadata for artifacts.list.
	artifactMetadata    artifactMetadataCache
	artifactUsed        int64
	artifactCharged     map[string]int64 // The parts of artifactUsed, by file name.
	artifactStaging     map[string]bool
	artifactReaders     map[string]int
	lease               *model.Lease
	leaseMu             sync.Mutex // Serializes durable lease writes.
	leasePending        bool       // A lease write is in flight outside mu.
	leaseSettled        chan struct{}
	lock                *flock.Flock
	closeOnce           sync.Once
	closeErr            error
	closed              bool
	activeInvocations   int // Synchronous providers and lease-sensitive streams.
	activityMu          sync.Mutex
	activities          map[string]*activityHandle
	recentActivities    []model.Activity
	untrackedActivities int
	system              *system.Collector
	work                *workgate.Gate
	updater             *update.Updater
	shutdown            func()
	lifecycleMu         sync.Mutex
	maintenanceMu       sync.Mutex
	startupChanging     bool // Protected by mu; maintenanceMu serializes reservation changes.
	machineState        model.MachineState
	startupPending      bool
	desktopLockPath     string
	tcpListeners        chan struct{}
	readClipboard       func(context.Context) (clipboard.Value, error)
	copyClipboard       func(context.Context, string) error
	clipboardSlots      chan struct{}
	connectionTests     chan struct{}
	sendWake            func(context.Context, string, model.Node) (int, error)
	route               gatewayroute.Route
	proxyChecks         *proxyChecks
	managedProxy        *managedProxy
	delegationMu        sync.Mutex
	delegations         map[string]*delegationState
	publications        map[string]*delegationPublication // By grant, also after it ended. Protected by delegationMu.
	// delegationWake starts the expiry sweep when the first grant arrives.
	delegationWake chan struct{}
	// fleetVault asks the gateway to admit each new peer request.
	fleetVault   fleetVaultChecks
	runbookRoots []runbooks.Root
	uploads      *upload.Manager
	events       *eventLog
	eventShares  *eventShares
	eventHints   eventAnnouncer
	// consolePositions is nil unless the fleet owner's browser may read events.
	consolePositions *consoleAnnouncer
	eventSubs        *eventSubscriptions
	eventEngine      *eventEngine
	// eventMonitors are probed by monitorRuns.
	eventMonitors  *eventMonitors
	monitorRuns    *monitorScheduler
	machineHealth  system.HealthProbe
	taskDisk       diskGuard     // Cached free space for task admission.
	stepSubmitTime time.Duration // workflowSubmitTime; tests shorten it before Start.
	// journalDirty records that a tombstone journal write failed and the file
	// may hold uncommitted or torn bytes. Protected by pruneMu. No append may
	// follow until a complete, directory-synced compaction succeeds.
	journalDirty bool
	journalExtra int // Superseded cleanup intents since compaction; under pruneMu.
	// journalAppend and journalReplace default to the store functions. Tests
	// inject per-node faults here; production never changes them after New.
	journalAppend   func(path string, data []byte) error
	journalReplace  func(path string, data []byte, mode os.FileMode) error
	writeTaskUpdate func(path string, value any) error
}

func New(cfg Config, peerOptions ...transport.Options) (*Node, error) {
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(cfg.DataDir, "node.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, errors.New("node data directory is already in use")
	}
	ready := false
	defer func() {
		if !ready {
			_ = lock.Close()
		}
	}()
	id, err := identity.Load(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(cfg.WorkDir)
	if err != nil {
		return nil, err
	}
	n := &Node{Config: cfg, Identity: id, root: root, providers: map[string]Provider{}, tasks: map[string]*model.Task{}, cancels: map[string]context.CancelFunc{}, mcpSessions: map[string]*mcp.ClientSession{}, transfers: map[string]*transferLock{}}
	n.lock = lock
	n.executionPool = newProviderPool(cfg.MaxTasks)
	n.operationsPool = newProviderPool(cfg.MaxOperations)
	// Desktop adapters serialize per user across profiles too. A separate local
	// slot keeps those lock waiters from consuming general I/O capacity.
	n.desktopPool = newProviderPool(1)
	n.inputStagingPool = newProviderPool(cfg.MaxTaskStaging)
	n.publicationPool = newProviderPool(cfg.MaxTaskPublications)
	n.notifiers = map[string]*taskNotifier{}
	n.accepting = map[string]*acceptance{}
	n.tombstones = map[string]taskTombstone{}
	n.taskIDs = map[string]string{}
	n.coldTasks = map[string]*coldTask{}
	n.journalAppend, n.journalReplace = store.Append, store.Bytes
	n.writeTaskUpdate = store.Write
	n.work = workgate.New()
	n.tcpListeners = make(chan struct{}, 32)
	n.readClipboard, n.copyClipboard = clipboard.Read, clipboard.Copy
	n.clipboardSlots = make(chan struct{}, 8)
	n.connectionTests = make(chan struct{}, 2)
	n.sendWake = wol.Send
	if n.route, err = cfg.Route(); err != nil {
		_ = root.Close()
		return nil, err
	}
	if n.managedProxy, err = newManagedProxy(cfg); err != nil {
		_ = root.Close()
		return nil, err
	}
	endpoints := cfg.ProxyEndpoints
	if n.managedProxy != nil {
		endpoints = n.managedProxy.advertisementLocked()
	}
	n.proxyChecks = newProxyChecks(endpoints, n.managedProxy)
	if n.managedProxy != nil {
		n.managedProxy.changed = n.proxyChecks.recheck
	}
	if n.proxyChecks != nil {
		n.proxyChecks.reported = func() { n.reportHealth(n.ctx) }
	}
	n.delegations = map[string]*delegationState{}
	n.publications = map[string]*delegationPublication{}
	n.delegationWake = make(chan struct{}, 1)
	n.artifactStaging, n.artifactCharged = make(map[string]bool), make(map[string]int64)
	// Crashed metadata writes leave temporary files nothing else reclaims.
	for _, dir := range []string{cfg.DataDir, filepath.Join(cfg.DataDir, "tasks"), filepath.Join(cfg.DataDir, "artifacts"), filepath.Join(cfg.DataDir, "uploads"), filepath.Join(cfg.DataDir, "events")} {
		if err := store.RemoveStaleTemps(dir, time.Hour); err != nil {
			slog.Warn("remove stale metadata temporary files", "dir", dir, "error", err)
		}
	}
	n.uploads, err = upload.New(root, cfg.WorkDir, cfg.DataDir, id.ID, upload.Limits{StagingBytes: cfg.MaxUploadStagingBytes, OwnerBytes: cfg.MaxUploadOwnerBytes, ReserveBytes: cfg.UploadReserveBytes, Retention: time.Duration(cfg.UploadRetentionHours) * time.Hour})
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if err = n.loadArtifactUsage(); err != nil {
		_ = root.Close()
		return nil, err
	}
	if err = n.loadMachineState(); err != nil {
		_ = root.Close()
		return nil, err
	}
	n.activities = map[string]*activityHandle{}
	n.system = system.New([]string{cfg.WorkDir, cfg.DataDir}, time.Duration(cfg.MetricsIntervalSeconds)*time.Second)
	// Refuse a profile change that would expose existing credentials through
	// the filesystem API. Empty installations do not need secret storage.
	if _, err = n.secretValues(); err != nil {
		_ = root.Close()
		return nil, err
	}
	if err = n.registerProviders(); err != nil {
		_ = root.Close()
		return nil, err
	}
	if err = n.loadTasks(); err != nil {
		_ = root.Close()
		return nil, err
	}
	if err = n.loadLease(); err != nil {
		_ = root.Close()
		return nil, err
	}
	n.events = openEventLog(filepath.Join(cfg.DataDir, "events", "log.jsonl"), id.ID)
	n.eventShares = openEventShares(filepath.Join(cfg.DataDir, "events", "shares.json"))
	n.eventHints.wake = make(chan struct{}, 1)
	n.eventSubs = openEventSubscriptions(filepath.Join(cfg.DataDir, "events"), id.ID)
	n.eventEngine = newEventEngine(n)
	n.eventMonitors = openEventMonitors(filepath.Join(cfg.DataDir, "events"), id.ID)
	n.eventShares.closing, n.eventSubs.closing, n.eventMonitors.closing = n.events.closing, n.events.closing, n.events.closing
	n.monitorRuns = newMonitorScheduler(n)
	n.events.committed = n.eventCommitted
	n.Peer = transport.New(transport.Config{
		Gateway: cfg.Gateway, Token: cfg.Token, Identity: id, RelayOnly: cfg.RelayOnly, ICEServers: cfg.ICEServers, Route: n.route,
		Node: model.Node{ID: id.ID, Name: cfg.Name, PublicKey: id.Public, OS: runtime.GOOS, Labels: cfg.Labels, Capabilities: n.Capabilities(), RunAs: processutil.RunAs(), InstructionOnly: cfg.InstructionOnly, GatewayWake: !cfg.InstructionOnly && accountMayCall(cfg.Allow, "network.wake"), ProxyEndpoints: advertisedProxyEndpoints(endpoints), GatewayProxy: cfg.GatewayProxy},
	}, n.handle, peerOptions...)
	n.fleetVault.enforced, n.fleetVault.check = n.Peer.FleetVaultEnforced, n.Peer.CheckFleetVault
	n.stepSubmitTime = workflowSubmitTime
	n.configureProxyManagement()
	n.configureConsoleEvents()
	if err = n.configureSecrets(); err != nil {
		_ = root.Close()
		return nil, err
	}
	ready = true
	return n, nil
}

// Register must be called before Start. The same API is used by built-ins.
func (n *Node) Register(p Provider) error {
	c := p.Capability()
	if c.Name == "" || !json.Valid(c.InputSchema) {
		return errors.New("provider requires a name and valid input schema")
	}
	if c.Name == model.ShellOpenMethod {
		return errors.New("shell.open is reserved for interactive shell streams")
	}
	if c.Name == screen.OpenMethod {
		return errors.New("screen.open is reserved for live screen streams")
	}
	if _, exists := n.providers[c.Name]; exists {
		return fmt.Errorf("duplicate capability %s", c.Name)
	}
	n.providers[c.Name] = p
	return nil
}

func (n *Node) Capabilities() []model.Capability {
	caps := make([]model.Capability, 0, len(n.providers))
	for _, p := range n.providers {
		caps = append(caps, p.Capability())
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i].Name < caps[j].Name })
	return caps
}

// SetShutdown configures local service control before Start.
func (n *Node) SetShutdown(stop func()) { n.shutdown = stop }

func (n *Node) Start(ctx context.Context) error {
	n.Peer.SetCapabilities(n.Capabilities())
	n.Peer.SetWakeHandler(n.gatewayWake)
	n.Peer.SetEventHintHandler(n.eventEngine.hint)
	n.setEventAnnouncer(n.Peer.AnnounceEvents)
	n.ctx, n.cancel = context.WithCancel(ctx)
	if n.managedProxy != nil {
		// Children depend on the listener, not on this node's work admission.
		// Restore the last durable gateway decision before reaching the gateway;
		// cancellation closes every listener and tunnel it owns.
		n.wg.Add(1)
		go func() { defer n.wg.Done(); <-n.ctx.Done(); n.managedProxy.closeAll() }()
		n.managedProxy.start(n.ctx)
	}
	// The peer transport opens before the final policy check. Keep its work
	// admission closed too, even while the local execution API is not listening.
	n.setStartupPending(true)
	if err := transport.WaitForGateway(n.ctx, "machine state", n.syncMachineState); err != nil {
		n.cancel()
		return err
	}
	initial, err := n.system.Refresh(n.ctx)
	if err != nil {
		slog.Warn("initial system sample", "error", err)
	}
	n.Peer.SetSystemInfo(initial)
	if err := n.Peer.Start(n.ctx); err != nil {
		// Unregistration may revoke the credential after the initial policy read
		// or while connection startup retries an outage. The signed policy read
		// still works after revocation and must persist retirement for uninstall.
		if n.ctx.Err() == nil {
			if stateErr := n.syncMachineState(n.ctx); stateErr != nil {
				err = errors.Join(err, stateErr)
			}
		}
		n.cancel()
		return err
	}
	// Connecting can wait through a long outage. Recheck policy before opening
	// the execution API, rather than admitting work under the pre-outage state.
	if err := transport.WaitForGateway(n.ctx, "machine state", n.syncMachineState); err != nil {
		n.cancel()
		return err
	}
	n.setStartupPending(false)
	n.wg.Add(1)
	go func() { defer n.wg.Done(); n.system.Run(n.ctx) }()
	n.wg.Add(1)
	go func() { defer n.wg.Done(); n.runHealth(n.ctx) }()
	if n.proxyChecks != nil {
		n.wg.Add(1)
		go func() { defer n.wg.Done(); n.proxyChecks.run(n.ctx, n.Config.Gateway, n.Peer.GatewayConnected()) }()
	}
	n.wg.Add(1)
	go func() { defer n.wg.Done(); n.runMachineState(n.ctx) }()
	n.wg.Add(1)
	go func() { defer n.wg.Done(); n.runDelegations(n.ctx) }()
	n.wg.Add(1)
	go func() { defer n.wg.Done(); n.runRetention(n.ctx) }()
	n.wg.Add(1)
	go func() { defer n.wg.Done(); n.eventHints.run(n.ctx) }()
	if n.consolePositions != nil {
		n.wg.Add(1)
		go func() { defer n.wg.Done(); n.consolePositions.run(n.ctx) }()
	}
	n.wg.Add(1)
	go func() { defer n.wg.Done(); n.eventEngine.run(n.ctx, n.Peer.EventsConnected()) }()
	n.wg.Add(1)
	go func() { defer n.wg.Done(); n.monitorRuns.run(n.ctx) }()
	if n.updater != nil {
		n.wg.Add(1)
		go func() { defer n.wg.Done(); n.updater.Run(n.ctx) }()
	}
	return nil
}

func (n *Node) Close() error {
	n.closeOnce.Do(func() {
		n.mu.Lock()
		n.closed = true
		n.mu.Unlock()
		if n.cancel != nil {
			n.cancel()
		}
		if n.bloodDesk != nil {
			n.bloodDesk.Stop()
		}
		n.events.close()
		_ = n.Peer.Close()
		n.wg.Wait()
		n.eventSubs.close()
		n.mcpMu.Lock()
		var sessions []*mcp.ClientSession
		for _, s := range n.mcpSessions {
			sessions = append(sessions, s)
		}
		n.mcpMu.Unlock()
		for _, s := range sessions {
			_ = s.Close()
		}
		n.closeErr = n.root.Close()
		_ = n.lock.Close()
	})
	return n.closeErr
}

func (n *Node) authorize(ctx context.Context, caller, method string) error {
	if caller != n.Identity.ID && !n.Peer.IsMember(caller) {
		return errors.New("caller is outside this fleet")
	}
	if a, ok := ctx.Value(authorityContextKey{}).(authority); ok && a.grant != nil {
		if a.grant.ctx.Err() != nil {
			return errors.New("delegation was revoked or expired")
		}
		if method == "tasks.start" || method == "tasks.get" || method == "tasks.cancel" || method == "tasks.logs" || method == "artifacts.grant" || method == a.grant.grant.Method {
			return nil
		}
		var spec model.TaskSpec
		if (a.grant.grant.Method == "tasks.start" || a.grant.grant.Method == model.TaskCheckMethod) && json.Unmarshal(a.grant.grant.Params, &spec) == nil && method == spec.Capability {
			return nil
		}
		if capability, err := standingCapability(a.grant.grant.Method, a.grant.grant.Params); err == nil && capability != "" && method == capability {
			return nil
		}
		return errors.New("method is outside delegated instruction")
	}
	if caller == n.Identity.ID {
		return nil
	}
	if method == model.TaskCheckMethod {
		// A preflight requires exactly the authority of the submission it checks.
		method = "tasks.start"
	}
	peer, err := n.lookupCaller(ctx, caller)
	if err != nil {
		return err
	}
	if method == model.EventsRead && eventReader(caller, peer) {
		// A live share is the destination's standing permission for exactly
		// this read, like an artifact grant, so allow rules do not apply.
		_, err := n.sharedEventAccess(ctx, caller)
		return err
	}
	if !discoveryMethod(method) && !peer.ExecutionAuthority {
		return errors.New("worker credentials permit discovery only; execution requires orchestrator delegation")
	}
	if n.Config.Allow == nil {
		return nil
	}
	patterns := append([]string{}, n.Config.Allow[caller]...)
	owner := n.Peer.Owner(caller)
	if owner != caller {
		patterns = append(patterns, n.Config.Allow[owner]...)
	}
	patterns = append(patterns, n.Config.Allow["*"]...)
	if peer.ExecutionAuthority {
		patterns = append(patterns, n.Config.Allow["@orchestrator"]...)
	}
	patterns = append(patterns, n.Config.Allow[peer.Name]...)
	for _, pattern := range patterns {
		if ok, _ := path.Match(pattern, method); ok {
			return nil
		}
	}
	return fmt.Errorf("caller is not authorized for %s", method)
}

func (n *Node) handle(caller string, conn net.Conn) {
	rawConn := conn
	// This check also precedes streaming artifacts and their grant bypass.
	if !n.Peer.IsMember(caller) {
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	var request model.Request
	if err := readFrame(conn, &request); err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	ctx := n.ctx
	deadline := request.Deadline
	if deadline.IsZero() || deadline.After(time.Now().Add(24*time.Hour)) {
		deadline = time.Now().Add(24 * time.Hour)
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	defer stop()
	if request.Version != model.Version {
		_ = writeFrame(conn, model.ErrorResponse(n.refusedRequest(request.Method, request.Params, errors.New("unsupported protocol version"))))
		return
	}
	// Grants and fleet vault decisions compare the canonical form, so the
	// handlers must decode that same form. Duplicate keys, for example, merge
	// into a map when decoded directly but not when canonicalized.
	if len(request.Params) != 0 {
		params, err := model.CanonicalJSON(request.Params)
		if err != nil {
			_ = writeFrame(conn, model.ErrorResponse(n.refusedRequest(request.Method, request.Params, fmt.Errorf("invalid parameters: %w", err))))
			return
		}
		request.Params = params
	}
	authorityCtx, release, err := n.acceptAuthority(ctx, caller, request)
	if err != nil {
		_ = writeFrame(conn, model.ErrorResponse(err))
		return
	}
	defer release()
	ctx = authorityCtx
	stopAuthority := context.AfterFunc(ctx, func() { _ = rawConn.SetDeadline(time.Now()); _ = rawConn.Close() })
	defer stopAuthority()
	// Reverse listeners contain a nested multiplexer with its own keepalives.
	// Count only forwarded socket bytes in serveTCPListener, not that framing.
	if a, ok := ctx.Value(authorityContextKey{}).(authority); ok && a.grant != nil && request.Method != "tcp.listen" {
		conn = &delegationConn{Conn: conn, node: n, state: a.grant}
	}
	if request.Method == model.ConnectionOpenMethod {
		n.serveConnectionTest(ctx, caller, conn, request.Params)
		return
	}
	if request.Method == "artifacts.open" {
		n.serveArtifact(ctx, caller, conn, request.Params)
		return
	}
	if request.Method == upload.OpenMethod {
		n.serveUpload(ctx, caller, conn, request.Params)
		return
	}
	if request.Method == clipboard.OpenMethod || request.Method == clipboard.PasteMethod {
		n.serveClipboard(ctx, caller, conn, request.Method, request.Params)
		return
	}
	if request.Method == "tcp.open" {
		n.serveTCP(ctx, caller, conn, request.Params)
		return
	}
	if request.Method == screen.OpenMethod {
		n.serveScreen(ctx, caller, conn, request.Params)
		return
	}
	if request.Method == "tcp.listen" {
		n.serveTCPListener(ctx, caller, conn, request.Params)
		return
	}
	if request.Method == model.ShellOpenMethod {
		n.serveShell(ctx, caller, conn, request.Params)
		return
	}
	if request.Method == "tasks.logs" {
		var q struct {
			Follow bool `json:"follow"`
		}
		if json.Unmarshal(request.Params, &q) == nil && q.Follow {
			n.serveTaskLogs(ctx, caller, conn, request.Params)
			return
		}
	}
	// A normal RPC has no client payload after the frame. EOF cancels its
	// synchronous provider without affecting separately accepted durable tasks.
	go func() { var b [1]byte; _, _ = conn.Read(b[:]); cancel() }()
	result, receipt, err := n.dispatchWithReceipt(ctx, caller, request.Method, request.Params)
	response := model.Response{}
	if err != nil {
		response = model.ErrorResponse(err)
	} else {
		response.Result = model.JSON(result)
	}
	if receipt != nil && len(request.SubmissionID) == 32 {
		copy := *receipt
		copy.ID = request.SubmissionID
		response.Submission = &copy
	}
	if writeErr := wire.WriteResponse(conn, response); writeErr != nil {
		slog.Debug("peer response", "method", request.Method, "error", writeErr)
	}
	slog.Debug("peer request", "caller", caller, "method", request.Method, "error", err)
}

func (n *Node) open(ctx context.Context, target, method string, params any) (net.Conn, json.RawMessage, error) {
	return n.Peer.OpenRPC(ctx, target, method, params)
}

func (n *Node) Call(ctx context.Context, target, method string, params any, result any) error {
	_, err := n.callWithReceipt(ctx, target, method, params, result)
	return err
}

func (n *Node) callWithReceipt(ctx context.Context, target, method string, params any, result any) (*model.TaskSubmissionReceipt, error) {
	if method == model.ShellOpenMethod {
		return nil, model.OperationError(errors.New("use control shell for interactive shell streams"), "not_sent")
	}
	if method == screen.OpenMethod {
		return nil, model.OperationError(errors.New("use control screen view for live screen streams"), "not_sent")
	}
	local := target == "" || target == n.Config.Name || target == n.Identity.ID
	if requiresAdmission(method) && (!local || method != "tasks.start") {
		workCtx, release, err := n.enterWork(ctx)
		if err != nil {
			return nil, eventMethodRefusal(method, model.EventNotAdmitted, err)
		}
		defer release()
		ctx = workCtx
	}
	if local {
		n.mu.Lock()
		if n.closed {
			n.mu.Unlock()
			return nil, errors.New("node is closed")
		}
		n.wg.Add(1)
		n.mu.Unlock()
		defer n.wg.Done()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(n.ctx, cancel)
		defer stop()
		_, coordinated := ctx.Value(authorityContextKey{}).(authority)
		delegated := false
		paramsJSON := model.JSON(params)
		if len(model.Delegations(ctx)) != 0 {
			// Execute the form the grant is compared with; see handle.
			canonical, err := model.CanonicalJSON(paramsJSON)
			if err != nil {
				return nil, err
			}
			paramsJSON = canonical
		}
		for _, grant := range model.Delegations(ctx) {
			if grant.Target == n.Identity.ID && grant.Matches(method, paramsJSON) {
				var release func()
				var err error
				ctx, release, err = n.acceptAuthority(ctx, n.Identity.ID, model.Request{Method: method, Params: paramsJSON, Delegation: grant.ID})
				if err != nil {
					return nil, err
				}
				defer release()
				delegated = true
				break
			}
		}
		// Remote coordination retains its authority boundary even when the
		// destination is this node. Only the trusted local API has ambient local
		// execution permission.
		if coordinated && !delegated {
			return nil, n.refusedRequest(method, paramsJSON, errors.New("local coordinated work requires an instruction-bound delegation"))
		}
		value, receipt, err := n.dispatchWithReceipt(ctx, n.Identity.ID, method, paramsJSON)
		if err != nil {
			return receipt, err
		}
		if result == nil {
			return receipt, nil
		}
		// Preserve JSON conversion and independent ownership even for structs
		// containing maps, slices, or pointers into node-owned state.
		return receipt, json.Unmarshal(model.JSON(value), result)
	}
	conn, data, receipt, err := n.Peer.OpenRPCWithReceipt(ctx, target, method, params)
	if err != nil {
		return receipt, err
	}
	defer func() { _ = conn.Close() }()
	if result == nil {
		return receipt, nil
	}
	return receipt, json.Unmarshal(data, result)
}

func (n *Node) dispatch(ctx context.Context, caller, method string, args json.RawMessage) (_ any, err error) {
	if method == model.ConnectionTestMethod {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, model.ConnectionTestTimeout)
		defer cancel()
	}
	if err := n.authorize(ctx, caller, method); err != nil {
		return nil, eventMethodRefusal(method, model.EventNotAuthorized, err)
	}
	if requiresAdmission(method) && method != "tasks.start" {
		workCtx, release, err := n.enterWork(ctx)
		if err != nil {
			return nil, eventMethodRefusal(method, model.EventNotAdmitted, err)
		}
		defer release()
		ctx = workCtx
	}
	owner := n.executionOwner(ctx, caller)
	ctx = context.WithValue(ctx, activityContextKey{}, activityContext{owner: owner})
	var activity *activityHandle
	if trackOperation(method) {
		activity = n.beginActivity(ctx, "operation", method, owner, "")
		defer func() { activity.finish(err) }()
	}
	switch method {
	case upload.StatusMethod, upload.AbortMethod:
		var q struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(args, &q); err != nil {
			return nil, err
		}
		if method == upload.AbortMethod {
			return n.uploads.Abort(ctx, owner, q.ID)
		}
		return n.uploads.Status(ctx, owner, q.ID)
	case "runbooks.list", "runbooks.read":
		return n.runbooks(ctx, method, args)
	case model.ConnectionTestMethod:
		return n.connectionTest(ctx, args)
	case "access.grant", "access.list", "access.revoke":
		return n.delegationMethod(ctx, caller, method, args)
	case "system.info":
		var q struct {
			Refresh bool `json:"refresh"`
		}
		if err := json.Unmarshal(args, &q); err != nil {
			return nil, err
		}
		if q.Refresh {
			return n.system.Refresh(ctx)
		}
		return n.system.Snapshot(), nil
	case "activities.list":
		q, err := decodeActivityQuery(args)
		if err != nil {
			return nil, err
		}
		return n.activitySnapshot(q), nil
	case "activities.pool":
		return n.poolActivities(ctx, caller, args)
	case "diagnostics.get":
		var q struct {
			Peer   string `json:"peer"`
			Health bool   `json:"health"`
		}
		if len(args) != 0 && string(args) != "null" {
			if err := json.Unmarshal(args, &q); err != nil {
				return nil, errors.New("invalid diagnostics request")
			}
		}
		if len(q.Peer) > 256 {
			return nil, errors.New("invalid diagnostics peer")
		}
		report := n.diagnostics(ctx, q.Peer)
		if q.Health {
			health, err := n.machineHealth.Check(ctx, n.ctx)
			if err != nil {
				return nil, fmt.Errorf("machine health check: %w", err)
			}
			report["machineHealth"] = health
		}
		return report, nil
	case "nodes.list":
		return n.Peer.Nodes(ctx)
	case "nodes.select":
		return n.selectNode(ctx, args)
	case "node.describe":
		var q struct {
			View string `json:"view"`
		}
		if json.Unmarshal(args, &q) == nil && q.View == "concurrency" {
			return map[string]any{"concurrency": n.concurrencySnapshot()}, nil
		}
		agents, servers := []string{}, []string{}
		for name := range n.Config.Agents {
			agents = append(agents, name)
		}
		for name := range n.Config.MCP {
			servers = append(servers, name)
		}
		sort.Strings(agents)
		sort.Strings(servers)
		description := map[string]any{"id": n.Identity.ID, "name": n.fleetName(ctx), "capabilities": n.Capabilities(), "concurrency": n.concurrencySnapshot(), "connections": n.Peer.Connections(), "sessions": n.Peer.SessionStats(), "transport": n.Peer.Stats(), "agents": agents, "mcpServers": servers, "system": n.system.Snapshot(), "fileUpload": n.uploads.Description(), "clipboard": map[string]any{"protocol": clipboard.Protocol, "methods": []string{clipboard.OpenMethod, clipboard.PasteMethod}}, "connectionTest": map[string]any{"protocol": model.ConnectionTestProtocol, "methods": []string{model.ConnectionTestMethod, model.ConnectionOpenMethod}, "maxBytes": 256 << 20, "maxSamples": 100, "timeoutSeconds": 120}, "runbooks": map[string]any{"protocol": runbooks.Protocol, "methods": []string{"runbooks.list", "runbooks.read"}}}
		description["taskTags"] = model.TaskTagsDescription()
		description["taskFilters"] = model.TaskFiltersDescription()
		description["artifactExport"] = artifactExportDescription()
		description["events"] = eventsDescription()
		description["shell"] = model.ShellDescription{Protocol: model.ShellProtocol, Method: model.ShellOpenMethod, Enabled: n.Config.ShellEnabled}
		if description["name"] != n.Config.Name {
			description["configuredName"] = n.Config.Name
		}
		return description, nil
	case "capabilities.list":
		return n.Capabilities(), nil
	case "tasks.start":
		var spec model.TaskSpec
		if err := json.Unmarshal(args, &spec); err != nil {
			return nil, err
		}
		if err := n.authorize(ctx, caller, spec.Capability); err != nil {
			return nil, err
		}
		return n.startTaskContext(ctx, owner, spec)
	case model.TaskCheckMethod:
		return n.checkTask(ctx, caller, owner, args)
	case "tasks.get", "tasks.cancel", "tasks.logs", "tasks.list", "tasks.page":
		return n.taskMethod(ctx, owner, method, args)
	case model.CancelTaggedTasks:
		return n.cancelTagged(ctx, owner, args)
	case "leases.acquire", "leases.renew", "leases.release", "leases.get":
		return n.leaseMethod(owner, method, args)
	case model.EventsEmit, model.EventsRead, model.EventsShare, model.EventsShares, model.EventsUnshare,
		model.EventsSubscribe, model.EventsSubscriptions, model.EventsUnsubscribe, model.EventsPause:
		value, err := n.eventMethod(ctx, caller, owner, method, args)
		return value, eventRefusal(model.EventInvalid, err)
	case model.MonitorsSet, model.MonitorsList, model.MonitorsRemove, model.MonitorsPause:
		value, err := n.monitorMethod(ctx, caller, owner, method, args)
		return value, eventRefusal(model.EventInvalid, err)
	case "artifacts.export", "artifacts.list", "artifacts.delete", "artifacts.pull", "artifacts.deliver", "artifacts.grant":
		return n.artifactMethod(ctx, caller, method, args)
	case "mcp.discover":
		return n.discoverMCP(ctx, args)
	default:
		p, release, err := n.enterProvider(ctx, method, activity, false)
		if err != nil {
			return nil, err
		}
		defer release()
		return p.Run(ctx, args, Execution{Dir: n.Config.WorkDir, Log: io.Discard, Owner: owner})
	}
}

// enterProvider admits one synchronous invocation of a capability: no lease may
// be held, and it waits for a provider slot while ctx lasts. The caller holds
// work admission and releases the invocation after the provider returned.
//
// An active invocation refuses a lease. A background one is not counted: it must
// hold a background ticket from before this check, so that acquiring a lease
// either makes the check wait or finds the ticket, cancels it and waits for its
// end.
func (n *Node) enterProvider(ctx context.Context, capability string, activity *activityHandle, background bool) (Provider, func(), error) {
	p, ok := n.providers[capability]
	if !ok {
		return nil, nil, fmt.Errorf("unknown method or capability %q", capability)
	}
	if diskGuardedCall(capability) {
		if err := n.admitTaskDisk(ctx, capability); err != nil {
			return nil, nil, err
		}
	}
	if err := n.lockLeaseSettled(ctx); err != nil {
		return nil, nil, err
	}
	leased := n.lease != nil && (time.Now().Before(n.lease.Expires) || n.leaseBusy())
	leave := func() {}
	if !leased && !background {
		n.activeInvocations++
		leave = func() { n.mu.Lock(); n.activeInvocations--; n.mu.Unlock() }
	}
	n.mu.Unlock()
	if leased {
		return nil, nil, errors.New("node is leased; invoke capabilities through tasks.start with leaseId")
	}
	slots, phase := n.providerSlots(capability)
	if phase != "" {
		activity.phase(phase)
	}
	release, err := acquireProviderSlot(ctx, slots)
	if err != nil {
		leave()
		return nil, nil, err
	}
	activity.phase("executing")
	return p, func() { release(); leave() }, nil
}

func (n *Node) selectNode(ctx context.Context, args json.RawMessage) (any, error) {
	return n.Peer.SelectRequest(ctx, args)
}

// fleetName returns the gateway-owned routing name, which a fleet rename can
// change without rewriting the installation's configured name. Lookups reuse
// the transport's short cache; an unavailable gateway falls back to the
// configured name rather than delaying discovery.
func (n *Node) fleetName(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if self, err := n.Peer.Lookup(ctx, n.Identity.ID); err == nil && self.ID == n.Identity.ID && self.Name != "" {
		return self.Name
	}
	return n.Config.Name
}
