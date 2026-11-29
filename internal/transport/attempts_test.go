package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"
)

// loopbackTelemetryAPI is loopbackWebRTCAPI with the peer's socket telemetry.
func loopbackTelemetryAPI(p *Peer, trickle bool) *webrtc.API {
	settings := webRTCSettings(p.cfg.DirectTimeout, trickle, p.telemetry)
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	return dataChannelAPI(settings)
}

func attemptPeers(t *testing.T, ctx context.Context, direct time.Duration, fault func(out bool, b []byte) (bool, error)) (*Peer, *Peer) {
	t.Helper()
	const token = "direct-attempt-test-token-1234567890"
	g, err := gateway.New(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)
	makePeer := func(name string, fault func(bool, []byte) (bool, error)) *Peer {
		id, err := identity.Generate()
		if err != nil {
			t.Fatal(err)
		}
		p := New(Config{Gateway: server.URL, Token: token, Identity: id, DirectTimeout: direct, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}}, func(_ string, conn net.Conn) { _, _ = io.Copy(conn, conn) })
		p.telemetry.sockets.fault = fault
		p.api, p.trickleAPI = loopbackTelemetryAPI(p, false), loopbackTelemetryAPI(p, true)
		p.networkSnapshot = func() (string, error) { return "unchanged", nil }
		if err := p.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	return makePeer("caller", fault), makePeer("receiver", nil)
}

func latestAttempt(t *testing.T, ctx context.Context, p *Peer, peer string) model.DirectAttempt {
	t.Helper()
	var attempt model.DirectAttempt
	waitFor(t, ctx, func() bool {
		report := p.DirectAttempts(peer)
		if len(report.Peers) != 1 || len(report.Peers[0].Recent) == 0 {
			return false
		}
		attempt = report.Peers[0].Recent[0]
		return true
	})
	return attempt
}

func peerRequest(b []byte) bool {
	kind, info := classifyPacket(b)
	return kind == packetSTUN && info.kind() == stunPeer && info.class == stunRequest
}

// corruptIntegrity flips one MESSAGE-INTEGRITY byte, so Pion discards the
// request before candidate-pair selection.
func corruptIntegrity(b []byte) {
	end := 20 + int(binary.BigEndian.Uint16(b[2:4]))
	for offset := 20; offset+4 <= end; {
		typ, size := binary.BigEndian.Uint16(b[offset:]), int(binary.BigEndian.Uint16(b[offset+2:]))
		if typ == 0x0008 && size > 0 {
			b[offset+4] ^= 0xff
			return
		}
		offset += 4 + (size+3)&^3
	}
}

func echoOnce(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	var got [4]byte
	if _, err := io.ReadFull(conn, got[:]); err != nil || string(got[:]) != "ping" {
		t.Fatal(got, err)
	}
}

func requireSignals(t *testing.T, attempt model.DirectAttempt, signals ...string) {
	t.Helper()
	for _, signal := range signals {
		if !slices.Contains(attempt.Signals, signal) {
			t.Fatalf("missing signal %q: %+v", signal, attempt)
		}
	}
}

