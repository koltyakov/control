// Package gateway implements enrollment, discovery, signaling, encrypted relay
// fallback, and fleet administration. It does not schedule or execute application work.
package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/consoleevents"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/secrets"
	"github.com/koltyakov/control/internal/system"
	"github.com/koltyakov/control/internal/update"
	"github.com/koltyakov/control/internal/wol"
	"github.com/koltyakov/control/internal/wsio"
	"google.golang.org/protobuf/proto"
)

type Hello struct {
	Version string     `json:"version"`
	Node    model.Node `json:"node"`
	// NodeBytes, when present, is the exact signed registration. Gateways that
	// advertise nodeBytes decode it leniently, so a newer node's unknown fields
	// no longer invalidate a signature computed over a re-encoding.
	NodeBytes        []byte `json:"nodeBytes,omitempty"`
	Client           bool   `json:"client,omitempty"`
	GatewayHeartbeat bool   `json:"gatewayHeartbeat,omitempty"`
	RelayDrain       bool   `json:"relayDrain,omitempty"`
	// EventHints asks for events.available packets. Peers set it only for a
	// gateway that advertises eventHints; older ones cannot verify the proof.
	EventHints bool `json:"eventHints,omitempty"`
	// Instance and Attempt let a peer replace its own earlier connection.
	// Instance is random for each running peer. Attempt counts its logins, so
	// that one it gave up on cannot end a later connection. Peers set them only
	// for a gateway that advertises gatewayInstance.
	Instance       string `json:"instance,omitempty"`
	Attempt        uint64 `json:"attempt,omitempty"`
	OwnerKey       []byte `json:"ownerKey,omitempty"`
	OwnerSignature []byte `json:"ownerSignature,omitempty"`
	Signature      []byte `json:"signature"`
}

const maxNodeBytes = 512 << 10

// Message binds client proofs to their role while preserving machine proofs.
func (h Hello) Message(challenge []byte) []byte {
	b := append([]byte(nil), challenge...)
	if h.Client {
		b = append(b, []byte("control-client-session-v1\x00")...)
	}
	if h.GatewayHeartbeat {
		b = append(b, []byte("control-gateway-heartbeat-v1\x00")...)
	}
	if h.RelayDrain {
		b = append(b, []byte("control-relay-drain-v1\x00")...)
	}
	if h.EventHints {
		b = append(b, []byte("control-event-hints-v1\x00")...)
	}
	if h.Instance != "" {
		b = fmt.Appendf(b, "control-gateway-instance-v1\x00%s\x00%d\x00", h.Instance, h.Attempt)
	}
	if len(h.NodeBytes) != 0 {
		b = append(b, []byte("control-node-bytes-v1\x00")...)
		return append(b, h.NodeBytes...)
	}
	return append(b, model.JSON(h.Node)...)
}

// RegisteredNode returns the registration covered by the hello signature.
func (h Hello) RegisteredNode() (model.Node, error) {
	if len(h.NodeBytes) == 0 {
		return h.Node, nil
	}
	if len(h.NodeBytes) > maxNodeBytes {
		return model.Node{}, errors.New("registration exceeds size limit")
	}
	var n model.Node
	if err := json.Unmarshal(h.NodeBytes, &n); err != nil {
		return model.Node{}, err
	}
	return n, nil
}

// OwnerMessage authorizes this particular TLS identity to act for a stable
// client owner. A bearer credential alone cannot impersonate another owner.
func (h Hello) OwnerMessage(challenge []byte) []byte {
	return append([]byte("control-client-owner-v1\x00"), h.Message(challenge)...)
}

type connection struct {
	relayDrain        bool
	drainID           string // Protected by the gateway mutex.
	heartbeat         bool
	pong              chan string
	client            bool
	lanDiscovery      bool
	lanViewSession    string
	userID            string
	ws                *websocket.Conn
	out               chan *protocol.Packet
	outData           chan *protocol.Packet
	relay             *relayScheduler
	writeBuffer       []byte // Owned exclusively by writePackets.
	writing           socketWrite
	cancel            context.CancelFunc // Ends the connection.
	since             time.Time          // When it was registered.
	gone              chan struct{}      // Closed once it is unregistered.
	instance          string             // From the login, as is attempt.
	attempt           uint64
	queued            atomic.Int64 // Relay payload bytes waiting in out.
	queues            *packetQueues
	keyID             string
	health            *model.NodeHealth
	healthAt          time.Time // Last report or heartbeat confirmation.
	healthReceived    time.Time // Last health report on this connection.
	statusAt          time.Time // Last update status on this connection; protected by mu.
	challenge         atomic.Pointer[string]
	received          atomic.Int64 // Last packet other than an echo, since heartbeatEpoch.
	lifecycleAt       time.Time
	lifecycleRevision uint64
	machineStatePush  bool
	// lockUnenforced marks a worker that does not ask for fleet lock
	// decisions; it is quarantined from new sessions while a lock is configured.
	lockUnenforced bool
	probe          chan struct{} // Requests an early liveness check.
	// eventHints records that this peer asked for other nodes' event hints.
	eventHints      bool
	eventHintBucket eventHintBucket // Owned by servePackets.
	// consolePosition is the node's last reported position; protected by mu.
	consolePosition model.ConsoleEventPosition
	consoleBucket   eventHintBucket // Owned by servePackets.
}

