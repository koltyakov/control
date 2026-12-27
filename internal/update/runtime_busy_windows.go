package update

import (
	"errors"

	"golang.org/x/sys/windows"
)

// Replacing an executable that still runs reports ERROR_ACCESS_DENIED.
func busyFile(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
