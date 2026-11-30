package transport

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/pion/ice/v4"
	"github.com/pion/transport/v5"
)

// Socket telemetry observes WebRTC UDP sockets in Control's network layer,
// which Pion uses through SettingEngine.SetNet. It reads only STUN headers,
// attribute types, the ERROR-CODE number and the DTLS record byte. It keeps
// no addresses in reports, no attribute values and no payloads.

const (
	stunMagicCookie       = 0x2112A442
	stunMethodBinding     = 0x001
	maxSocketTransactions = 16
	// socketRecordWindow bounds transaction recording to connection setup, so
	// consent checks on long-lived carriers update counters only.
	socketRecordWindow    = 30 * time.Second
	maxTrackedSockets     = 512
	maxClosedSockets      = 256
	closedSocketRetention = 10 * time.Minute
	maxGatheringPaths     = 32
	socketLogInterval     = 10 * time.Minute
	// maxSocketWriteFailures bounds distinct failing destinations per socket,
	// and maxWriteFailurePaths the node-wide aggregate.
	maxSocketWriteFailures = 8
	maxWriteFailurePaths   = 32
)

type packetKind uint8

const (
	packetOther packetKind = iota
	packetSTUN
	packetDTLS
)

const (
	stunRequest uint8 = iota
	stunIndication
	stunSuccess
	stunError
)

const (
	stunPeer uint8 = iota
	stunServer
	stunTURN
)

type stunInfo struct {
	method      uint16
	class       uint8
	fingerprint uint32
	username    bool
	integrity   bool
	nominating  bool
	errorCode   uint16
}

func (i stunInfo) kind() uint8 {
	switch {
	case i.method != stunMethodBinding:
		return stunTURN
	case i.username || i.integrity:
		// Peer checks carry USERNAME; their responses carry MESSAGE-INTEGRITY.
		// STUN server bindings and responses carry neither.
		return stunPeer
	default:
		return stunServer
	}
}

// classifyPacket separates STUN, DTLS and other datagrams by their first
// bytes (RFC 7983). It allocates nothing.
func classifyPacket(b []byte) (packetKind, stunInfo) {
	if len(b) == 0 {
		return packetOther, stunInfo{}
	}
	if first := b[0]; first >= 20 && first <= 63 {
		return packetDTLS, stunInfo{}
	}
	if len(b) < 20 || b[0]&0xC0 != 0 || binary.BigEndian.Uint32(b[4:8]) != stunMagicCookie {
		return packetOther, stunInfo{}
	}
	length := int(binary.BigEndian.Uint16(b[2:4]))
	if length%4 != 0 || 20+length > len(b) {
		return packetOther, stunInfo{}
	}
	t := binary.BigEndian.Uint16(b[0:2])
	info := stunInfo{
		class:  uint8(((t >> 7) & 0x2) | ((t >> 4) & 0x1)),
		method: (t & 0x000F) | ((t & 0x00E0) >> 1) | ((t & 0x3E00) >> 2),
	}
	if info.method != stunMethodBinding {
		return packetSTUN, info
	}
	sum := sha256.Sum256(b[8:20])
	info.fingerprint = binary.BigEndian.Uint32(sum[:4])
	end := 20 + length
	for offset, attributes := 20, 0; offset+4 <= end && attributes < 64; attributes++ {
		typ := binary.BigEndian.Uint16(b[offset : offset+2])
		size := int(binary.BigEndian.Uint16(b[offset+2 : offset+4]))
		value := offset + 4
		if value+size > end {
			break
		}
		switch typ {
		case 0x0006:
			info.username = true
		case 0x0008:
			info.integrity = true
		case 0x0025:
			info.nominating = true
		case 0x0009:
			if size >= 4 {
				info.errorCode = uint16(b[value+2]&0x7)*100 + uint16(b[value+3])
			}
		}
		offset = value + (size+3)&^3
	}
	return packetSTUN, info
}

func fingerprintHex(fp uint32) string {
	var raw [4]byte
	binary.BigEndian.PutUint32(raw[:], fp)
	return hex.EncodeToString(raw[:])
}

type txRecord struct {
	at         int64
	fp         uint32
	out        bool
	class      uint8
	kind       uint8
	errorCode  uint16
	nominating bool
	writeErr   string
}

