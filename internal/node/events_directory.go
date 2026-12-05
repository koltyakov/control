package node

import (
	"os"
	"path/filepath"
	"sync"
)

// eventDirectory makes a directory's own entry durable before anything written
// into it counts as stored. Syncing a file and its directory does not cover the
// entry of a directory that was just created. Filesystems usually keep it, but
// nothing promises that.
type eventDirectory struct {
	path string
	sync func(dir string) error // Tests inject faults.

	mu      sync.Mutex
	durable bool
}

func newEventDirectory(path string) *eventDirectory {
	return &eventDirectory{path: path, sync: syncDirectory}
}

// ensure creates the directory if necessary and syncs its parent once for each
// process. It also does that for one that exists, because an earlier process can
// have stopped in between. Until it succeeds, it tries again whenever it is called.
func (d *eventDirectory) ensure() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.durable {
		return nil
	}
	if err := os.MkdirAll(d.path, 0700); err != nil {
		return err
	}
	if err := d.sync(filepath.Dir(d.path)); err != nil {
		return err
	}
	d.durable = true
	return nil
}