// requestProbe asks the writer to check liveness promptly, and ends a write that
// has already been blocked for as long as such a check may take. It never blocks.
func (c *connection) requestProbe() {
	select {
	case c.probe <- struct{}{}:
	default:
	}
	c.judgeWrite()
}

// Gateway manages fleet membership and connectivity for nodes and clients.
type Gateway struct {
	db               *sql.DB
	globalVault      globalVaultState // Operator's minimum access policy, protected by mu.
	users            map[string]User
	owners           map[string]string
	clientOwners     map[string]bool
	clientTransports map[string]string
	token            string
	path             string
	mu               sync.Mutex
	nodes            map[string]model.Node
	clients          map[string]model.Node
	peers            map[string]*connection
	wg               sync.WaitGroup
	closed           bool
	restarting       bool
	maintenance      gatewayMaintenance
	lock             *flock.Flock
	superuser        string
	keys             map[string]keyRecord
	updates          *update.Repository
	options          Options
	updateStatus     map[string]update.Status
	wakes            map[string]pendingWake
	startupChanges   map[string]pendingStartup
	secretRequests   map[string]pendingSecrets
	proxyRequests    map[string]pendingProxyManagement
	consoleReads     map[string]pendingConsoleRead // Browser event reads by request ID.
	updateCtx        context.Context
	updateCancel     context.CancelFunc
	updateWG         sync.WaitGroup
	releaseFailure   atomic.Pointer[releaseFailure]
	rolloutMu        sync.Mutex
	proxyRollout     *proxyRollout // Protected by rolloutMu, like node commit coordination.
	proxyRetryAt     time.Time
	proxyBlocks      map[string]bool
	reservations     map[string]reservationRequest // Protected by rolloutMu.
	commitSince      map[string]time.Time          // When this process first saw each commit intent. Protected by rolloutMu.
	rolloutHalt      error                         // Why some platforms get no more commits. Protected by rolloutMu.
	installations    map[string]installation
	hybridCancel     context.CancelFunc
	hybridWG         sync.WaitGroup
	metrics          *system.Collector
	metricsCancel    context.CancelFunc
	metricsWG        sync.WaitGroup
	// auditPending counts events written since the last retention pass, for
	// the fleets in auditPruneFleets; see writeAudit. Caller holds g.mu.
	auditPending     int
	auditPruneFleets map[string]bool
	auditPruneFailed bool
	// presenceDirty holds nodes whose last-seen time, update grace or LAN proofs
	// changed but are not yet persisted. Caller holds g.mu.
	presenceDirty  map[string]bool
	presenceCancel context.CancelFunc
	presenceWG     sync.WaitGroup
	startedAt      time.Time
	machineStates  map[string]model.MachineState
	labelOverlays  map[string]labelOverlay     // Owner label overlays by identity; see effectiveNodeLocked.
	vaultPolicies  map[string]fleetVaultPolicy // Fleet lock policies by user; protected by mu.
	// proxyDependencies keeps managed proxy listeners active for enrolled and
	// retiring children, keyed by child identity. Protected by mu.
	proxyDependencies map[string]proxyDependency
	observationMu     sync.RWMutex
	observed          map[string]*observedFleet
	proxyObservation  managedProxyObservation
	// credentials indexes usable bearer credentials by digest; see authenticate.
	credentials  atomic.Pointer[map[string]principal]
	bootstrapUse atomic.Pointer[keyTime]
	operatorUse  atomic.Pointer[keyTime]
	// Key timestamps are separate from the list of gateway grants. A new
	// secret in the same configured slot starts with a new timestamp.
	keyTimes map[string]*keyTime // target ID to its current tracker; protected by mu
	// routes mirrors peers for relay forwarding under its own lock, so packet
	// routing does not wait for commits or administration holding g.mu.
	routeMu sync.RWMutex
	routes  map[string]*connection
	// lockedFleets mirrors configured locks for routing without g.mu.
	lockedFleets atomic.Pointer[lockedFleets]
	counters     counters
	readiness    readiness
	console      *consoleState
	admission    *admission
}