type socketTrace struct {
	registry *socketRegistry
	// local is used only to match candidates and is never reported.
	local    netip.AddrPort
	family   string
	class    string
	iface    localInterface
	hasIface bool
	opened   time.Time
	closed   atomic.Int64

	peerReqIn, peerReqOut, successIn, successOut, errorIn, errorOut atomic.Int64
	serverReqOut, serverRespIn, turnIn, turnOut                     atomic.Int64
	dtlsIn, dtlsOut, otherIn, otherOut, readErrors, writeErrors     atomic.Int64
	firstDTLSIn, firstDTLSOut                                       atomic.Int64
	serverWriteFailures                                             atomic.Int64
	gatherAccounted                                                 atomic.Bool

	mu        sync.Mutex
	lastError string
	tx        [maxSocketTransactions]txRecord
	txNext    int
	txCount   int
	// failures keeps destinations internally to match candidate pairs; only
	// their classes are reported.
	failures        map[failureKey]*writeFailure
	failuresOmitted int64
}

type failureKey struct {
	dest  netip.AddrPort
	kind  string
	class string
}

type writeFailure struct {
	count int64
	// requests counts failed connectivity-check requests, as distinct from
	// replies, which macOS may allow for checks that arrived.
	requests    int64
	first, last time.Time
	onLink      bool
	onLinkIface string
}

// packetKindName names the failing datagram: a STUN kind, dtls or other.
func packetKindName(kind packetKind, info stunInfo) string {
	switch kind {
	case packetSTUN:
		return stunKindName(info.kind())
	case packetDTLS:
		return "dtls"
	}
	return "other"
}

func normalizeDestination(dest netip.AddrPort) netip.AddrPort {
	if !dest.IsValid() {
		return dest
	}
	return netip.AddrPortFrom(dest.Addr().Unmap().WithZone(""), dest.Port())
}

func addrPortOf(addr net.Addr) netip.AddrPort {
	if udp, ok := addr.(*net.UDPAddr); ok && udp != nil {
		return udp.AddrPort()
	}
	return netip.AddrPort{}
}

func (s *socketTrace) observe(out bool, b []byte, dest netip.AddrPort, writeErr error) {
	kind, info := classifyPacket(b)
	if writeErr != nil {
		s.writeFailed(writeErr, kind, info, dest)
		return
	}
	switch kind {
	case packetDTLS:
		counter, first := &s.dtlsIn, &s.firstDTLSIn
		if out {
			counter, first = &s.dtlsOut, &s.firstDTLSOut
		}
		counter.Add(1)
		if first.Load() == 0 {
			first.CompareAndSwap(0, time.Now().UnixNano())
		}
	case packetOther:
		if out {
			s.otherOut.Add(1)
		} else {
			s.otherIn.Add(1)
		}
	case packetSTUN:
		s.observeSTUN(out, info, "")
	}
}

func (s *socketTrace) observeSTUN(out bool, info stunInfo, writeErr string) {
	kind := info.kind()
	if writeErr == "" {
		switch {
		case kind == stunTURN && out:
			s.turnOut.Add(1)
		case kind == stunTURN:
			s.turnIn.Add(1)
		case kind == stunServer && info.class == stunRequest && out:
			s.serverReqOut.Add(1)
		case kind == stunServer && !out && (info.class == stunSuccess || info.class == stunError):
			if s.serverRespIn.Add(1) == 1 && s.registry != nil {
				s.registry.gathered(s, true)
			}
		case info.class == stunRequest && out:
			s.peerReqOut.Add(1)
		case info.class == stunRequest:
			s.peerReqIn.Add(1)
		case info.class == stunSuccess && out:
			s.successOut.Add(1)
		case info.class == stunSuccess:
			s.successIn.Add(1)
		case info.class == stunError && out:
			s.errorOut.Add(1)
		case info.class == stunError:
			s.errorIn.Add(1)
		}
	}
	if kind == stunTURN || info.class == stunIndication {
		return
	}
	now := time.Now()
	if now.Sub(s.opened) > socketRecordWindow && info.class != stunError && writeErr == "" {
		return
	}
	s.mu.Lock()
	s.tx[s.txNext] = txRecord{at: now.UnixNano(), fp: info.fingerprint, out: out, class: info.class, kind: kind, errorCode: info.errorCode, nominating: info.nominating, writeErr: writeErr}
	s.txNext = (s.txNext + 1) % maxSocketTransactions
	s.txCount = min(s.txCount+1, maxSocketTransactions)
	s.mu.Unlock()
}

