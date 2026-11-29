package transport

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
)

func buildSTUN(t testing.TB, setters ...stun.Setter) *stun.Message {
	t.Helper()
	msg, err := stun.Build(append([]stun.Setter{stun.TransactionID}, setters...)...)
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func wantFingerprint(msg *stun.Message) uint32 {
	sum := sha256.Sum256(msg.TransactionID[:])
	return binary.BigEndian.Uint32(sum[:4])
}

func TestClassifyPacketReadsOnlyHeadersAndAttributeTypes(t *testing.T) {
	peerCheck := buildSTUN(t, stun.BindingRequest, stun.NewUsername("remote:local"), stun.RawAttribute{Type: stun.AttrUseCandidate}, stun.NewShortTermIntegrity("password"), stun.Fingerprint)
	peerReply := buildSTUN(t, stun.BindingSuccess, stun.NewShortTermIntegrity("password"), stun.Fingerprint)
	roleConflict := buildSTUN(t, stun.BindingError, stun.ErrorCodeAttribute{Code: stun.CodeRoleConflict, Reason: []byte("Role Conflict")}, stun.NewShortTermIntegrity("password"), stun.Fingerprint)
	serverBinding := buildSTUN(t, stun.BindingRequest, stun.Fingerprint)
	allocate := buildSTUN(t, stun.NewType(stun.MethodAllocate, stun.ClassRequest))
	truncated := append([]byte(nil), peerCheck.Raw[:len(peerCheck.Raw)-4]...)
	for _, tc := range []struct {
		name  string
		raw   []byte
		kind  packetKind
		check func(stunInfo) bool
	}{
		{"peer check", peerCheck.Raw, packetSTUN, func(i stunInfo) bool {
			return i.class == stunRequest && i.kind() == stunPeer && i.nominating && i.fingerprint == wantFingerprint(peerCheck)
		}},
		{"peer reply", peerReply.Raw, packetSTUN, func(i stunInfo) bool { return i.class == stunSuccess && i.kind() == stunPeer && !i.username }},
		{"role conflict", roleConflict.Raw, packetSTUN, func(i stunInfo) bool { return i.class == stunError && i.errorCode == 487 && i.kind() == stunPeer }},
		{"server binding", serverBinding.Raw, packetSTUN, func(i stunInfo) bool { return i.kind() == stunServer && i.class == stunRequest }},
		{"turn", allocate.Raw, packetSTUN, func(i stunInfo) bool { return i.kind() == stunTURN && i.fingerprint == 0 }},
		{"dtls", []byte{22, 0xfe, 0xfd, 0, 0}, packetDTLS, nil},
		{"truncated stun", truncated, packetOther, nil},
		{"channel data", []byte{0x40, 0, 0, 4, 1, 2, 3, 4}, packetOther, nil},
		{"empty", nil, packetOther, nil},
	} {
		kind, info := classifyPacket(tc.raw)
		if kind != tc.kind || (tc.check != nil && !tc.check(info)) {
			t.Fatalf("%s: kind=%d info=%+v", tc.name, kind, info)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() { classifyPacket(peerCheck.Raw) }); allocs != 0 {
		t.Fatalf("classifier allocated %.0f times per packet", allocs)
	}
}

func TestTracedUDPConnObservesWithoutChangingSocketBehavior(t *testing.T) {
	stats := &udpBufferStats{}
	registry := newSocketRegistry()
	injected := syscall.EHOSTUNREACH
	failReplies := false
	registry.fault = func(out bool, b []byte) (bool, error) {
		if kind, info := classifyPacket(b); out && failReplies && kind == packetSTUN && info.class == stunSuccess {
			return false, injected
		}
		return false, nil
	}
	network, err := newBufferedNet(&netTelemetry{buffers: stats, sockets: registry})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := network.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	traced, ok := conn.(*tracedUDPConn)
	if !ok {
		t.Fatalf("socket was not traced: %T", conn)
	}
	if _, ok := any(traced).(ice.AddrPortReaderWriter); !ok || stats.value() <= 0 {
		t.Fatal("wrapping lost the allocation-free path or buffer tuning")
	}
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	request := buildSTUN(t, stun.BindingRequest, stun.NewUsername("a:b"), stun.NewShortTermIntegrity("pwd"), stun.Fingerprint)
	if _, err := peer.WriteToUDP(request.Raw, conn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1500)
	_ = traced.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, from, err := traced.ReadFromAddrPort(buf)
	if err != nil || n != len(request.Raw) {
		t.Fatal(n, err)
	}
	// Building from the request copies its transaction ID, as ICE agents do.
	reply, err := stun.Build(request, stun.BindingSuccess, stun.NewShortTermIntegrity("pwd"), stun.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	failReplies = true
	if _, err := traced.WriteToAddrPort(reply.Raw, from); !errors.Is(err, injected) {
		t.Fatal("injected write failure was not returned", err)
	}
	failReplies = false
	if _, err := traced.WriteTo([]byte{23, 0xfe, 0xfd}, peer.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	trace := traced.trace
	if trace.peerReqIn.Load() != 1 || trace.successOut.Load() != 0 || trace.writeErrors.Load() != 1 || trace.dtlsOut.Load() != 1 || trace.firstDTLSOut.Load() == 0 {
		t.Fatalf("counters: %+v", trace.detail().Counters)
	}
	checks := stunChecks([]*socketTrace{trace}, maxAttemptChecks)
	if len(checks) != 1 || checks[0].Verdict != "reply-write-failed" || checks[0].Direction != "inbound" || checks[0].Fingerprint != fingerprintHex(wantFingerprint(request)) {
		t.Fatalf("checks: %+v", checks)
	}
	summary := registry.summary()
	if summary.Open != 1 || summary.WriteErrors != 1 || summary.WriteErrorClasses[socketErrorClass(injected)] != 1 {
		t.Fatalf("summary: %+v", summary)
	}
	if err := traced.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := traced.WriteTo(request.Raw, peer.LocalAddr()); err == nil {
		t.Fatal("closed socket accepted a write")
	}
	if summary := registry.summary(); summary.Open != 0 || summary.ClosedRetained != 1 || summary.WriteErrors != 1 {
		t.Fatalf("closing was not recorded or a closed-socket write counted as a failure: %+v", summary)
	}
	if detail := trace.detail(); detail.ClosedAt == nil || detail.Family != "udp4" || detail.AddressClass != "loopback" || detail.InterfaceKind != interfaceLoopback {
		t.Fatalf("detail: %+v", detail)
	}
	if registry.find(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), trace.local.Port()), time.Now().Add(-time.Minute)) != trace {
		t.Fatal("candidate base did not match its socket")
	}
}

func TestSocketRegistryBoundsAndGatheringPaths(t *testing.T) {
	registry := newSocketRegistry()
	var traces []*socketTrace
	for i := range maxTrackedSockets {
		trace := registry.track(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10000 + i})
		if trace == nil {
			t.Fatal("tracked socket refused below the bound")
		}
		traces = append(traces, trace)
	}
	if registry.track(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}) != nil || registry.untracked.Load() != 1 {
		t.Fatal("socket beyond the bound was tracked")
	}
	server := buildSTUN(t, stun.BindingRequest, stun.Fingerprint)
	answer := buildSTUN(t, stun.BindingSuccess)
	traces[0].observe(true, server.Raw, netip.AddrPort{}, nil)
	traces[0].observe(false, answer.Raw, netip.AddrPort{}, nil)
	traces[1].observe(true, server.Raw, netip.AddrPort{}, nil)
	for _, trace := range traces {
		registry.release(trace)
	}
	summary := registry.summary()
	if summary.Open != 0 || summary.ClosedRetained != maxClosedSockets {
		t.Fatalf("closed sockets were not bounded: %+v", summary)
	}
	if len(summary.Gathering) != 1 || summary.Gathering[0].Answered != 1 || summary.Gathering[0].Unanswered != 1 || summary.Gathering[0].InterfaceKind != interfaceLoopback {
		t.Fatalf("gathering: %+v", summary.Gathering)
	}
	registry.mu.Lock()
	old := registry.closed[0]
	old.closed.Store(time.Now().Add(-2 * closedSocketRetention).UnixNano())
	registry.mu.Unlock()
	if summary := registry.summary(); summary.ClosedRetained != maxClosedSockets-1 {
		t.Fatal("expired closed socket was retained", summary.ClosedRetained)
	}
}

