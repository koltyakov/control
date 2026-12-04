package node

import (
	"os"

	"github.com/koltyakov/control/internal/store"
)

const (
	regularReadFlags   = os.O_RDONLY
	directoryReadFlags = os.O_RDONLY
	regularWriteFlags  = os.O_WRONLY | os.O_CREATE
)

// renameFile returns after the replacement is flushed. Windows has no separate
// directory sync.
func renameFile(from, to string) error { return store.RenameInDirectory(from, to) }

func syncDirectory(string) error { return nil }