// writeFailed records a send that the socket refused. Pion treats ICE and
// data send failures as successful writes, so this is their only record.
func (s *socketTrace) writeFailed(err error, kind packetKind, info stunInfo, dest netip.AddrPort) {
	class := socketErrorClass(err)
	if class == "closed" {
		return
	}
	s.writeErrors.Add(1)
	dest = normalizeDestination(dest)
	name := packetKindName(kind, info)
	var onLink bool
	var onLinkIface localInterface
	if s.registry != nil && dest.IsValid() {
		onLink, onLinkIface = s.registry.interfaces.onLink(dest.Addr())
	}
	now := time.Now()
	key := failureKey{dest: dest, kind: name, class: class}
	var request int64
	if kind == packetSTUN && info.class == stunRequest {
		request = 1
	}
	s.mu.Lock()
	s.lastError = class
	if failure := s.failures[key]; failure != nil {
		failure.count++
		failure.requests += request
		failure.last = now
	} else if len(s.failures) < maxSocketWriteFailures {
		if s.failures == nil {
			s.failures = map[failureKey]*writeFailure{}
		}
		s.failures[key] = &writeFailure{count: 1, requests: request, first: now, last: now, onLink: onLink, onLinkIface: onLinkIface.name}
	} else {
		s.failuresOmitted++
	}
	s.mu.Unlock()
	if kind == packetSTUN && info.kind() == stunServer && info.class == stunRequest {
		s.serverWriteFailures.Add(1)
	}
	if s.registry != nil {
		s.registry.writeFailed(s, class, name, dest, onLink)
	}
	if kind == packetSTUN {
		s.observeSTUN(true, info, class)
	}
}

// failuresTo sums failed sends to one destination, for candidate pairs.
func (s *socketTrace) failuresTo(dest netip.AddrPort) (int64, string) {
	count, _, class := s.failureCountsTo(dest)
	return count, class
}

// failureCountsTo also returns the failed connectivity-check requests.
func (s *socketTrace) failureCountsTo(dest netip.AddrPort) (count, requests int64, class string) {
	dest = normalizeDestination(dest)
	s.mu.Lock()
	defer s.mu.Unlock()
	var last time.Time
	for key, failure := range s.failures {
		if key.dest == dest {
			count += failure.count
			requests += failure.requests
			if failure.last.After(last) {
				last, class = failure.last, key.class
			}
		}
	}
	return count, requests, class
}

func (s *socketTrace) writeFailureDetails() ([]model.SocketWriteFailure, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]model.SocketWriteFailure, 0, len(s.failures))
	for key, failure := range s.failures {
		list = append(list, model.SocketWriteFailure{
			Family: addressFamily(key.dest.Addr()), AddressClass: addressClass(key.dest.Addr()), Port: int(key.dest.Port()),
			OnLink: failure.onLink, OnLinkInterface: failure.onLinkIface, Kind: key.kind, Error: key.class,
			Count: failure.count, FirstAt: failure.first.UTC(), LastAt: failure.last.UTC(),
		})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		return list[i].FirstAt.Before(list[j].FirstAt)
	})
	return list, s.failuresOmitted
}

func (s *socketTrace) readFailed(err error) {
	if class := socketErrorClass(err); class != "closed" && class != "deadline" {
		s.readErrors.Add(1)
	}
}

func (s *socketTrace) transactions() []txRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	records := make([]txRecord, 0, s.txCount)
	start := (s.txNext - s.txCount + maxSocketTransactions) % maxSocketTransactions
	for i := range s.txCount {
		records = append(records, s.tx[(start+i)%maxSocketTransactions])
	}
	return records
}

func unixTime(nanos int64) *time.Time {
	if nanos == 0 {
		return nil
	}
	t := time.Unix(0, nanos).UTC()
	return &t
}

func stunClassName(class uint8) string {
	switch class {
	case stunRequest:
		return "request"
	case stunIndication:
		return "indication"
	case stunSuccess:
		return "success"
	default:
		return "error"
	}
}