func TestCheckVerdictsMatchRepliesByTransaction(t *testing.T) {
	now := time.Now().UnixNano()
	in := func(fp uint32, class uint8, errorCode uint16, writeErr string) txRecord {
		return txRecord{at: now, fp: fp, class: class, kind: stunPeer, errorCode: errorCode, writeErr: writeErr}
	}
	out := func(fp uint32, class uint8, errorCode uint16, writeErr string) txRecord {
		r := in(fp, class, errorCode, writeErr)
		r.out = true
		return r
	}
	records := []txRecord{
		in(1, stunRequest, 0, ""), out(1, stunSuccess, 0, ""),
		in(2, stunRequest, 0, ""),
		in(3, stunRequest, 0, ""), out(3, stunError, 487, ""),
		in(4, stunRequest, 0, ""), out(4, stunSuccess, 0, "host-unreachable"),
		out(5, stunRequest, 0, ""), in(5, stunSuccess, 0, ""),
		out(6, stunRequest, 0, ""),
		out(7, stunRequest, 0, "permission-denied"),
		// A failed write followed by a delivered retransmission is answered.
		in(8, stunRequest, 0, ""), out(8, stunSuccess, 0, "no-buffer-space"), out(8, stunSuccess, 0, ""),
	}
	want := map[uint32]string{1: "answered", 2: "unanswered", 3: "role-conflict", 4: "reply-write-failed", 5: "answered", 6: "no-response", 7: "write-failed", 8: "answered"}
	for _, r := range records {
		if r.class != stunRequest {
			continue
		}
		if got := checkVerdict(records, r); got != want[r.fp] {
			t.Fatalf("fp %d: verdict %q, want %q", r.fp, got, want[r.fp])
		}
	}
}