func New(dir, token string, options ...Options) (*Gateway, error) {
	var opts Options
	if len(options) > 0 {
		opts = options[0]
	}
	var err error
	opts.Limits, err = opts.Limits.defaults()
	if err != nil {
		return nil, err
	}
	if err := validateSTUNServers(opts.STUNServers); err != nil {
		return nil, err
	}
	opts.STUNServers = append([]string(nil), opts.STUNServers...)
	if opts.SuperuserKey != "" && (len(opts.SuperuserKey) < 32 || opts.SuperuserKey == token) {
		return nil, errors.New("superuser key must be distinct from the common token and at least 32 characters")
	}
	if (token != "" && len(token) < 16) || (token == "" && opts.SuperuserKey == "") {
		return nil, errors.New("gateway token must be at least 16 characters")
	}
	if m := opts.MetricsToken; m != "" && (len(m) < 32 || m == token || m == opts.SuperuserKey) {
		return nil, errors.New("metrics token must be distinct from the common token and superuser key and at least 32 characters")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(dir, "gateway.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, errors.New("gateway data directory is already in use")
	}
	g := &Gateway{token: token, path: filepath.Join(dir, "nodes.json"), nodes: map[string]model.Node{}, clients: map[string]model.Node{}, peers: map[string]*connection{}, routes: map[string]*connection{}, observed: map[string]*observedFleet{}}
	g.console = newConsoleState()
	g.admission = newAdmission(opts.Limits)
	g.lock = lock
	g.superuser, g.options = opts.SuperuserKey, opts
	g.updateStatus = map[string]update.Status{}
	g.wakes = map[string]pendingWake{}
	g.startupChanges = map[string]pendingStartup{}
	g.secretRequests = map[string]pendingSecrets{}
	if err := g.openDatabase(dir); err != nil {
		if g.db != nil {
			_ = g.db.Close()
		}
		_ = lock.Close()
		return nil, err
	}
	if err := g.loadGlobalVault(); err != nil {
		_ = g.db.Close()
		_ = lock.Close()
		return nil, err
	}
	g.refreshLockedFleetsLocked()
	if err := g.migrateLegacyClients(); err != nil {
		_ = g.db.Close()
		_ = lock.Close()
		return nil, err
	}
	if err := readRecords(g.db, "console_passwords", "username", g.console.passwords); err != nil {
		_ = g.db.Close()
		_ = lock.Close()
		return nil, err
	}
	if err := g.loadConsoleSessions(); err != nil {
		_ = g.db.Close()
		_ = lock.Close()
		return nil, err
	}
	g.updates, err = update.OpenRepository(filepath.Join(dir, "updates"))
	if err != nil {
		_ = g.db.Close()
		_ = lock.Close()
		return nil, err
	}
	g.reindexCredentialsLocked()
	// Hydrate pairing for installations enrolled before Hybrid grouping existed.
	for _, invitation := range g.installations {
		if n, ok := g.nodes[invitation.RedeemedID]; ok && !invitation.Revoked && invitation.HybridID != "" && n.UserID == invitation.UserID {
			n.HybridID, n.HybridRole = invitation.HybridID, invitation.HybridRole
			g.nodes[n.ID] = n
		}
	}
	// Migrate already registered pairs before expiring old partial installations.
	var completed []string
	for _, invitation := range g.installations {
		if invitation.pendingHybrid() {
			for hash := range g.completeHybrid(invitation.UserID, invitation.HybridID) {
				completed = append(completed, hash)
			}
		}
	}
	if len(completed) != 0 {
		err = g.commit(change{invitations: completed})
	}
	if err == nil {
		err = g.cleanupHybridInstallations(time.Now())
	}
	if err != nil {
		_ = g.db.Close()
		_ = lock.Close()
		return nil, err
	}
	var reset []string
	for id, n := range g.nodes {
		if n.Online {
			n.Online = false
			g.nodes[id] = n
			reset = append(reset, id)
		}
	}
	if len(reset) != 0 {
		if err := g.commit(change{nodes: reset}); err != nil {
			_ = g.db.Close()
			_ = lock.Close()
			return nil, err
		}
	}
	ids := make([]string, 0, len(g.nodes))
	for id := range g.nodes {
		ids = append(ids, id)
	}
	g.publishObservations(ids...)
	g.publishAllProxyObservations()
	g.startedAt = time.Now().UTC()
	g.metrics = system.New([]string{dir}, 15*time.Second)
	metricsCtx, cancel := context.WithCancel(context.Background())
	g.metricsCancel = cancel
	g.metricsWG.Add(1)
	go func() {
		defer g.metricsWG.Done()
		_, _ = g.metrics.Refresh(metricsCtx)
		g.metrics.Run(metricsCtx)
	}()
	presenceCtx, presenceCancel := context.WithCancel(context.Background())
	g.presenceCancel = presenceCancel
	g.presenceWG.Add(1)
	go func() {
		defer g.presenceWG.Done()
		g.runPresenceFlush(presenceCtx)
	}()
	hybridCtx, hybridCancel := context.WithCancel(context.Background())
	g.hybridCancel = hybridCancel
	g.hybridWG.Add(1)
	go func() {
		defer g.hybridWG.Done()
		g.runHybridCleanup(hybridCtx)
	}()
	return g, nil
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", g.ready)
	mux.HandleFunc("GET /v1/nodes", g.auth(g.list))
	mux.HandleFunc("GET /v1/lan/{id}", g.lanView)
	mux.HandleFunc("GET /v1/status", g.auth(g.status))
	mux.HandleFunc("GET /v1/connect", g.auth(g.connect))
	mux.HandleFunc("GET /v1/client/connect", g.auth(g.connectClient))
	mux.HandleFunc("GET /v1/peers/{id}", g.auth(g.lookupPeer))
	mux.HandleFunc("GET /v1/admin/metrics", g.scraper(g.metricsHandler))
	g.authRoutes(mux)
	g.userRoutes(mux)
	g.auditRoutes(mux)
	g.updateRoutes(mux)
	g.installationRoutes(mux)
	g.machineRoutes(mux)
	g.managedProxyRoutes(mux)
	g.secretRoutes(mux)
	g.consoleEventRoutes(mux)
	g.fleetVaultRoutes(mux)
	g.consoleRoutes(mux)
	return g.maintenanceHandler(mux)
}

func (g *Gateway) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		role := g.requestPrincipal(r).Role
		if role == "" {
			g.counters.authFailures.Add(1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (g *Gateway) list(w http.ResponseWriter, r *http.Request) {
	p := g.requestPrincipal(r)
	// Revalidate even conditional requests. A retained validator is not authority.
	if p.Role == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	nodes, etag, unchanged := g.conditionalDirectory(p.UserID, r.Header.Get("If-None-Match"))
	// Console routes already set no-store; keep their stricter cache policy.
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "private, no-cache")
	}
	w.Header().Set("Vary", "Authorization, Cookie, Accept-Encoding")
	writeConditionalMetadataJSON(w, r, nodes, etag, unchanged)
}

// sameEnrollment reports whether two registrations carry the same durable
// enrollment data, ignoring volatile presence fields.
func sameEnrollment(a, b model.Node) bool {
	a.Online, b.Online = false, false
	a.LastSeen, b.LastSeen = time.Time{}, time.Time{}
	a.UpdateUntil, b.UpdateUntil = time.Time{}, time.Time{}
	a.GatewayReconnectUntil, b.GatewayReconnectUntil = time.Time{}, time.Time{}
	a.ControlPending, b.ControlPending = false, false
	return string(model.JSON(a)) == string(model.JSON(b))
}

// nodeNameLess keeps machine lists alphabetical regardless of name casing.
// Original spelling breaks case-only ties without changing routing names.
func nodeNameLess(a, b string) bool {
	if lowerA, lowerB := strings.ToLower(a), strings.ToLower(b); lowerA != lowerB {
		return lowerA < lowerB
	}
	return a < b
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

func (g *Gateway) connect(w http.ResponseWriter, r *http.Request) {
	g.connectPeer(w, r, false)
}

func (g *Gateway) connectClient(w http.ResponseWriter, r *http.Request) {
	g.connectPeer(w, r, true)
}

func (g *Gateway) connectPeer(w http.ResponseWriter, r *http.Request, client bool) {
	principal := g.requestPrincipal(r)
	if principal.UserID == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if client && strings.HasPrefix(principal.KeyID, "install:") {
		http.Error(w, "installation credentials cannot open client sessions", http.StatusForbidden)
		return
	}
	// Clients can discover peers without permission to register a worker.
	if !client && !enrollmentRole(principal.Role) {
		http.Error(w, "this key cannot enroll machines", http.StatusForbidden)
		return
	}
	reservation, ok := g.admission.reserve(principal.UserID, client)
	if !ok {
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "gateway connection admission limit reached", http.StatusServiceUnavailable)
		return
	}
	defer reservation.release()
	g.mu.Lock()
	if g.closed || g.restarting {
		g.mu.Unlock()
		http.Error(w, "gateway stopping", http.StatusServiceUnavailable)
		return
	}
	g.wg.Add(1)
	g.mu.Unlock()
	defer func() { reservation.release(); g.wg.Done() }()
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	handshake, done := context.WithTimeout(ctx, 10*time.Second)
	defer done()
	hello, n, ownerID, ok := verifyHello(handshake, ws, client)
	if !ok {
		return
	}
	// Only proof-verified handshakes hydrate identity caches. In particular,
	// admission rejection must not wait behind the mutation lock just to trim.
	defer g.trimIdentityCache()
	g.retireReplaced(handshake, n.ID, reservation.user, hello)
	g.mu.Lock()
	p := g.authenticateLocked(bearer(r))
	if err := g.loadIdentityLocked(n.ID); err != nil {
		g.mu.Unlock()
		return
	}
	if err := g.loadIdentityLocked(ownerID); err != nil {
		g.mu.Unlock()
		return
	}
	if p.UserID == "" || p.UserID != reservation.user || (!client && !enrollmentRole(p.Role)) || (n.UserID != "" && n.UserID != p.UserID) || (g.owners[n.ID] != "" && g.owners[n.ID] != p.UserID) {
		g.mu.Unlock()
		return
	}
	n.UserID = p.UserID
	// Pairing is gateway-owned; never accept a machine's asserted companion.
	n.HybridID, n.HybridRole = "", ""
	stripOwnerLabels(&n)
	// Derive execution permission from the credential, never from the proof.
	// A worker session cannot claim it even when enrolled with an execution key.
	n.ExecutionAuthority = client && executionRole(p.Role)
	if g.machineStates[n.ID].Unregistered {
		g.mu.Unlock()
		_ = ws.Close(websocket.StatusPolicyViolation, "machine was unregistered")
		return
	}
	n.Disabled, n.ControlPending = g.machineStates[n.ID].Disabled, false
	registered := g.nodes[n.ID]
	n.Managed = registered.Managed && n.Software.SHA256 != "" && registered.Software.SHA256 == n.Software.SHA256
	if !client && g.machineStates[n.ID].Name != "" {
		n.Name = g.machineStates[n.ID].Name
	}
	if !g.allowInstallation(p.KeyID, n) {
		g.mu.Unlock()
		_ = ws.Close(websocket.StatusPolicyViolation, "credential does not authorize this registration")
		return
	}
	if strings.HasPrefix(p.KeyID, "install:") {
		if invitation, ok := g.installations[p.Installation]; ok && p.KeyID == "install:"+invitation.ID && invitation.RedeemedID == n.ID && !invitation.Revoked {
			n.HybridID, n.HybridRole = invitation.HybridID, invitation.HybridRole
		}
	}
	if g.closed || g.restarting {
		g.mu.Unlock()
		return
	}
	if client {
		if err := g.validateClient(n, p, ownerID); err != nil {
			g.mu.Unlock()
			_ = ws.Close(websocket.StatusPolicyViolation, err.Error())
			return
		}
	} else {
		if g.clientOwners[n.ID] {
			g.mu.Unlock()
			_ = ws.Close(websocket.StatusPolicyViolation, "client identities cannot enroll as machines")
			return
		}
		if g.clientTransports[n.ID] != "" {
			g.mu.Unlock()
			_ = ws.Close(websocket.StatusPolicyViolation, "client transport identities cannot enroll as machines")
			return
		}
		if g.clientNameReserved(n.UserID, n.Name) {
			g.mu.Unlock()
			_ = ws.Close(websocket.StatusPolicyViolation, "name is reserved for a client identity")
			return
		}
		for id, existing := range g.nodes {
			if existing.UserID == n.UserID && existing.Name == n.Name && id != n.ID {
				g.mu.Unlock()
				_ = ws.Close(websocket.StatusPolicyViolation, "name already enrolled")
				return
			}
		}
	}
	if existing, exists := g.peers[n.ID]; exists {
		// retireReplaced handled a later login of the same running peer. This is
		// an older version, a restarted process or a copy of the identity, and the
		// previous socket may have died on an old network path. Probe it now so a stale registration clears in
		// seconds instead of after a full heartbeat period; a live duplicate
		// still answers and keeps its registration.
		existing.requestProbe()
		g.mu.Unlock()
		_ = ws.Close(websocket.StatusPolicyViolation, "identity already connected")
		return
	}
	if (g.owners[ownerID] == "" || g.owners[n.ID] == "") && !reservation.allowNewIdentity() {
		g.mu.Unlock()
		_ = ws.Close(websocket.StatusTryAgainLater, "new identity rate limit reached")
		return
	}
	c := &connection{client: client, cancel: cancel, since: time.Now(), gone: make(chan struct{}), instance: hello.Instance, attempt: hello.Attempt, ws: ws, out: make(chan *protocol.Packet, relayQueuePackets),
		keyID: p.KeyID, userID: p.UserID, heartbeat: hello.GatewayHeartbeat, relayDrain: hello.RelayDrain, eventHints: hello.EventHints, pong: make(chan string, 1), probe: make(chan struct{}, 1), lanDiscovery: n.LANDiscovery, machineStatePush: n.MachineStatePush && !client, lockUnenforced: !client && !n.FleetVaultCheck, relay: newRelayScheduler(),
		queues: &packetQueues{local: packetBudget{limit: relayQueueBytes}, global: &g.admission.packets, account: &reservation.account.packets, rejected: g.admission}}
	if !client && n.LANDiscovery {
		c.lanViewSession = LANViewSession(hello.Signature)
	}
	defer c.closeQueues()
	n.Online = true
	n.LastSeen = time.Now().UTC()
	previous, existed := g.nodes[n.ID]
	var system model.Node
	var systemHash string
	var beforeSystem installation
	if i := g.installations[p.Installation]; !client && i.ExtendSystem != "" && !i.HybridComplete {
		system = g.nodes[i.ExtendSystem]
		systemHash = g.systemEnrollment(system)
		if n.HybridID == "" || n.HybridID != i.HybridID || n.RunAs != "user" || n.InstructionOnly || system.ID == "" || system.UserID != n.UserID || system.OS != n.OS ||
			system.RunAs != "system" || !system.InstructionOnly || !system.Online || system.Disabled ||
			g.machinePending(system.ID) || system.HybridID != "" || systemHash == "" {
			g.mu.Unlock()
			_ = ws.Close(websocket.StatusPolicyViolation, "existing System worker must be online and prepared for Hybrid")
			return
		}
		beforeSystem = g.installations[systemHash]
		bound := beforeSystem
		bound.HybridID, bound.HybridRole = n.HybridID, "system"
		g.installations[systemHash] = bound
		paired := system
		paired.HybridID, paired.HybridRole = n.HybridID, "system"
		g.nodes[system.ID] = paired
	}
	n.UpdateUntil = previous.UpdateUntil // Never trust enrollment's display grace.
	n.GatewayReconnectUntil = time.Time{}
	n.ProxyManagementPending = previous.ProxyManagementPending
	n.LANPeers = retainedLANPeers(previous.LANPeers, n.WakeInterfaces)
	previousOwner := g.owners[ownerID]
	g.owners[ownerID] = n.UserID
	previousClient := g.clientOwners[ownerID]
	previousTransportOwner := g.owners[n.ID]
	previousTransport := g.clientTransports[n.ID]
	if client {
		g.clientOwners[ownerID] = true
		if n.ID != ownerID {
			g.owners[n.ID] = n.UserID
			g.clientTransports[n.ID] = ownerID
		}
	} else {
		g.nodes[n.ID] = n
	}
	persisted := change{identities: []string{ownerID}}
	if client {
		persisted.clients = []string{ownerID}
		if n.ID != ownerID {
			persisted.identities = append(persisted.identities, n.ID)
			persisted.transports = []string{n.ID}
		}
	} else {
		persisted.nodes = []string{n.ID}
	}
	completed := g.completeHybrid(n.UserID, n.HybridID)
	rejected := ""
	if systemHash != "" {
		// Commit the retained System only together with this User's completed
		// pair. A bound but incomplete System record would otherwise expire as
		// part of an abandoned pair and retire the original worker.
		if _, ok := completed[p.Installation]; !ok {
			rejected = "the System extension could not complete; inspect the invitation and both workers"
			err = errors.New(rejected)
		}
		completed[systemHash] = beforeSystem
		persisted.nodes = append(persisted.nodes, system.ID)
	}
	for hash := range completed {
		persisted.invitations = append(persisted.invitations, hash)
	}
	// A reconnect that changes no enrollment record must not pay a
	// synchronous commit for volatile Online/LastSeen fields; startup
	// resets Online for every stored node before serving.
	durable := previousOwner != n.UserID || len(completed) != 0
	if client {
		durable = durable || !previousClient || (n.ID != ownerID && (previousTransportOwner != n.UserID || previousTransport != ownerID))
	} else {
		durable = durable || !existed || !sameEnrollment(previous, n)
	}
	if durable && err == nil {
		err = g.commit(persisted)
	}
	if err != nil {
		if systemHash != "" {
			g.nodes[system.ID] = system
		}
		for hash, invitation := range completed {
			g.installations[hash] = invitation
		}
		if previousOwner == "" {
			delete(g.owners, ownerID)
		}
		if existed {
			g.nodes[n.ID] = previous
		} else {
			delete(g.nodes, n.ID)
		}
		if !previousClient {
			delete(g.clientOwners, ownerID)
		}
		if n.ID != ownerID && previousTransportOwner == "" {
			delete(g.owners, n.ID)
		}
		if previousTransport == "" {
			delete(g.clientTransports, n.ID)
		}
		g.mu.Unlock()
		if rejected != "" {
			_ = ws.Close(websocket.StatusPolicyViolation, rejected)
		}
		return
	}
	if client {
		g.clients[n.ID] = n
	}
	g.trimIdentityCacheLocked()
	g.peers[n.ID] = c
	g.routeMu.Lock()
	g.routes[n.ID] = c
	g.routeMu.Unlock()
	delete(g.updateStatus, n.ID)
	if !client {
		g.publishObservations(n.ID)
		if systemHash != "" {
			g.publishObservations(system.ID)
		}
		// A new connection is unacknowledged until the node's next query.
		g.notifyMachineState(n.ID)
	}
	g.mu.Unlock()
	g.counters.connects.Add(1)
	defer close(c.gone)
	defer func() {
		g.counters.disconnects.Add(1)
		g.mu.Lock()
		delete(g.peers, n.ID)
		g.routeMu.Lock()
		if g.routes[n.ID] == c {
			delete(g.routes, n.ID)
		}
		g.routeMu.Unlock()
		g.forgetRelays(c)
		delete(g.clients, n.ID)
		restartGrace := false
		if latest, exists := g.nodes[n.ID]; exists {
			latest.Online = false
			latest.LastSeen = time.Now().UTC()
			if g.closed && g.restarting {
				// The gateway switches before offering updates. Only peers it
				// disconnects get grace, in the normal shutdown presence batch.
				latest.GatewayReconnectUntil = latest.LastSeen.Add(time.Minute)
			} else if g.updateDisconnect(latest) {
				latest.UpdateUntil = latest.LastSeen.Add(time.Minute)
				restartGrace = true
			}
			g.nodes[n.ID] = latest
		}
		if !client {
			// Last-seen times are flushed in batches so a burst of
			// disconnects does not serialize one fsync per node under g.mu.
			// An update restart grace still commits immediately.
			if restartGrace {
				if err := g.commit(change{nodes: []string{n.ID}}); err != nil {
					slog.Warn("persist machine disconnect", "node", n.ID, "error", err)
				}
			} else {
				g.markPresenceDirtyLocked(n.ID)
			}
			// Presence is volatile even if last-seen persistence failed.
			g.publishObservations(n.ID)
		}
		// Readers must see offline presence before this invalidates their cache.
		// Otherwise a concurrent directory read can cache the old online view.
		for _, peer := range g.peers {
			if peer.userID != n.UserID {
				continue
			}
			_ = peer.enqueue(&protocol.Packet{Kind: "offline", From: n.ID})
		}
		g.mu.Unlock()
	}()
	if err = ws.Write(handshake, websocket.MessageBinary, []byte("ready")); err != nil {
		return
	}
	reservation.finishHandshake()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer cancel()
		defer func() { _ = ws.CloseNow() }()
		c.writePackets(ctx)
	}()
	defer func() { cancel(); _ = ws.CloseNow(); <-writerDone }()
	g.servePackets(ctx, ws, c, n, client)
}

