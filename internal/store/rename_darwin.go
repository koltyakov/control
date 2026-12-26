package store

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameNoReplace fails with EEXIST if path exists, and with another error on
// a filesystem that cannot guarantee that.
func renameNoReplace(tmp, path string) error {
	if err := unix.RenamexNp(tmp, path, unix.RENAME_EXCL); err != nil {
		return &os.LinkError{Op: "rename", Old: tmp, New: path, Err: err}
	}
	return nil
}