func stunKindName(kind uint8) string {
	switch kind {
	case stunPeer:
		return "peer"
	case stunServer:
		return "server"
	default:
		return "turn"
	}
}

func direction(out bool) string {
	if out {
		return "outbound"
	}
	return "inbound"
}

func (s *socketTrace) detail() model.SocketDetail {
	s.mu.Lock()
	lastError := s.lastError
	s.mu.Unlock()
	detail := model.SocketDetail{
		Family: s.family, Port: int(s.local.Port()), AddressClass: s.class, OpenedAt: s.opened.UTC(), ClosedAt: unixTime(s.closed.Load()),
		Counters: model.SocketCounters{
			PeerRequestsIn: s.peerReqIn.Load(), PeerRequestsOut: s.peerReqOut.Load(),
			SuccessIn: s.successIn.Load(), SuccessOut: s.successOut.Load(), ErrorIn: s.errorIn.Load(), ErrorOut: s.errorOut.Load(),
			ServerRequestsOut: s.serverReqOut.Load(), ServerResponsesIn: s.serverRespIn.Load(), TURNIn: s.turnIn.Load(), TURNOut: s.turnOut.Load(),
			DTLSIn: s.dtlsIn.Load(), DTLSOut: s.dtlsOut.Load(), OtherIn: s.otherIn.Load(), OtherOut: s.otherOut.Load(),
			ReadErrors: s.readErrors.Load(), WriteErrors: s.writeErrors.Load(), LastWriteError: lastError,
			FirstDTLSInAt: unixTime(s.firstDTLSIn.Load()), FirstDTLSOutAt: unixTime(s.firstDTLSOut.Load()),
		},
	}
	if s.hasIface {
		detail.Interface, detail.InterfaceIndex, detail.InterfaceKind = s.iface.name, s.iface.index, s.iface.kind
	}
	for _, tx := range s.transactions() {
		detail.Transactions = append(detail.Transactions, model.STUNTransaction{
			At: time.Unix(0, tx.at).UTC(), Fingerprint: fingerprintHex(tx.fp), Direction: direction(tx.out),
			Kind: stunKindName(tx.kind), Class: stunClassName(tx.class), ErrorCode: int(tx.errorCode), Nominating: tx.nominating, WriteError: tx.writeErr,
		})
	}
	detail.WriteFailures, detail.WriteFailuresOmitted = s.writeFailureDetails()
	return detail
}

// stunChecks pairs peer connectivity checks with their responses on the same
// socket. STUN responses copy the request's transaction ID, so a matching
// fingerprint proves the ICE agent accepted and answered the request.
func stunChecks(sockets []*socketTrace, limit int) []model.STUNCheck {
	type key struct {
		fp  uint32
		out bool
	}
	var checks []model.STUNCheck
	for _, s := range sockets {
		records := s.transactions()
		seen := map[key]bool{}
		for _, request := range records {
			if request.kind != stunPeer || request.class != stunRequest || seen[key{request.fp, request.out}] {
				continue
			}
			seen[key{request.fp, request.out}] = true
			checks = append(checks, model.STUNCheck{Fingerprint: fingerprintHex(request.fp), Direction: direction(request.out), At: time.Unix(0, request.at).UTC(), LocalPort: int(s.local.Port()), Verdict: checkVerdict(records, request)})
		}
	}
	sort.Slice(checks, func(i, j int) bool { return checks[i].At.Before(checks[j].At) })
	if len(checks) > limit {
		checks = checks[len(checks)-limit:]
	}
	return checks
}

// checkVerdict classifies one request by the replies recorded on its socket.
// A delivered reply outranks a failed write of an earlier retransmission.
func checkVerdict(records []txRecord, request txRecord) string {
	verdict, failed := "unanswered", false
	if request.out {
		verdict = "no-response"
	}
	for _, r := range records {
		if r.fp != request.fp {
			continue
		}
		if r.out == request.out {
			// Retransmissions of the request itself.
			failed = failed || (r.class == stunRequest && r.writeErr != "")
			continue
		}
		switch {
		case r.class != stunSuccess && r.class != stunError:
		case r.writeErr != "":
			failed = true
		case r.class == stunError && r.errorCode == 487:
			return "role-conflict"
		case r.class == stunError:
			return "error-response"
		default:
			return "answered"
		}
	}
	switch {
	case failed && request.out:
		return "write-failed"
	case failed:
		return "reply-write-failed"
	}
	return verdict
}

