package transport

import (
	"errors"
	"net"
	"net/netip"
	"strings"

	"github.com/pion/transport/v5"
)

// Candidate reduction happens in Control's network layer rather than through
// Pion's interface and IP filters. Setting either Pion filter switches
// server-reflexive gathering from one wildcard socket per family to one
// socket per local address. On hosts where address-bound sockets cannot reach
// the router's public address, that would remove the only working
// server-reflexive path. Filtering the interface list keeps wildcard gathering.

// errNoGlobalIPv6 refuses IPv6 STUN and TURN resolution on hosts with no
// usable global IPv6 address. Pion then skips that gathering without opening
// a socket, instead of failing every send.
var errNoGlobalIPv6 = errors.New("no usable global IPv6 address for IPv6 STUN or TURN")

// excludedCandidateInterface reports Apple peer-to-peer Wi-Fi interfaces.
// AWDL and its low-latency companion carry only link-local addresses for
// AirDrop-style links, never routes to Control peers.
func excludedCandidateInterface(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, "awdl") || strings.HasPrefix(lower, "llw")
}

// candidateSnapshot is the interface list Pion gathers from, with the counts
// of what was removed for diagnostics.
type candidateSnapshot struct {
	interfaces          []*transport.Interface
	globalIPv6          bool
	excludedInterfaces  int
	excludedLinkLocalV6 int
}

func addrIP(addr net.Addr) net.IP {
	switch a := addr.(type) {
	case *net.IPNet:
		return a.IP
	case *net.IPAddr:
		return a.IP
	}
	return nil
}

// filterCandidateInterfaces drops AWDL/LLW interfaces and IPv6 link-local
// addresses. IPv6 link-local candidates pair with peers' global and ULA
// addresses, where every send fails, and Control never signals zones that
// would make link-local pairs between LAN peers usable. IPv4 link-local
// addresses are kept for direct-cable links.
func filterCandidateInterfaces(list []*transport.Interface) candidateSnapshot {
	snapshot := candidateSnapshot{interfaces: make([]*transport.Interface, 0, len(list))}
	for _, ifc := range list {
		if ifc == nil {
			continue
		}
		if excludedCandidateInterface(ifc.Name) {
			snapshot.excludedInterfaces++
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		kept := transport.NewInterface(ifc.Interface)
		keptAddrs := 0
		usable := ifc.Flags&net.FlagUp != 0 && ifc.Flags&net.FlagLoopback == 0
		for _, addr := range addrs {
			ip, ok := netip.AddrFromSlice(addrIP(addr))
			if !ok {
				kept.AddAddress(addr)
				continue
			}
			if ip.Is6() && !ip.Is4In6() {
				if ip.IsLinkLocalUnicast() {
					snapshot.excludedLinkLocalV6++
					continue
				}
				// ULA (fc00::/7) is private: it serves a site, not STUN servers.
				if usable && ip.IsGlobalUnicast() && !ip.IsPrivate() {
					snapshot.globalIPv6 = true
				}
			}
			kept.AddAddress(addr)
			keptAddrs++
		}
		// Pion skips interfaces without addresses; so does the snapshot.
		if keptAddrs != 0 {
			snapshot.interfaces = append(snapshot.interfaces, kept)
		}
	}
	return snapshot
}

func (n *bufferedNet) snapshot() candidateSnapshot {
	current := n.current()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.filteredFrom != current {
		list, err := current.Interfaces()
		if err != nil {
			return n.filtered
		}
		n.filtered, n.filteredFrom = filterCandidateInterfaces(list), current
		if n.sockets != nil {
			n.sockets.candidateFilter(n.filtered)
		}
	}
	return n.filtered
}

func (n *bufferedNet) Interfaces() ([]*transport.Interface, error) {
	return n.snapshot().interfaces, nil
}

func (n *bufferedNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	for _, ifc := range n.snapshot().interfaces {
		if ifc.Index == index {
			return ifc, nil
		}
	}
	return nil, transport.ErrInterfaceNotFound
}

func (n *bufferedNet) InterfaceByName(name string) (*transport.Interface, error) {
	for _, ifc := range n.snapshot().interfaces {
		if ifc.Name == name {
			return ifc, nil
		}
	}
	return nil, transport.ErrInterfaceNotFound
}

// ResolveUDPAddr serves STUN and TURN server lookups during gathering.
func (n *bufferedNet) ResolveUDPAddr(network, address string) (*net.UDPAddr, error) {
	if network == "udp6" && !n.snapshot().globalIPv6 {
		if n.sockets != nil {
			n.sockets.ipv6GatheringSkipped.Add(1)
		}
		return nil, errNoGlobalIPv6
	}
	return n.Net.ResolveUDPAddr(network, address)
}
