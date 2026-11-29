package transport

import (
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Address classes replace addresses in diagnostics. They keep the evidence
// needed for routing questions, such as a carrier-grade NAT or VPN overlay
// address, without reporting the address itself.
var (
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	ulaPrefix   = netip.MustParsePrefix("fc00::/7")
)

func addressClass(addr netip.Addr) string {
	addr = addr.Unmap()
	switch {
	case !addr.IsValid():
		return ""
	case addr.IsUnspecified():
		return "unspecified"
	case addr.IsLoopback():
		return "loopback"
	case addr.IsLinkLocalUnicast():
		return "link-local"
	case addr.IsMulticast():
		return "multicast"
	case cgnatPrefix.Contains(addr):
		return "cgnat"
	case ulaPrefix.Contains(addr):
		return "ula"
	case addr.IsPrivate():
		return "private"
	case addr.IsGlobalUnicast():
		return "global"
	default:
		return "other"
	}
}

func addressFamily(addr netip.Addr) string {
	switch addr = addr.Unmap(); {
	case !addr.IsValid():
		return ""
	case addr.Is4():
		return "udp4"
	default:
		return "udp6"
	}
}

// Interface kinds. Tunnel detection uses the point-to-point flag plus common
// VPN and overlay names, because Windows reports WireGuard and TAP adapters
// as ordinary adapters.
const (
	interfaceLoopback = "loopback"
	interfaceTunnel   = "tunnel"
	interfaceVirtual  = "virtual"
	interfaceStandard = "standard"
	interfaceAny      = "any"
)

var (
	tunnelPrefixes   = []string{"utun", "tun", "tap", "wg", "ppp", "ipsec", "gif", "stf", "zt", "tailscale", "nordlynx", "proton", "ham", "gpd", "cscotun", "vpn"}
	tunnelSubstrings = []string{"wireguard", "wintun", "tap-windows", "openvpn", "tailscale", "zerotier", "nordlynx", "vpn", "anyconnect", "globalprotect", "forticlient", "tunnel"}
	virtualPrefixes  = []string{"docker", "br-", "veth", "virbr", "vmnet", "vboxnet", "bridge", "vethernet", "lxcbr", "lxdbr", "cni", "flannel", "podman", "awdl", "llw", "anpi", "ap1"}
)

func interfaceKind(name string, flags net.Flags) string {
	lower := strings.ToLower(name)
	switch {
	case flags&net.FlagLoopback != 0:
		return interfaceLoopback
	case flags&net.FlagPointToPoint != 0:
		return interfaceTunnel
	}
	for _, prefix := range tunnelPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return interfaceTunnel
		}
	}
	for _, part := range tunnelSubstrings {
		if strings.Contains(lower, part) {
			return interfaceTunnel
		}
	}
	for _, prefix := range virtualPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return interfaceVirtual
		}
	}
	return interfaceStandard
}

// safeInterfaceName returns short identifier-style names such as en0, eth0,
// utun4 or wg0. Descriptive adapter names, which may contain product or user
// text on Windows, are reported only by index.
func safeInterfaceName(name string) string {
	if len(name) == 0 || len(name) > 16 {
		return ""
	}
	for _, ch := range name {
		if (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') && (ch < '0' || ch > '9') && ch != '.' && ch != '_' && ch != '-' {
			return ""
		}
	}
	return name
}

type localInterface struct {
	name, kind string
	index      int
}

// interfaceIndex maps local addresses to interfaces from a snapshot that
// lasts at most interfaceRefresh, so gathering-time lookups stay cheap.
type interfaceIndex struct {
	mu       sync.Mutex
	sampled  time.Time
	byAddr   map[netip.Addr]localInterface
	prefixes []interfacePrefix
	list     func() ([]interfaceAddrs, error)
}

// interfaceAddrs is one interface with its addresses, read once per refresh.
type interfaceAddrs struct {
	name  string
	index int
	flags net.Flags
	addrs []net.Addr
}

func systemInterfaces() ([]interfaceAddrs, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	list := make([]interfaceAddrs, 0, len(interfaces))
	for _, ifc := range interfaces {
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		list = append(list, interfaceAddrs{name: ifc.Name, index: ifc.Index, flags: ifc.Flags, addrs: addrs})
	}
	return list, nil
}

type interfacePrefix struct {
	prefix netip.Prefix
	info   localInterface
}

// onLink reports whether addr is inside a local interface's subnet. The
// interface is named only when exactly one subnet matches; IPv6 link-local
// destinations without a zone usually match every interface.
func (x *interfaceIndex) onLink(addr netip.Addr) (bool, localInterface) {
	if x == nil {
		return false, localInterface{}
	}
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() || addr.IsUnspecified() {
		return false, localInterface{}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.byAddr == nil || time.Since(x.sampled) >= interfaceRefresh {
		x.refreshLocked()
	}
	var found localInterface
	matches := 0
	for _, entry := range x.prefixes {
		if entry.prefix.Contains(addr) {
			matches++
			found = entry.info
		}
	}
	if matches != 1 {
		found = localInterface{}
	}
	return matches != 0, found
}

func newInterfaceIndex() *interfaceIndex { return &interfaceIndex{list: systemInterfaces} }

func (x *interfaceIndex) lookup(addr netip.Addr) (localInterface, bool) {
	if x == nil {
		return localInterface{}, false
	}
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return localInterface{}, false
	}
	if addr.IsUnspecified() {
		return localInterface{kind: interfaceAny}, true
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.byAddr == nil || time.Since(x.sampled) >= interfaceRefresh {
		x.refreshLocked()
	}
	found, ok := x.byAddr[addr]
	return found, ok
}

func (x *interfaceIndex) refreshLocked() {
	x.sampled = time.Now()
	interfaces, err := x.list()
	if err != nil {
		if x.byAddr == nil {
			x.byAddr = map[netip.Addr]localInterface{}
		}
		return
	}
	byAddr := map[netip.Addr]localInterface{}
	var prefixes []interfacePrefix
	for _, ifc := range interfaces {
		info := localInterface{name: safeInterfaceName(ifc.name), kind: interfaceKind(ifc.name, ifc.flags), index: ifc.index}
		for _, a := range ifc.addrs {
			var ip net.IP
			bits := -1
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
				if ones, size := v.Mask.Size(); size != 0 {
					bits = ones
					if size == 128 && ip.To4() != nil {
						bits -= 96 // A 16-byte mask on an IPv4 address.
					}
				}
			case *net.IPAddr:
				ip = v.IP
			}
			parsed, ok := netip.AddrFromSlice(ip)
			if !ok {
				continue
			}
			parsed = parsed.Unmap()
			byAddr[parsed] = info
			// Host routes, such as point-to-point tunnel addresses, describe
			// no subnet.
			if bits >= 0 && bits < parsed.BitLen() {
				if prefix, err := parsed.Prefix(bits); err == nil && len(prefixes) < 256 {
					prefixes = append(prefixes, interfacePrefix{prefix: prefix, info: info})
				}
			}
		}
	}
	x.byAddr, x.prefixes = byAddr, prefixes
}
