package update

import (
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// holdOpen opens path the way a scanner does, without permitting replacement.
func holdOpen(t *testing.T, path string) func() {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(handle), path)
	t.Cleanup(func() { _ = file.Close() })
	return func() { _ = file.Close() }
}

func TestWindowsSwitchWaitsForALockedExecutable(t *testing.T) {
	f := newSwitchFixture(t)
	f.prepare()
	release := holdOpen(t, WindowsRuntimePath(f.Dir))
	time.AfterFunc(time.Second, release)
	if err := f.Run(t.Context(), succeed, f.restart, confirmed); err != nil || len(f.restarted) != 0 {
		t.Fatalf("restarts = %q, %v", f.restarted, err)
	}
	f.selects(f.Next)
}

func TestWindowsSwitchRestartsPreviousWhenTheExecutableStaysLocked(t *testing.T) {
	f := newSwitchFixture(t)
	f.prepare()
	holdOpen(t, WindowsRuntimePath(f.Dir))
	err := f.Run(t.Context(), succeed, f.restart, confirmed)
	if err == nil || !strings.Contains(err.Error(), "previous runtime was started again") || len(f.restarted) != 1 {
		t.Fatalf("restarts = %q, %v", f.restarted, err)
	}
	f.selects(f.Current)
}