func TestDirectAttemptRecordsEstablishedSetupWithoutAddresses(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, b := attemptPeers(t, ctx, 10*time.Second, nil)
	conn, err := a.Open(ctx, b.IdentityID())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if conn.(*sessionStream).mode != "webrtc" {
		t.Fatal("loopback setup did not use WebRTC")
	}
	echoOnce(t, conn)
	offer := latestAttempt(t, ctx, a, b.IdentityID())
	if offer.Outcome != "established" || offer.Role != roleOfferer || offer.Trigger != triggerInitial || offer.Route == nil || offer.Route.Kind != "direct" {
		t.Fatalf("offerer record: %+v", offer)
	}
	var stages []string
	for _, stage := range offer.Stages {
		stages = append(stages, stage.Name)
	}
	for _, stage := range []string{"offer", "signaled", "answered", "checking", "ice-connected", "connected", "channel-open", "tls", "established"} {
		if !slices.Contains(stages, stage) {
			t.Fatalf("missing stage %q in %v", stage, stages)
		}
	}
	if offer.Pairs == nil || offer.Pairs.Succeeded == 0 || offer.Pairs.ResponsesReceived == 0 || len(offer.Sockets) == 0 || offer.States == nil {
		t.Fatalf("missing pair or socket evidence: %+v", offer)
	}
	if offer.Sockets[0].AddressClass != "loopback" || offer.Sockets[0].Counters.PeerRequestsOut == 0 || offer.Sockets[0].Counters.DTLSOut == 0 {
		t.Fatalf("socket: %+v", offer.Sockets[0])
	}
	answered := false
	for _, check := range offer.Checks {
		answered = answered || (check.Direction == "outbound" && check.Verdict == "answered")
	}
	if !answered {
		t.Fatalf("no answered outbound check: %+v", offer.Checks)
	}
	answer := latestAttempt(t, ctx, b, a.IdentityID())
	if answer.Outcome != "established" || answer.Role != roleAnswerer || answer.Trigger != triggerIncoming {
		t.Fatalf("answerer record: %+v", answer)
	}
	if brief := a.DirectAttempts(""); len(brief.Peers) != 1 || brief.Peers[0].Last == nil || brief.Peers[0].Last.PairList != nil || brief.Peers[0].Name != "receiver" {
		t.Fatalf("default view: %+v", brief)
	}
	if stats := a.Stats(); stats.DirectAttempts != 1 || stats.DirectFailures != 0 || stats.STUNSocketsOpen == 0 {
		t.Fatalf("counters: %+v", stats)
	}
	encoded, err := json.Marshal([]any{a.DirectAttempts(""), a.DirectAttempts(b.IdentityID()), a.STUNSockets(), a.SessionStats(), b.DirectAttempts(a.IdentityID())})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"127.0.0.1", "a=candidate", "ice-ufrag", "ice-pwd", "fingerprint:sha-256"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("diagnostics contain %q", forbidden)
		}
	}
	if len(encoded) > 256<<10 {
		t.Fatalf("diagnostics are %d bytes", len(encoded))
	}
}

