package transport

import (
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/pion/transport/v5"
)

func testInterface(name string, index int, flags net.Flags, cidrs ...string) *transport.Interface {
	ifc := transport.NewInterface(net.Interface{Index: index, Name: name, Flags: flags})
	for _, value := range cidrs {
		ip, network, err := net.ParseCIDR(value)
		if err != nil {
			panic(err)
		}
		network.IP = ip
		ifc.AddAddress(network)
	}
	return ifc
}

func addressStrings(t *testing.T, list []*transport.Interface) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, ifc := range list {
		addrs, err := ifc.Addrs()
		if err != nil {
			t.Fatal(err)
		}
		out[ifc.Name] = []string{}
		for _, addr := range addrs {
			out[ifc.Name] = append(out[ifc.Name], addr.String())
		}
	}
	return out
}

func TestCandidateFilterDropsLinkLocalIPv6AndAppleP2PInterfaces(t *testing.T) {
	up := net.FlagUp | net.FlagMulticast
	snapshot := filterCandidateInterfaces([]*transport.Interface{
		testInterface("lo0", 1, up|net.FlagLoopback, "127.0.0.1/8", "::1/128", "fe80::1/64"),
		testInterface("en0", 4, up, "10.42.7.48/24", "fe80::aa/64", "fd12:3456::48/64"),
		testInterface("en1", 5, up, "169.254.10.2/16", "fe80::bb/64"),
		testInterface("llw0", 11, up, "fe80::cc/64"),
		testInterface("awdl0", 12, up, "fe80::dd/64"),
		testInterface("utun0", 13, up|net.FlagPointToPoint, "fe80::ee/64"),
		testInterface("utun4", 14, up|net.FlagPointToPoint, "100.100.1.2/32"),
	})
	got := addressStrings(t, snapshot.interfaces)
	want := map[string][]string{
		"lo0": {"127.0.0.1/8", "::1/128"},
		"en0": {"10.42.7.48/24", "fd12:3456::48/64"},
		"en1": {"169.254.10.2/16"}, // IPv4 link-local stays for direct cables.
		// utun0 had only a link-local address and is dropped.
		"utun4": {"100.100.1.2/32"},
	}
	if len(got) != len(want) {
		t.Fatalf("interfaces: %v", got)
	}
	for name, addrs := range want {
		if !slices.Equal(got[name], addrs) {
			t.Fatalf("%s: %v, want %v", name, got[name], addrs)
		}
	}
	// ULA and loopback IPv6 are not global; link-local counts exclude AWDL/LLW,
	// which are dropped whole.
	if snapshot.globalIPv6 || snapshot.excludedInterfaces != 2 || snapshot.excludedLinkLocalV6 != 4 {
		t.Fatalf("snapshot: global=%v interfaces=%d linkLocal=%d", snapshot.globalIPv6, snapshot.excludedInterfaces, snapshot.excludedLinkLocalV6)
	}
	for _, tc := range []struct {
		name string
		ifc  *transport.Interface
		want bool
	}{
		{"global on an up interface", testInterface("en0", 4, up, "2001:db8:1::48/64"), true},
		{"global on a down interface", testInterface("en0", 4, net.FlagMulticast, "2001:db8:1::48/64"), false},
		{"global on loopback", testInterface("lo0", 1, up|net.FlagLoopback, "2001:db8:1::1/128"), false},
		{"global on AWDL", testInterface("awdl0", 12, up, "2001:db8:1::12/64"), false},
		{"IPv4-mapped", testInterface("en0", 4, up, "::ffff:8.8.8.8/128"), false},
		{"global on a tunnel", testInterface("wg0", 20, up|net.FlagPointToPoint, "2001:db8:2::1/128"), true},
	} {
		if got := filterCandidateInterfaces([]*transport.Interface{tc.ifc}).globalIPv6; got != tc.want {
			t.Fatalf("%s: global IPv6 %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBufferedNetSkipsIPv6StunWithoutGlobalIPv6(t *testing.T) {
	registry := newSocketRegistry()
	network, err := newBufferedNet(&netTelemetry{sockets: registry})
	if err != nil {
		t.Fatal(err)
	}
	inject := func(interfaces ...*transport.Interface) {
		current := network.current()
		network.mu.Lock()
		network.filtered, network.filteredFrom = filterCandidateInterfaces(interfaces), current
		network.sampled = time.Now()
		network.mu.Unlock()
		registry.candidateFilter(network.filtered)
	}
	up := net.FlagUp
	inject(testInterface("en0", 4, up, "10.42.7.48/24", "fe80::aa/64"), testInterface("llw0", 11, up, "fe80::cc/64"))
	if _, err := network.ResolveUDPAddr("udp6", "[2001:db8::1]:3478"); !errors.Is(err, errNoGlobalIPv6) {
		t.Fatal("IPv6 STUN resolved without global IPv6", err)
	}
	if addr, err := network.ResolveUDPAddr("udp4", "127.0.0.1:3478"); err != nil || addr.Port != 3478 {
		t.Fatal("IPv4 STUN resolution changed", addr, err)
	}
	list, err := network.Interfaces()
	if err != nil || len(list) != 1 || list[0].Name != "en0" {
		t.Fatalf("filtered interfaces: %v %v", list, err)
	}
	if _, err := network.InterfaceByName("llw0"); err == nil {
		t.Fatal("excluded interface resolved by name")
	}
	if ifc, err := network.InterfaceByIndex(4); err != nil || ifc.Name != "en0" {
		t.Fatal("kept interface not resolved by index", err)
	}
	summary := registry.summary().CandidateFilter
	if summary == nil || summary.GlobalIPv6 || summary.ExcludedInterfaces != 1 || summary.ExcludedLinkLocalIPv6 != 1 || summary.IPv6GatheringSkipped != 1 {
		t.Fatalf("summary: %+v", summary)
	}
	inject(testInterface("en0", 4, up, "10.42.7.48/24", "2001:db8:1::48/64"))
	if addr, err := network.ResolveUDPAddr("udp6", "[2001:db8::1]:3478"); err != nil || addr.Port != 3478 {
		t.Fatal("IPv6 STUN skipped with global IPv6", addr, err)
	}
}

func TestOnLinkSendsRefusedSignalAndUnconfirmedHint(t *testing.T) {
	failed := func(sent, refused int) *attemptRecord {
		return &attemptRecord{DirectAttempt: model.DirectAttempt{Outcome: "failed", Pairs: &model.CandidatePairTotals{Total: 4, RequestsSent: 8}}, onLinkSent: sent, onLinkRefused: refused}
	}
	if signals := attemptSignals(failed(3, 3), false); !slices.Contains(signals, "on-link-sends-refused") {
		t.Fatalf("all refused: %v", signals)
	}
	for _, record := range []*attemptRecord{failed(3, 2), failed(0, 0)} {
		if slices.Contains(attemptSignals(record, false), "on-link-sends-refused") {
			t.Fatalf("partial or absent on-link sends reported refused: %+v", record)
		}
	}
	established := failed(2, 2)
	established.Outcome = "established"
	if slices.Contains(attemptSignals(established, false), "on-link-sends-refused") {
		t.Fatal("established attempt reported refused sends")
	}
	for _, tc := range []struct {
		sent      uint64
		failures  int64
		responses uint64
		want      bool
	}{
		{1, 1, 0, true},
		{8, 8, 0, true},
		{8, 7, 0, true}, // One check per pair can get through on macOS.
		{9, 8, 0, true}, // Replies to arriving checks are not counted.
		{8, 6, 0, false},
		{8, 8, 1, false}, // A reply came back: the path works.
		{3, 0, 0, false}, // Nothing failed, or the destination was not recorded.
		{1, 0, 0, false},
	} {
		if got := onLinkPairRefused(tc.sent, tc.failures, tc.responses); got != tc.want {
			t.Fatalf("sent=%d failures=%d responses=%d: refused %v, want %v", tc.sent, tc.failures, tc.responses, got, tc.want)
		}
	}
	signals := []string{"on-link-sends-refused"}
	if hints := attemptHints(signals, "darwin"); !slices.Equal(hints, []string{"macos-local-network-permission-unconfirmed"}) {
		t.Fatalf("darwin hint: %v", hints)
	}
	for _, goos := range []string{"linux", "windows"} {
		if hints := attemptHints(signals, goos); hints != nil {
			t.Fatalf("%s hint: %v", goos, hints)
		}
	}
	if hints := attemptHints([]string{"socket-write-errors"}, "darwin"); hints != nil {
		t.Fatalf("hint without the signal: %v", hints)
	}
}