type gatherKey struct {
	family, class, iface, kind string
}

type gatherPath struct {
	answered, unanswered, writeFailed int64
	lastAnswered                      time.Time
	lastUnanswered                    time.Time
}

type writePathKey struct {
	localFamily, localClass, localIface, localKind string
	destFamily, destClass                          string
	onLink                                         bool
	kind, class                                    string
}

type writePath struct {
	count int64
	last  time.Time
}

// socketRegistry tracks a bounded set of WebRTC sockets for one peer.
type socketRegistry struct {
	interfaces *interfaceIndex
	// fault lets tests drop, mutate or fail datagrams. It is nil in production.
	fault func(out bool, b []byte) (drop bool, err error)

	untracked         atomic.Int64
	writeErrors       atomic.Int64
	lastWriteErrorLog atomic.Int64
	// Candidate filtering, from the latest interface snapshot.
	ipv6GatheringSkipped atomic.Int64
	filterObserved       atomic.Bool
	excludedInterfaces   atomic.Int64
	excludedLinkLocalV6  atomic.Int64
	globalIPv6           atomic.Bool

	mu               sync.Mutex
	open             map[*socketTrace]struct{}
	closed           []*socketTrace
	errorClasses     map[string]int64
	paths            map[gatherKey]*gatherPath
	writePaths       map[writePathKey]*writePath
	writePathsDenied int64
}

func newSocketRegistry() *socketRegistry {
	return &socketRegistry{interfaces: newInterfaceIndex(), open: map[*socketTrace]struct{}{}, errorClasses: map[string]int64{}, paths: map[gatherKey]*gatherPath{}, writePaths: map[writePathKey]*writePath{}}
}

// track returns nil once the bound is reached; the socket keeps working.
func (r *socketRegistry) track(local net.Addr) *socketTrace {
	if r == nil {
		return nil
	}
	s := &socketTrace{registry: r, opened: time.Now()}
	if udp, ok := local.(*net.UDPAddr); ok {
		port := udp.AddrPort()
		addr := port.Addr().Unmap()
		s.local = netip.AddrPortFrom(addr, port.Port())
		s.family, s.class = addressFamily(addr), addressClass(addr)
		s.iface, s.hasIface = r.interfaces.lookup(addr)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.open) >= maxTrackedSockets {
		r.untracked.Add(1)
		return nil
	}
	r.open[s] = struct{}{}
	return s
}

func (r *socketRegistry) release(s *socketTrace) {
	if r == nil || s == nil || !s.closed.CompareAndSwap(0, time.Now().UnixNano()) {
		return
	}
	switch {
	case s.serverReqOut.Load() > 0 && s.serverRespIn.Load() == 0:
		r.gathered(s, false)
	case s.serverReqOut.Load() == 0 && s.serverWriteFailures.Load() > 0:
		r.gatherWriteFailed(s)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.open, s)
	r.closed = append(r.closed, s)
	r.pruneClosedLocked(time.Now())
}

func (r *socketRegistry) pruneClosedLocked(now time.Time) {
	drop := max(0, len(r.closed)-maxClosedSockets)
	for drop < len(r.closed) && now.Sub(time.Unix(0, r.closed[drop].closed.Load())) > closedSocketRetention {
		drop++
	}
	if drop > 0 {
		r.closed = append(r.closed[:0], r.closed[drop:]...)
	}
}