func (g *Gateway) Close() error {
	g.readiness.stop()
	if g.hybridCancel != nil {
		g.hybridCancel()
		g.hybridWG.Wait()
	}
	if g.metricsCancel != nil {
		g.metricsCancel()
		g.metricsWG.Wait()
	}
	if g.updateCancel != nil {
		g.updateCancel()
		g.updateWG.Wait()
	}
	if g.presenceCancel != nil {
		g.presenceCancel()
		g.presenceWG.Wait()
	}
	g.mu.Lock()
	var sessionErr error
	if !g.closed {
		sessionErr = g.checkpointConsoleSessions()
	}
	g.closed = true
	peers := make([]*connection, 0, len(g.peers))
	for _, c := range g.peers {
		peers = append(peers, c)
	}
	g.mu.Unlock()
	for _, c := range peers {
		_ = c.ws.CloseNow()
	}
	g.wg.Wait()
	if g.db != nil {
		// Disconnects during shutdown leave last-seen times to persist.
		g.mu.Lock()
		g.flushPresenceLocked()
		g.mu.Unlock()
		_ = g.db.Close()
	}
	_ = g.lock.Close()
	return sessionErr
}

// verifyHello runs the gateway challenge and validates the signed
// registration: names, keys, optional metadata, and the owner proof for
// concurrent clients. It reports false for any rejection; the caller closes
// the socket.
func verifyHello(handshake context.Context, ws *websocket.Conn, client bool) (Hello, model.Node, string, bool) {
	challenge := make([]byte, 32)
	if _, err := rand.Read(challenge); err != nil {
		return Hello{}, model.Node{}, "", false
	}
	if err := ws.Write(handshake, websocket.MessageBinary, challenge); err != nil {
		return Hello{}, model.Node{}, "", false
	}
	_, data, err := ws.Read(handshake)
	if err != nil {
		return Hello{}, model.Node{}, "", false
	}
	var hello Hello
	if json.Unmarshal(data, &hello) != nil {
		return Hello{}, model.Node{}, "", false
	}
	n, err := hello.RegisteredNode()
	if err != nil {
		return Hello{}, model.Node{}, "", false
	}
	if hello.Instance != "" && !validInstance(hello.Instance) {
		return Hello{}, model.Node{}, "", false
	}
	if hello.Client != client || hello.Version != model.Version || !validName.MatchString(n.Name) || len(n.PublicKey) != ed25519.PublicKeySize || identity.ID(n.PublicKey) != n.ID {
		return Hello{}, model.Node{}, "", false
	}
	// Sign both the fresh challenge and registration metadata.
	if wol.Validate(n.WakeInterfaces) != nil || (client && (len(n.WakeInterfaces) != 0 || n.LANDiscovery || len(n.LANPeers) != 0 || len(n.ProxyEndpoints) != 0)) || (n.RunAs != "" && n.RunAs != "system" && n.RunAs != "user") || model.ValidateProxyEndpoints(n.ProxyEndpoints) != nil {
		return Hello{}, model.Node{}, "", false
	}
	if model.ValidateGatewayProxy(n.GatewayProxy) != nil || (n.GatewayProxy != nil && (client || len(n.ProxyEndpoints) != 0)) {
		return Hello{}, model.Node{}, "", false
	}
	if !ed25519.Verify(n.PublicKey, hello.Message(challenge), hello.Signature) {
		return Hello{}, model.Node{}, "", false
	}
	if client && n.ConsoleEvents {
		return Hello{}, model.Node{}, "", false
	}
	if (len(n.SecretManagementKey) != 0 && (client || !secrets.ValidManagementKey(n.SecretManagementKey))) || (n.SecretPolicy && len(n.SecretManagementKey) == 0) {
		return Hello{}, model.Node{}, "", false
	}
	ownerID := n.ID
	if client && len(hello.OwnerKey) != 0 {
		if len(hello.OwnerKey) != ed25519.PublicKeySize || !ed25519.Verify(hello.OwnerKey, hello.OwnerMessage(challenge), hello.OwnerSignature) {
			return Hello{}, model.Node{}, "", false
		}
		ownerID = identity.ID(hello.OwnerKey)
		if n.ClientOwner != ownerID || n.ID == ownerID {
			return Hello{}, model.Node{}, "", false
		}
	} else if n.ClientOwner != "" || len(hello.OwnerSignature) != 0 || (!client && len(hello.OwnerKey) != 0) {
		return Hello{}, model.Node{}, "", false
	}
	return hello, n, ownerID, true
}

