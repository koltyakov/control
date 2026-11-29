//go:build !windows

package transport

import "syscall"

func errnoClass(errno syscall.Errno) string {
	switch errno {
	case syscall.EHOSTUNREACH:
		return "host-unreachable"
	case syscall.ENETUNREACH:
		return "network-unreachable"
	case syscall.ENETDOWN:
		return "network-down"
	case syscall.EACCES, syscall.EPERM:
		// Local firewall, network extension or sandbox policy.
		return "permission-denied"
	case syscall.EMSGSIZE:
		return "message-too-large"
	case syscall.ECONNREFUSED:
		return "connection-refused"
	case syscall.ENOBUFS:
		return "no-buffer-space"
	case syscall.EADDRNOTAVAIL:
		// Typically the bound address left the interface, such as a tunnel
		// reconnecting with a new address.
		return "address-not-available"
	}
	return ""
}