func TestDirectAttemptDistinguishesUnreadRejectedAndFailedReplies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		fault   func(out bool, b []byte) (bool, error)
		offerer []string
		verdict string
	}{
		{
			// Requests reach the host but never the socket, such as a tunnel
			// or firewall dropping inbound UDP.
			name:    "unread",
			fault:   func(out bool, b []byte) (bool, error) { return !out && peerRequest(b), nil },
			offerer: []string{"inbound-checks-absent"},
		},
		{
			name: "rejected",
			fault: func(out bool, b []byte) (bool, error) {
				if !out && peerRequest(b) {
					corruptIntegrity(b)
				}
				return false, nil
			},
			offerer: []string{"inbound-checks-unanswered", "inbound-rejected-before-selection"},
			verdict: "unanswered",
		},
		{
			name: "reply-failed",
			fault: func(out bool, b []byte) (bool, error) {
				if kind, info := classifyPacket(b); out && kind == packetSTUN && info.kind() == stunPeer && info.class == stunSuccess {
					return false, syscall.EHOSTUNREACH
				}
				return false, nil
			},
			offerer: []string{"check-write-failed", "socket-write-errors"},
			verdict: "reply-write-failed",
		},
		{
			// The operating system refuses every peer send, as macOS does for
			// local-network destinations without Local Network permission.
			name: "all-refused",
			fault: func(out bool, b []byte) (bool, error) {
				if kind, info := classifyPacket(b); out && kind == packetSTUN && info.kind() == stunPeer {
					return false, syscall.EHOSTUNREACH
				}
				return false, nil
			},
			offerer: []string{"on-link-sends-refused", "check-write-failed", "socket-write-errors"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			a, b := attemptPeers(t, ctx, 2*time.Second, tc.fault)
			conn, err := a.Open(ctx, b.IdentityID())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if conn.(*sessionStream).mode != "relay" {
				t.Fatal("faulted setup did not fall back to the relay")
			}
			echoOnce(t, conn)
			offer := latestAttempt(t, ctx, a, b.IdentityID())
			if offer.Outcome != "failed" || offer.Failure != failureDirectTimeout || len(offer.Sockets) == 0 {
				t.Fatalf("offerer record: %+v", offer)
			}
			requireSignals(t, offer, tc.offerer...)
			if tc.verdict != "" {
				found := false
				for _, check := range offer.Checks {
					found = found || (check.Direction == "inbound" && check.Verdict == tc.verdict)
				}
				if !found {
					t.Fatalf("no inbound %s check: %+v", tc.verdict, offer.Checks)
				}
			}
			if tc.name == "reply-failed" {
				// The failed replies are attributed to the pair and to the
				// destination's class, never its address.
				var pairErrors int64
				for _, pair := range offer.PairList {
					if pair.WriteErrors > 0 && pair.LastWriteError == socketErrorClass(syscall.EHOSTUNREACH) {
						pairErrors += pair.WriteErrors
					}
				}
				var failure *model.SocketWriteFailure
				for _, socket := range offer.Sockets {
					for i := range socket.WriteFailures {
						if socket.WriteFailures[i].Kind == "peer" {
							failure = &socket.WriteFailures[i]
						}
					}
				}
				if pairErrors == 0 || failure == nil || failure.AddressClass != "loopback" || !failure.OnLink || failure.Family != "udp4" {
					t.Fatalf("write failures not attributed: pairs=%d failure=%+v", pairErrors, failure)
				}
				paths := a.STUNSockets().WriteFailurePaths
				if len(paths) == 0 || paths[0].Kind != "peer" || paths[0].DestinationAddressClass != "loopback" {
					t.Fatalf("paths: %+v", paths)
				}
			}
			refused := slices.Contains(offer.Signals, "on-link-sends-refused")
			if refused != (tc.name == "all-refused") {
				t.Fatalf("on-link-sends-refused=%v for %s: %v", refused, tc.name, offer.Signals)
			}
			if wantHint := refused && runtime.GOOS == "darwin"; (len(offer.Hints) != 0) != wantHint {
				t.Fatalf("hints: %v", offer.Hints)
			}
			for _, pair := range offer.PairList {
				if !pair.RemoteOnLink {
					t.Fatalf("loopback remote not on-link: %+v", pair)
				}
			}
			// The answerer's own checks were never answered.
			answer := latestAttempt(t, ctx, b, a.IdentityID())
			if answer.Outcome != "failed" || answer.Role != roleAnswerer {
				t.Fatalf("answerer record: %+v", answer)
			}
			requireSignals(t, answer, "outbound-checks-unanswered")
			var brief *model.DirectAttemptBrief
			for _, session := range a.SessionStats() {
				if session.Peer == b.IdentityID() && session.Mode == "relay" {
					brief = session.LastDirect
					if session.PeerName != "receiver" {
						t.Fatalf("session name: %+v", session)
					}
				}
			}
			if brief == nil || brief.Outcome != "failed" || brief.RetryAfter == nil {
				t.Fatalf("relay session lacks the failed attempt: %+v", brief)
			}
			if stats := a.Stats(); stats.DirectFailures != 1 {
				t.Fatalf("counters: %+v", stats)
			}
		})
	}
}

func TestAttemptSnapshotIsBoundedWhenStatsBlock(t *testing.T) {
	p := New(Config{DirectTimeout: time.Second}, nil)
	release := make(chan struct{})
	p.attempts.stats = func(*webrtc.PeerConnection) webrtc.StatsReport { <-release; return nil }
	p.attempts.wait = 50 * time.Millisecond
	pc, err := p.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	attempt := p.attempts.begin("peer-id", "peer", roleOfferer, triggerInitial, ControlLane, false)
	started := time.Now()
	p.finishAttempt(attempt, &link{pc: pc}, nil, context.DeadlineExceeded)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("finish waited %v for blocked stats", elapsed)
	}
	report := p.DirectAttempts("peer-id")
	if len(report.Peers) != 1 || report.Peers[0].Recent[0].StatsUnavailable != "timeout" || !slices.Contains(report.Peers[0].Recent[0].Signals, "stats-unavailable") {
		t.Fatalf("report: %+v", report)
	}
	// The blocked snapshot still holds its slot; fill the rest.
	filled := cap(p.attempts.snapshots) - len(p.attempts.snapshots)
	for range filled {
		p.attempts.snapshots <- struct{}{}
	}
	busy := p.attempts.begin("peer-id", "peer", roleOfferer, triggerRefresh, ControlLane, false)
	p.finishAttempt(busy, &link{pc: pc}, nil, context.DeadlineExceeded)
	if got := p.DirectAttempts("peer-id").Peers[0].Recent[0]; got.StatsUnavailable != "busy" || got.Trigger != triggerRefresh {
		t.Fatalf("busy snapshot: %+v", got)
	}
	for range filled {
		<-p.attempts.snapshots
	}
	close(release)
	_ = pc.Close()
	_ = p.Close()
	if stats := p.Stats(); stats.AttemptStatsUnavailable != 2 || stats.DirectFailures != 2 {
		t.Fatalf("counters: %+v", stats)
	}
}