// servePackets reads an established connection's packets: gateway liveness
// and reports addressed to the gateway itself, then relay and signaling
// packets routed within the sender's fleet. It returns when the connection
// fails or sends anything malformed.
func (g *Gateway) servePackets(ctx context.Context, ws *websocket.Conn, c *connection, n model.Node, client bool) {
	// Sessions whose data was dropped for a full destination queue. Only this
	// read loop touches it, and the sender's close packet clears an entry.
	overflowed := map[relayStreamKey]bool{}
	var reader wsio.Reader
	for {
		_, b, e := reader.Read(ctx, ws)
		if e != nil {
			return
		}
		var p protocol.Packet
		if proto.Unmarshal(b, &p) != nil {
			return
		}
		if p.Kind == "gateway.pong" && p.To == "" {
			if !c.heartbeat || len(p.Session) != 32 || len(p.Data) != 0 {
				return
			}
			// Only the echo of the outstanding challenge confirms telemetry.
			if c.echoed(p.Session) && !client {
				g.refreshTelemetry(n.ID, c)
			}
			continue
		}
		c.markReceived()
		if p.Kind == "node.health" && p.To == "" {
			if client || !g.receiveHealth(n, c, p.Data) {
				return
			}
			continue
		}
		if p.Kind == "wake.result" && p.To == "" {
			if client || !g.receiveWake(n, p.Data) {
				return
			}
			continue
		}
		if p.Kind == "startup.result" && p.To == "" {
			if client || !g.receiveStartup(n, p.Data) {
				return
			}
			continue
		}
		if p.Kind == "secrets.result" && p.To == "" {
			if client || !g.receiveSecrets(n, c, p.Data) {
				return
			}
			continue
		}
		if p.Kind == "proxy.result" && p.To == "" {
			if client || !g.receiveProxyManagement(n, c, p.Data) {
				return
			}
			continue
		}
		if p.Kind == "update.status" && p.To == "" {
			if client {
				return
			}
			if !g.receiveUpdateStatus(n, c, p.Data) {
				return
			}
			continue
		}
		if p.Kind == "lan.report" && p.To == "" {
			if client || !n.LANDiscovery || !g.receiveLANReport(n, c, p.Data) {
				return
			}
			continue
		}
		if p.Kind == consoleevents.PositionKind && p.To == "" {
			if client || !g.receiveConsolePosition(n, c, p.Data) {
				return
			}
			continue
		}
		if p.Kind == consoleevents.ResultKind && p.To == "" {
			if client || !g.receiveConsoleEvents(n, c, p.Data) {
				return
			}
			continue
		}
		if p.Kind == model.EventHintKind && p.To == "" {
			if !g.receiveEventHint(n.ID, c, &p) {
				return
			}
			continue
		}
		switch p.Kind {
		case "lan.probe":
			if client || !n.LANDiscovery || len(p.Data) > 1024 {
				return
			}
		case "open", "answer", "data", "close":
		case "window":
			if len(p.Data) != 16 {
				return
			}
		case "ice":
			if !n.TrickleICE || len(p.Data) > 4096 {
				return
			}
		default:
			return
		}
		if p.Session == "" || len(p.Session) > 64 {
			return
		}
		p.From = n.ID // Never trust the sender supplied by the client.
		session := relayStreamKey{p.To, p.Session}
		if len(overflowed) != 0 && overflowed[session] {
			if p.Kind == "close" {
				delete(overflowed, session)
			} else {
				continue
			}
		}
		dest := g.route(p.To, c.userID)
		if p.Kind == "lan.probe" && dest != nil && !dest.lanDiscovery {
			continue
		}
		if dest == nil {
			if p.Kind == "open" && !c.enqueue(&protocol.Packet{Kind: "close", From: p.To, Session: p.Session, Data: []byte("peer offline")}) {
				return
			}
			continue
		}
		// Every new direct or relayed session starts with an open packet.
		if (p.Kind == "open" || p.Kind == "lan.probe") && g.lockQuarantined(c, dest) {
			if p.Kind == "open" && !c.enqueue(&protocol.Packet{Kind: "close", From: p.To, Session: p.Session, Data: []byte(lockQuarantineReason)}) {
				return
			}
			continue
		}
		if !g.admitRelay(n.ID, c, dest, &p) {
			reason := "gateway relay maintenance or session limit"
			if p.Kind == "data" {
				reason = "peer offline" // The other end of this session is gone.
			}
			_ = c.enqueue(&protocol.Packet{Kind: "close", From: p.To, Session: p.Session, Data: []byte(reason)})
			continue
		}
		if dest.enqueue(&p) {
			if p.Kind == "data" {
				g.counters.relayPackets.Add(1)
				g.counters.relayBytes.Add(int64(len(p.Data)))
			}
			continue
		}
		// A full queue means this destination is receiving faster than its link
		// drains. Close only the affected relay session; a receiver that stops
		// reading entirely is disconnected by its writer's timeout instead.
		switch p.Kind {
		case "data":
			if len(overflowed) < 4096 {
				overflowed[session] = true
			}
			g.relayOverflow(c, &p)
		case "open":
			g.counters.relayDropped.Add(1)
			_ = c.enqueue(&protocol.Packet{Kind: "close", From: p.To, Session: p.Session, Data: []byte("relay queue full")})
		default:
			g.counters.relayDropped.Add(1)
		}
	}
}

