//go:build !windows

package node

import (
	"os"

	"golang.org/x/sys/unix"
)

// O_NONBLOCK is ignored for regular files; no blocking open precedes fstat.
const (
	regularReadFlags   = os.O_RDONLY | unix.O_NONBLOCK
	directoryReadFlags = os.O_RDONLY | unix.O_NONBLOCK | unix.O_DIRECTORY
	regularWriteFlags  = os.O_WRONLY | os.O_CREATE | unix.O_NONBLOCK | unix.O_NOCTTY
)

// renameFile replaces to, which is durable only after syncDirectory. Both
// together do what store.RenameInDirectory does.
func renameFile(from, to string) error { return os.Rename(from, to) }

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
