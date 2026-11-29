package transport

import (
	"errors"
	"net"
	"os"
	"syscall"
)

// socketErrorClass reduces a socket error to a fixed class. Error text can
// contain addresses, so it is never reported.
func socketErrorClass(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, net.ErrClosed):
		return "closed"
	case errors.Is(err, os.ErrDeadlineExceeded):
		return "deadline"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if class := errnoClass(errno); class != "" {
			return class
		}
	}
	if errors.Is(err, os.ErrPermission) {
		return "permission-denied"
	}
	return "other"
}
