package store

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameNoReplace fails with EEXIST if path exists, and with another error on
// a kernel or filesystem that cannot guarantee that.
func renameNoReplace(tmp, path string) error {
	if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE); err != nil {
		return &os.LinkError{Op: "rename", Old: tmp, New: path, Err: err}
	}
	return nil
}