func TestAttemptLogBoundsPeersRecordsAndSocketDetail(t *testing.T) {
	p := New(Config{}, nil)
	l := p.attempts
	registry := newSocketRegistry()
	for i := range attemptsPerPeer + 2 {
		a := l.begin("busy", "busy", roleOfferer, triggerInitial, ControlLane, false)
		a.finished.Store(true)
		record := &attemptRecord{DirectAttempt: model.DirectAttempt{StartedAt: time.Now(), Outcome: "failed", Stage: "checking", Lane: strings.Repeat("x", i+1)}}
		record.sockets = []*socketTrace{registry.track(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 20000 + i})}
		l.add(a, record)
	}
	l.mu.Lock()
	entry := l.peers["busy"]
	withSockets := 0
	for _, record := range entry.recent {
		if record.sockets != nil {
			withSockets++
		}
	}
	if len(entry.recent) != attemptsPerPeer || withSockets != attemptSocketRecords || entry.failures["checking"] != attemptsPerPeer+2 || entry.recent[len(entry.recent)-1].Lane != strings.Repeat("x", attemptsPerPeer+2) {
		t.Fatalf("records=%d sockets=%d failures=%v", len(entry.recent), withSockets, entry.failures)
	}
	l.mu.Unlock()
	inflight := l.begin("inflight", "", roleOfferer, triggerInitial, ControlLane, false)
	l.mu.Lock()
	l.peers["inflight"].lastAttempt = time.Unix(1, 0)
	l.mu.Unlock()
	for i := range maxAttemptPeers + 5 {
		l.skip("peer-"+strconv.Itoa(i), "")
	}
	l.mu.Lock()
	if len(l.peers) != maxAttemptPeers || l.peers["inflight"] == nil {
		t.Fatalf("peers=%d inflight retained=%v", len(l.peers), l.peers["inflight"] != nil)
	}
	l.mu.Unlock()
	p.finishAttempt(inflight, nil, nil, context.Canceled)
	if got := p.DirectAttempts("inflight").Peers[0].Recent[0]; got.Outcome != "canceled" {
		t.Fatalf("canceled attempt: %+v", got)
	}
	if report := p.DirectAttempts(""); len(report.Peers) != defaultAttemptPeers || report.OmittedPeers != maxAttemptPeers-defaultAttemptPeers {
		t.Fatalf("default view bound: %d omitted %d", len(report.Peers), report.OmittedPeers)
	}
}

func TestDirectFailureLogIsRateLimited(t *testing.T) {
	l := newAttemptLog()
	now := time.Unix(1_000_000, 0)
	l.now = func() time.Time { return now }
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, nil))
	record := &attemptRecord{DirectAttempt: model.DirectAttempt{Outcome: "failed", Stage: "checking", Failure: failureDirectTimeout, Signals: []string{"outbound-checks-unanswered"}}}
	attempt := &directAttempt{peer: "one", name: "mac2018", role: roleOfferer}
	for range 5 {
		l.logFailure(attempt, record, logger)
	}
	if lines := strings.Count(out.String(), "\n"); lines != 1 || !strings.Contains(out.String(), "peer=mac2018") || !strings.Contains(out.String(), "signals=outbound-checks-unanswered") {
		t.Fatalf("per-peer limit: %q", out.String())
	}
	now = now.Add(attemptLogPeerWindow + time.Second)
	out.Reset()
	l.logFailure(attempt, record, logger)
	if !strings.Contains(out.String(), "suppressed=4") {
		t.Fatalf("suppressed count missing: %q", out.String())
	}
	out.Reset()
	now = now.Add(attemptLogGlobalSpan)
	for i := range attemptLogGlobalLimit + 3 {
		l.logFailure(&directAttempt{peer: "global-" + strconv.Itoa(i), role: roleAnswerer}, record, logger)
	}
	if lines := strings.Count(out.String(), "\n"); lines != attemptLogGlobalLimit || !strings.Contains(out.String(), "incoming direct peer setup failed") {
		t.Fatalf("global limit: %d lines", lines)
	}
}