// presenceFlushInterval bounds how much last-seen history a crash can lose.
const presenceFlushInterval = 30 * time.Second

// markPresenceDirtyLocked schedules a node record for the next batched write.
// Caller holds g.mu.
func (g *Gateway) markPresenceDirtyLocked(id string) {
	if g.presenceDirty == nil {
		g.presenceDirty = map[string]bool{}
	}
	g.presenceDirty[id] = true
}

func (g *Gateway) runPresenceFlush(ctx context.Context) {
	ticker := time.NewTicker(presenceFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			g.mu.Lock()
			if !g.closed {
				g.flushPresenceLocked()
			}
			g.mu.Unlock()
		}
	}
}

// flushPresenceLocked persists batched last-seen changes in one transaction.
// A failed write keeps them for the next attempt. Caller holds g.mu.
func (g *Gateway) flushPresenceLocked() {
	ids := make([]string, 0, len(g.presenceDirty))
	for id := range g.presenceDirty {
		if _, exists := g.nodes[id]; exists {
			ids = append(ids, id)
		}
	}
	keyUses := g.pendingKeyUses()
	if len(ids)+len(keyUses) == 0 {
		return
	}
	if err := g.commit(change{nodes: ids, keyUses: keyUses}); err != nil {
		slog.Warn("persist last-seen times", "nodes", len(ids), "keys", len(keyUses), "error", err)
		return
	}
	clear(g.presenceDirty)
}

func URL(base, path string) string {
	return fmt.Sprintf("%s%s", strings.TrimRight(base, "/"), path)
}