func TestAddressAndInterfaceClassesKeepRoutingEvidenceOnly(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1": "loopback", "10.42.7.48": "private", "100.101.1.2": "cgnat", "fd7a:115c::1": "ula",
		"fe80::1": "link-local", "8.8.8.8": "global", "::": "unspecified", "::ffff:192.168.1.2": "private",
	} {
		if got := addressClass(netip.MustParseAddr(addr)); got != want {
			t.Fatalf("%s: %q, want %q", addr, got, want)
		}
	}
	for _, tc := range []struct {
		name  string
		flags net.Flags
		want  string
	}{
		{"lo0", net.FlagLoopback, interfaceLoopback},
		{"utun4", net.FlagPointToPoint, interfaceTunnel},
		{"wg0", 0, interfaceTunnel},
		{"tailscale0", 0, interfaceTunnel},
		{"WireGuard Tunnel", 0, interfaceTunnel},
		{"OpenVPN Data Channel Offload", 0, interfaceTunnel},
		{"docker0", 0, interfaceVirtual},
		{"vEthernet (WSL)", 0, interfaceVirtual},
		{"en0", 0, interfaceStandard},
		{"Ethernet 2", 0, interfaceStandard},
	} {
		if got := interfaceKind(tc.name, tc.flags); got != tc.want {
			t.Fatalf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	for name, want := range map[string]string{"en0": "en0", "utun4": "utun4", "Wi-Fi": "Wi-Fi", "Ethernet 2": "", "Bob's VPN": "", strings.Repeat("a", 17): ""} {
		if got := safeInterfaceName(name); got != want {
			t.Fatalf("%q: %q, want %q", name, got, want)
		}
	}
}

func fakeInterfaces(registry *socketRegistry) {
	registry.interfaces.list = func() ([]interfaceAddrs, error) {
		cidr := func(value string) net.Addr {
			ip, network, err := net.ParseCIDR(value)
			if err != nil {
				panic(err)
			}
			network.IP = ip
			return network
		}
		return []interfaceAddrs{
			{name: "lo0", index: 1, flags: net.FlagLoopback, addrs: []net.Addr{cidr("127.0.0.1/8")}},
			{name: "en0", index: 4, addrs: []net.Addr{cidr("10.42.7.48/24"), cidr("fe80::1/64")}},
			{name: "en1", index: 5, addrs: []net.Addr{cidr("fe80::2/64")}},
			// A point-to-point tunnel address is a host route, not a subnet.
			{name: "utun4", index: 9, flags: net.FlagPointToPoint, addrs: []net.Addr{cidr("100.100.1.2/32")}},
		}, nil
	}
}

func TestWriteFailuresRecordDestinationClassesNotAddresses(t *testing.T) {
	registry := newSocketRegistry()
	fakeInterfaces(registry)
	registry.fault = func(out bool, b []byte) (bool, error) {
		if out {
			return false, syscall.EHOSTUNREACH
		}
		return false, nil
	}
	network, err := newBufferedNet(&netTelemetry{sockets: registry})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := network.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	traced := conn.(*tracedUDPConn)
	defer func() { _ = traced.Close() }()
	check := buildSTUN(t, stun.BindingRequest, stun.NewUsername("remote:local"), stun.NewShortTermIntegrity("pwd"), stun.Fingerprint)
	onLink := netip.MustParseAddrPort("10.42.7.55:5000")
	overlay := netip.MustParseAddrPort("100.101.2.3:6000")
	for range 3 {
		if _, err := traced.WriteToAddrPort(check.Raw, onLink); !errors.Is(err, syscall.EHOSTUNREACH) {
			t.Fatal("injected failure was not returned", err)
		}
	}
	if _, err := traced.WriteTo([]byte{23, 0xfe, 0xfd}, net.UDPAddrFromAddrPort(overlay)); err == nil {
		t.Fatal("injected DTLS failure was not returned")
	}
	if _, err := traced.WriteToUDP(check.Raw, &net.UDPAddr{IP: net.ParseIP("fe80::9"), Port: 7000, Zone: "en1"}); err == nil {
		t.Fatal("injected link-local failure was not returned")
	}
	class := socketErrorClass(syscall.EHOSTUNREACH)
	failures, omitted := traced.trace.writeFailureDetails()
	if len(failures) != 3 || omitted != 0 {
		t.Fatalf("failures: %+v omitted %d", failures, omitted)
	}
	first := failures[0]
	if first.Count != 3 || first.Family != "udp4" || first.AddressClass != "private" || first.Port != 5000 || !first.OnLink || first.OnLinkInterface != "en0" || first.Kind != "peer" || first.Error != class {
		t.Fatalf("on-link failure: %+v", first)
	}
	for _, failure := range failures[1:] {
		switch failure.AddressClass {
		case "cgnat":
			if failure.OnLink || failure.Kind != "dtls" || failure.Port != 6000 {
				t.Fatalf("tunnel host route treated as a subnet: %+v", failure)
			}
		case "link-local":
			// Every interface has fe80::/64, so the destination is on-link
			// without naming one.
			if !failure.OnLink || failure.OnLinkInterface != "" || failure.Family != "udp6" {
				t.Fatalf("link-local failure: %+v", failure)
			}
		default:
			t.Fatalf("unexpected failure: %+v", failure)
		}
	}
	if count, last := traced.trace.failuresTo(netip.MustParseAddrPort("[::ffff:10.42.7.55]:5000")); count != 3 || last != class {
		t.Fatal("mapped destination did not match its failures", count, last)
	}
	// Failed replies count as failures but not as failed checks.
	reply, err := stun.Build(check, stun.BindingSuccess, stun.NewShortTermIntegrity("pwd"), stun.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = traced.WriteToAddrPort(reply.Raw, onLink)
	if count, requests, _ := traced.trace.failureCountsTo(onLink); count != 4 || requests != 3 {
		t.Fatalf("failures=%d requests=%d", count, requests)
	}
	// Further destinations beyond the bound are counted, not retained.
	for port := range 10 {
		_, _ = traced.WriteToAddrPort(check.Raw, netip.AddrPortFrom(netip.MustParseAddr("192.0.2.10"), uint16(9000+port)))
	}
	if failures, omitted := traced.trace.writeFailureDetails(); len(failures) != maxSocketWriteFailures || omitted != 5 {
		t.Fatalf("bound: %d retained, %d omitted", len(failures), omitted)
	}
	summary := registry.summary()
	if summary.WriteErrors != 16 || len(summary.WriteFailurePaths) != 4 {
		t.Fatalf("paths: %+v", summary.WriteFailurePaths)
	}
	if top := summary.WriteFailurePaths[0]; top.Count != 10 || top.DestinationAddressClass != "global" || top.LocalInterface != "lo0" || top.LocalInterfaceKind != interfaceLoopback || top.OnLink {
		t.Fatalf("top path: %+v", top)
	}
	encoded, err := json.Marshal([]any{traced.trace.detail(), summary})
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"10.42.7.55", "100.101.2.3", "fe80::9", "192.0.2.10", "127.0.0.1"} {
		if strings.Contains(string(encoded), address) {
			t.Fatalf("diagnostics contain %s", address)
		}
	}
}

func TestWriteFailurePathsAndGatheringWritesAreBounded(t *testing.T) {
	registry := newSocketRegistry()
	fakeInterfaces(registry)
	trace := registry.track(&net.UDPAddr{IP: net.IPv4(10, 42, 7, 48), Port: 40000})
	dest := netip.MustParseAddrPort("203.0.113.7:3478")
	for i := range maxWriteFailurePaths + 8 {
		registry.writeFailed(trace, "class-"+strconv.Itoa(i), "server", dest, false)
	}
	if summary := registry.summary(); len(summary.WriteFailurePaths) != maxWriteFailurePaths || summary.WriteFailurePathsOmitted != 8 {
		t.Fatalf("paths=%d omitted=%d", len(summary.WriteFailurePaths), summary.WriteFailurePathsOmitted)
	}
	// A STUN server binding that never left the socket is a gathering
	// write failure, not an unanswered binding.
	gathering := registry.track(&net.UDPAddr{IP: net.IPv4(10, 42, 7, 48), Port: 40001})
	server := buildSTUN(t, stun.BindingRequest, stun.Fingerprint)
	gathering.observe(true, server.Raw, dest, syscall.ENETUNREACH)
	registry.release(gathering)
	var path *model.STUNGatheringPath
	for _, entry := range registry.summary().Gathering {
		if entry.Interface == "en0" {
			path = &entry
		}
	}
	if path == nil || path.WriteFailed != 1 || path.Unanswered != 0 || path.InterfaceKind != interfaceStandard {
		t.Fatalf("gathering: %+v", path)
	}
}

func BenchmarkTracedUDPConnDTLSObserve(b *testing.B) {
	registry := newSocketRegistry()
	trace := registry.track(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9})
	packet := make([]byte, 1200)
	packet[0] = 23
	b.ReportAllocs()
	for b.Loop() {
		trace.observe(false, packet, netip.AddrPort{}, nil)
	}
}