func TestAttemptSignalsReportTunnelAndReflexiveEvidence(t *testing.T) {
	record := &attemptRecord{DirectAttempt: model.DirectAttempt{
		Outcome: "failed",
		Candidates: &model.AttemptCandidates{
			Local:  []model.CandidateDetail{{Type: "host", AddressClass: "cgnat", InterfaceKind: interfaceTunnel}, {Type: "host", AddressClass: "loopback", InterfaceKind: interfaceLoopback}},
			Remote: []model.CandidateDetail{{Type: "host", AddressClass: "private"}, {Type: "srflx", AddressClass: "global"}},
		},
		Pairs: &model.CandidatePairTotals{Total: 2, RequestsSent: 6},
	}}
	signals := attemptSignals(record, true)
	for _, want := range []string{"local-reflexive-missing", "tunnel-interface-candidates", "tunnel-only-candidates", "outbound-checks-unanswered"} {
		if !slices.Contains(signals, want) {
			t.Fatalf("missing %q in %v", want, signals)
		}
	}
	if slices.Contains(signals, "remote-reflexive-missing") || slices.Contains(attemptSignals(record, false), "local-reflexive-missing") {
		t.Fatalf("reflexive signals without STUN evidence: %v", signals)
	}
	record.Candidates.Local = append(record.Candidates.Local, model.CandidateDetail{Type: "host", AddressClass: "private", InterfaceKind: interfaceStandard})
	if signals := attemptSignals(record, true); slices.Contains(signals, "tunnel-only-candidates") || !slices.Contains(signals, "tunnel-interface-candidates") {
		t.Fatalf("mixed interfaces: %v", signals)
	}
	// macOS always has link-local-only utun interfaces; they are not evidence.
	record.Candidates.Local = []model.CandidateDetail{{Type: "host", AddressClass: "private", InterfaceKind: interfaceStandard}, {Type: "host", Family: "udp6", AddressClass: "link-local", InterfaceKind: interfaceTunnel}}
	if signals := attemptSignals(record, true); slices.Contains(signals, "tunnel-interface-candidates") {
		t.Fatalf("link-local tunnel reported: %v", signals)
	}
	// A check Pion counted arrived, even if its socket was not reported.
	registry := newSocketRegistry()
	record.sockets = []*socketTrace{registry.track(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 30000})}
	if signals := attemptSignals(record, true); !slices.Contains(signals, "inbound-checks-absent") {
		t.Fatalf("absent checks not reported: %v", signals)
	}
	record.Pairs.RequestsReceived = 1
	if signals := attemptSignals(record, true); slices.Contains(signals, "inbound-checks-absent") {
		t.Fatalf("counted checks reported absent: %v", signals)
	}
}

func TestBusiestSocketsKeepTheSocketsThatCarriedChecks(t *testing.T) {
	registry := newSocketRegistry()
	var sockets []*socketTrace
	for i := range 10 {
		sockets = append(sockets, registry.track(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 31000 + i}))
	}
	request := buildSTUN(t, stun.BindingRequest, stun.NewUsername("remote:local"), stun.Fingerprint)
	for range 3 {
		sockets[8].observe(true, request.Raw, netip.AddrPort{}, nil)
	}
	sockets[9].observe(false, request.Raw, netip.AddrPort{}, nil)
	kept := busiestSockets(append([]*socketTrace(nil), sockets...), maxAttemptSockets)
	if len(kept) != maxAttemptSockets || kept[0] != sockets[8] || kept[1] != sockets[9] {
		t.Fatalf("idle sockets displaced active ones: %v", kept)
	}
}
