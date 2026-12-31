package screen

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"time"
)

// Loopback is the only address that every host can use to reach itself.
var Loopback = netip.AddrFrom4([4]byte{127, 0, 0, 1})

// LocalAddresses returns this host's IPv4 addresses other than loopback, that
// of the default route first.
func LocalAddresses() []netip.Addr {
	var found []netip.Addr
	add := func(address net.Addr) {
		var ip net.IP
		switch a := address.(type) {
		case *net.IPNet:
			ip = a.IP
		case *net.UDPAddr:
			ip = a.IP
		}
		if a, ok := netip.AddrFromSlice(ip); ok {
			if a = a.Unmap(); a.Is4() && !a.IsLoopback() && !a.IsUnspecified() && !a.IsLinkLocalUnicast() && !slices.Contains(found, a) {
				found = append(found, a)
			}
		}
	}
	// Connecting a UDP socket selects a route without sending anything.
	if conn, err := net.Dial("udp4", "192.0.2.1:9"); err == nil {
		add(conn.LocalAddr())
		_ = conn.Close()
	}
	addresses, _ := net.InterfaceAddrs()
	for _, address := range addresses {
		add(address)
	}
	return found
}

// MediaAddress selects the address for reaching the screen host on this
// computer. The host tells a browser the address that its packets come from,
// and Firefox refuses to hear that this is a loopback address. A firewall or
// VPN can break the way back to an interface address, so it is tried first.
func MediaAddress(ctx context.Context) netip.Addr {
	for i, address := range LocalAddresses() {
		if i == 3 || ctx.Err() != nil {
			break
		}
		if reachesItself(address) {
			return address
		}
	}
	return Loopback
}

func reachesItself(address netip.Addr) bool {
	listener, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(address, 0)))
	if err != nil {
		return false
	}
	defer func() { _ = listener.Close() }()
	conn, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte{0}); err != nil {
		return false
	}
	_ = listener.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	_, from, err := listener.ReadFromUDPAddrPort(make([]byte, 1))
	return err == nil && from.Addr().Unmap() == address
}
