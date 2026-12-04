//go:build !windows

package node

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/koltyakov/control/internal/model"
)

// A umask that takes the owner's access away does not make a task's record
// unreadable for the node that wrote it.
func TestTaskRecordModeIgnoresUmask(t *testing.T) {
	n := localNode(t, nil)
	task := &model.Task{ID: "masked"}
	if err := os.MkdirAll(filepath.Dir(n.taskPath(task.ID)), 0700); err != nil {
		t.Fatal(err)
	}
	previous := unix.Umask(0477)
	settled, err := n.storeAcceptedTask(t.Context(), task)
	unix.Umask(previous)
	if err != nil {
		t.Fatal(err)
	}
	settled()
	if info, err := os.Stat(n.taskPath(task.ID)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
}