// gathered records whether a socket's STUN server bindings were answered,
// once per socket, keyed by the local path rather than the server address.
func (r *socketRegistry) gathered(s *socketTrace, answered bool) {
	if !s.gatherAccounted.CompareAndSwap(false, true) {
		return
	}
	key := gatherKey{family: s.family, class: s.class}
	if s.hasIface {
		key.iface, key.kind = s.iface.name, s.iface.kind
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	path := r.paths[key]
	if path == nil {
		if len(r.paths) >= maxGatheringPaths {
			return
		}
		path = &gatherPath{}
		r.paths[key] = path
	}
	if answered {
		path.answered++
		path.lastAnswered = now
	} else {
		path.unanswered++
		path.lastUnanswered = now
	}
}

func (r *socketRegistry) candidateFilter(snapshot candidateSnapshot) {
	r.excludedInterfaces.Store(int64(snapshot.excludedInterfaces))
	r.excludedLinkLocalV6.Store(int64(snapshot.excludedLinkLocalV6))
	r.globalIPv6.Store(snapshot.globalIPv6)
	r.filterObserved.Store(true)
}

// gatherWriteFailed records a gathering socket whose server bindings were
// never sent, once per socket.
func (r *socketRegistry) gatherWriteFailed(s *socketTrace) {
	if !s.gatherAccounted.CompareAndSwap(false, true) {
		return
	}
	key := gatherKey{family: s.family, class: s.class}
	if s.hasIface {
		key.iface, key.kind = s.iface.name, s.iface.kind
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	path := r.paths[key]
	if path == nil {
		if len(r.paths) >= maxGatheringPaths {
			return
		}
		path = &gatherPath{}
		r.paths[key] = path
	}
	path.writeFailed++
	path.lastUnanswered = now
}

func (r *socketRegistry) writeFailed(s *socketTrace, class, kind string, dest netip.AddrPort, onLink bool) {
	total := r.writeErrors.Add(1)
	key := writePathKey{localFamily: s.family, localClass: s.class, destFamily: addressFamily(dest.Addr()), destClass: addressClass(dest.Addr()), onLink: onLink, kind: kind, class: class}
	if s.hasIface {
		key.localIface, key.localKind = s.iface.name, s.iface.kind
	}
	now := time.Now()
	r.mu.Lock()
	r.errorClasses[class]++
	if path := r.writePaths[key]; path != nil {
		path.count++
		path.last = now
	} else if len(r.writePaths) < maxWriteFailurePaths {
		r.writePaths[key] = &writePath{count: 1, last: now}
	} else {
		r.writePathsDenied++
	}
	r.mu.Unlock()
	last := r.lastWriteErrorLog.Load()
	if now.UnixNano()-last > int64(socketLogInterval) && r.lastWriteErrorLog.CompareAndSwap(last, now.UnixNano()) {
		// A send on one path can fail even when the peer connection succeeds.
		slog.Debug("WebRTC UDP write failed", "error", class, "packet", kind, "family", s.family, "localAddressClass", s.class, "interface", key.localIface, "interfaceKind", key.localKind,
			"destinationFamily", key.destFamily, "destinationAddressClass", key.destClass, "onLink", onLink, "writeErrors", total)
	}
}

// find returns the socket bound to a candidate's base address while the
// attempt ran. A wildcard socket matches any address of its family.
func (r *socketRegistry) find(base netip.AddrPort, started time.Time) *socketTrace {
	if r == nil || !base.IsValid() {
		return nil
	}
	base = netip.AddrPortFrom(base.Addr().Unmap(), base.Port())
	match := func(s *socketTrace) bool {
		if s.local.Port() != base.Port() {
			return false
		}
		if closed := s.closed.Load(); closed != 0 && closed < started.UnixNano() {
			return false
		}
		if s.local.Addr() == base.Addr() {
			return true
		}
		return s.local.Addr().IsUnspecified() && s.family == addressFamily(base.Addr())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for s := range r.open {
		if match(s) {
			return s
		}
	}
	for i := len(r.closed) - 1; i >= 0; i-- {
		if match(r.closed[i]) {
			return r.closed[i]
		}
	}
	return nil
}

func (r *socketRegistry) openCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.open)
}

func (r *socketRegistry) summary() model.STUNSocketSummary {
	if r == nil {
		return model.STUNSocketSummary{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneClosedLocked(time.Now())
	summary := model.STUNSocketSummary{Open: len(r.open), Untracked: r.untracked.Load(), ClosedRetained: len(r.closed), WriteErrors: r.writeErrors.Load()}
	if len(r.errorClasses) != 0 {
		summary.WriteErrorClasses = make(map[string]int64, len(r.errorClasses))
		for class, count := range r.errorClasses {
			summary.WriteErrorClasses[class] = count
		}
	}
	for key, path := range r.paths {
		entry := model.STUNGatheringPath{Family: key.family, AddressClass: key.class, Interface: key.iface, InterfaceKind: key.kind, Answered: path.answered, Unanswered: path.unanswered, WriteFailed: path.writeFailed}
		if !path.lastAnswered.IsZero() {
			t := path.lastAnswered.UTC()
			entry.LastAnsweredAt = &t
		}
		if !path.lastUnanswered.IsZero() {
			t := path.lastUnanswered.UTC()
			entry.LastUnansweredAt = &t
		}
		summary.Gathering = append(summary.Gathering, entry)
	}
	for key, path := range r.writePaths {
		summary.WriteFailurePaths = append(summary.WriteFailurePaths, model.WriteFailurePath{
			LocalFamily: key.localFamily, LocalAddressClass: key.localClass, LocalInterface: key.localIface, LocalInterfaceKind: key.localKind,
			DestinationFamily: key.destFamily, DestinationAddressClass: key.destClass, OnLink: key.onLink, Kind: key.kind, Error: key.class,
			Count: path.count, LastAt: path.last.UTC(),
		})
	}
	sort.Slice(summary.WriteFailurePaths, func(i, j int) bool {
		a, b := summary.WriteFailurePaths[i], summary.WriteFailurePaths[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.LastAt.After(b.LastAt)
	})
	summary.WriteFailurePathsOmitted = r.writePathsDenied
	if r.filterObserved.Load() {
		summary.CandidateFilter = &model.CandidateFilterSummary{
			ExcludedInterfaces: int(r.excludedInterfaces.Load()), ExcludedLinkLocalIPv6: int(r.excludedLinkLocalV6.Load()),
			GlobalIPv6: r.globalIPv6.Load(), IPv6GatheringSkipped: r.ipv6GatheringSkipped.Load(),
		}
	}
	sort.Slice(summary.Gathering, func(i, j int) bool {
		a, b := summary.Gathering[i], summary.Gathering[j]
		if a.Family != b.Family {
			return a.Family < b.Family
		}
		if a.Interface != b.Interface {
			return a.Interface < b.Interface
		}
		return a.AddressClass < b.AddressClass
	})
	return summary
}

// tracedUDPConn observes a WebRTC UDP socket. It holds the socket as a field,
// not an embedded value, so no unobserved read or write method is promoted.
// It implements ice.AddrPortReaderWriter, keeping Pion's allocation-free path.
// Pion reads ECN marks only from a raw *net.UDPConn, so wrapped sockets do not
// report ECN; neither Pion's data-channel stack nor Control consumes them.
type tracedUDPConn struct {
	conn  *net.UDPConn
	trace *socketTrace
	fault func(out bool, b []byte) (bool, error)
}

var (
	_ transport.UDPConn        = (*tracedUDPConn)(nil)
	_ ice.AddrPortReaderWriter = (*tracedUDPConn)(nil)
	_ net.PacketConn           = (*tracedPacketConn)(nil)
)

func (r *socketRegistry) wrapUDP(conn *net.UDPConn) transport.UDPConn {
	trace := r.track(conn.LocalAddr())
	if trace == nil {
		return conn
	}
	return &tracedUDPConn{conn: conn, trace: trace, fault: r.fault}
}

func (c *tracedUDPConn) inbound(b []byte, n int, err error) (drop bool) {
	if err != nil {
		c.trace.readFailed(err)
		return false
	}
	if c.fault != nil {
		if drop, _ := c.fault(false, b[:n]); drop {
			return true
		}
	}
	c.trace.observe(false, b[:n], netip.AddrPort{}, nil)
	return false
}

// outbound records the send and, on failure, its destination, which is
// matched to candidate pairs but reported only by class.
func (c *tracedUDPConn) outbound(b []byte, dest netip.AddrPort, write func() error) error {
	if c.fault != nil {
		if _, err := c.fault(true, b); err != nil {
			c.trace.observe(true, b, dest, err)
			return err
		}
	}
	err := write()
	c.trace.observe(true, b, dest, err)
	return err
}

func (c *tracedUDPConn) Close() error {
	err := c.conn.Close()
	c.trace.registry.release(c.trace)
	return err
}

func (c *tracedUDPConn) LocalAddr() net.Addr                { return c.conn.LocalAddr() }
func (c *tracedUDPConn) RemoteAddr() net.Addr               { return c.conn.RemoteAddr() }
func (c *tracedUDPConn) SetDeadline(t time.Time) error      { return c.conn.SetDeadline(t) }
func (c *tracedUDPConn) SetReadDeadline(t time.Time) error  { return c.conn.SetReadDeadline(t) }
func (c *tracedUDPConn) SetWriteDeadline(t time.Time) error { return c.conn.SetWriteDeadline(t) }
func (c *tracedUDPConn) SetReadBuffer(bytes int) error      { return c.conn.SetReadBuffer(bytes) }
func (c *tracedUDPConn) SetWriteBuffer(bytes int) error     { return c.conn.SetWriteBuffer(bytes) }

func (c *tracedUDPConn) Read(b []byte) (int, error) {
	for {
		n, err := c.conn.Read(b)
		if !c.inbound(b, n, err) {
			return n, err
		}
	}
}

func (c *tracedUDPConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.conn.ReadFrom(b)
		if !c.inbound(b, n, err) {
			return n, addr, err
		}
	}
}

func (c *tracedUDPConn) ReadFromUDP(b []byte) (int, *net.UDPAddr, error) {
	for {
		n, addr, err := c.conn.ReadFromUDP(b)
		if !c.inbound(b, n, err) {
			return n, addr, err
		}
	}
}

func (c *tracedUDPConn) ReadMsgUDP(b, oob []byte) (int, int, int, *net.UDPAddr, error) {
	for {
		n, oobn, flags, addr, err := c.conn.ReadMsgUDP(b, oob)
		if !c.inbound(b, n, err) {
			return n, oobn, flags, addr, err
		}
	}
}

func (c *tracedUDPConn) ReadFromAddrPort(b []byte) (int, netip.AddrPort, error) {
	for {
		n, addr, err := c.conn.ReadFromUDPAddrPort(b)
		if !c.inbound(b, n, err) {
			return n, addr, err
		}
	}
}

func (c *tracedUDPConn) Write(b []byte) (n int, err error) {
	err = c.outbound(b, addrPortOf(c.conn.RemoteAddr()), func() (e error) { n, e = c.conn.Write(b); return e })
	return n, err
}

func (c *tracedUDPConn) WriteTo(b []byte, addr net.Addr) (n int, err error) {
	err = c.outbound(b, addrPortOf(addr), func() (e error) { n, e = c.conn.WriteTo(b, addr); return e })
	return n, err
}

func (c *tracedUDPConn) WriteToUDP(b []byte, addr *net.UDPAddr) (n int, err error) {
	err = c.outbound(b, addrPortOf(addr), func() (e error) { n, e = c.conn.WriteToUDP(b, addr); return e })
	return n, err
}

func (c *tracedUDPConn) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (n, oobn int, err error) {
	dest := addrPortOf(addr)
	if addr == nil {
		dest = addrPortOf(c.conn.RemoteAddr())
	}
	err = c.outbound(b, dest, func() (e error) { n, oobn, e = c.conn.WriteMsgUDP(b, oob, addr); return e })
	return n, oobn, err
}

func (c *tracedUDPConn) WriteToAddrPort(b []byte, addr netip.AddrPort) (n int, err error) {
	err = c.outbound(b, addr, func() (e error) { n, e = c.conn.WriteToUDPAddrPort(b, addr); return e })
	return n, err
}

// tracedPacketConn observes TURN client sockets opened through ListenPacket.
type tracedPacketConn struct {
	net.PacketConn
	udp *tracedUDPConn
}

func (r *socketRegistry) wrapPacket(conn net.PacketConn) net.PacketConn {
	udp, ok := conn.(*net.UDPConn)
	if !ok {
		return conn
	}
	wrapped, ok := r.wrapUDP(udp).(*tracedUDPConn)
	if !ok {
		return conn
	}
	return &tracedPacketConn{PacketConn: conn, udp: wrapped}
}

func (c *tracedPacketConn) ReadFrom(b []byte) (int, net.Addr, error) { return c.udp.ReadFrom(b) }
func (c *tracedPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	return c.udp.WriteTo(b, addr)
}
func (c *tracedPacketConn) Close() error { return c.udp.Close() }
