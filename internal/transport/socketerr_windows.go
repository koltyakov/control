package transport

import (
	"syscall"

	"golang.org/x/sys/windows"
)

func errnoClass(errno syscall.Errno) string {
	switch errno {
	case windows.WSAEHOSTUNREACH:
		return "host-unreachable"
	case windows.WSAENETUNREACH:
		return "network-unreachable"
	case windows.WSAENETDOWN:
		return "network-down"
	case windows.WSAEACCES:
		return "permission-denied"
	case windows.WSAEMSGSIZE:
		return "message-too-large"
	case windows.WSAECONNREFUSED, windows.WSAECONNRESET:
		// Windows reports an ICMP port unreachable on a later UDP call.
		return "connection-refused"
	case windows.WSAENOBUFS:
		return "no-buffer-space"
	case windows.WSAEADDRNOTAVAIL:
		return "address-not-available"
	}
	return ""
}
