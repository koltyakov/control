package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/store"
)

// switchFixture is a node directory whose previous runtime has just exited.
// Trailing bytes give each copy of this test executable its own checksum.
type switchFixture struct {
	WindowsSwitch
	t         *testing.T
	restarted []string
}

func newSwitchFixture(t *testing.T) *switchFixture {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	add := func(suffix string) RuntimeBinary {
		data := append(bytes.Clone(image), suffix...)
		sum := sha256.Sum256(data)
		info := buildinfo.Current()
		asset := Asset{OS: info.OS, Arch: info.Arch, File: AssetName(info.OS, info.Arch), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
		binary := RuntimeBinary{Path: filepath.Join(dir, "updates", asset.SHA256, asset.File), Version: info.Version, Asset: asset}
		if err := SaveBinary(bytes.NewReader(data), binary.Path, asset); err != nil {
			t.Fatal(err)
		}
		return binary
	}
	f := &switchFixture{t: t, WindowsSwitch: WindowsSwitch{Dir: dir, Current: add("previous"), Next: add("next"), Request: "runtime-request.json", Starting: map[string]string{"id": "fixture"}}}
	if _, err := PrepareWindowsRuntime(dir, f.Current, false); err != nil {
		t.Fatal(err)
	}
	f.write("runtime.json", f.Current)
	f.write(f.Request, f.Next)
	return f
}

func (f *switchFixture) write(name string, value any) {
	f.t.Helper()
	if err := store.Write(f.path(name), value); err != nil {
		f.t.Fatal(err)
	}
}

func (f *switchFixture) prepare() {
	f.t.Helper()
	if err := f.Prepare(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *switchFixture) restart(_ context.Context, executable string) error {
	f.restarted = append(f.restarted, executable)
	// The previous runtime reads this as soon as it starts.
	if failure, err := recentRuntimeFailure(f.Dir, f.Next.Asset.SHA256); err != nil || failure == nil || !failure.Restored {
		f.t.Errorf("failure record at restart = %+v, %v", failure, err)
	}
	return nil
}

func (f *switchFixture) absent(names ...string) {
	f.t.Helper()
	for _, name := range names {
		if _, err := os.Lstat(f.path(name)); !errors.Is(err, os.ErrNotExist) {
			f.t.Errorf("%s remains: %v", name, err)
		}
	}
}

func (f *switchFixture) selects(want RuntimeBinary) {
	f.t.Helper()
	var selected RuntimeBinary
	if err := store.Read(f.path("runtime.json"), &selected); err != nil || selected != want {
		f.t.Errorf("selection = %+v, %v", selected, err)
	}
	if err := Verify(WindowsRuntimePath(f.Dir), want.Asset); err != nil {
		f.t.Errorf("runtime executable does not match the selection: %v", err)
	}
}

func succeed(context.Context, string) error { return nil }
func confirmed(context.Context) error       { return nil }

func TestWindowsSwitchFailureRestartsPreviousRuntime(t *testing.T) {
	broken := errors.New("fixture failure")
	for _, test := range []struct {
		name    string
		arrange func(*switchFixture)
		start   func(context.Context, string) error
		confirm func(context.Context) error
		want    string
	}{
		{name: "next source disappeared", arrange: func(f *switchFixture) { _ = os.Remove(f.Next.Path) }, want: "control"},
		{name: "staged copy disappeared", arrange: func(f *switchFixture) { _ = os.Remove(f.staged()) }, want: "staged runtime"},
		// Fails after the executable and the selection were both replaced.
		{name: "record cannot be written", arrange: func(f *switchFixture) { f.Starting = func() {} }, want: "unsupported type"},
		{name: "start fails", start: func(context.Context, string) error { return broken }, want: "fixture failure"},
		{name: "startup is not confirmed", confirm: func(context.Context) error { return broken }, want: "fixture failure"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSwitchFixture(t)
			f.prepare()
			if test.arrange != nil {
				test.arrange(f)
			}
			start, confirm := test.start, test.confirm
			if start == nil {
				start = succeed
			}
			if confirm == nil {
				confirm = confirmed
			}
			err := f.Run(t.Context(), start, f.restart, confirm)
			if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "previous runtime was started again") {
				t.Fatalf("failure was not reported: %v", err)
			}
			if len(f.restarted) != 1 || f.restarted[0] != WindowsRuntimePath(f.Dir) {
				t.Fatalf("previous runtime starts: %q", f.restarted)
			}
			f.selects(f.Current)
			f.absent("runtime-previous.json", RuntimeStartingFile, f.Request, "runtime/control-next.exe")
			failure, readErr := recentRuntimeFailure(f.Dir, f.Next.Asset.SHA256)
			if readErr != nil || failure == nil || !failure.Restored || !strings.Contains(failure.Error, test.want) {
				t.Fatalf("failure record = %+v, %v", failure, readErr)
			}
			// The same selection must not stop the node again right away. An older
			// previous version reports only the text of this refusal.
			err = f.Prepare()
			if err == nil || !strings.Contains(err.Error(), "retrying after") {
				t.Fatalf("failed update was prepared again: %v", err)
			}
			if s := (Status{State: "error", Error: ShortError(fmt.Errorf("prepare temporary updater: %w", err))}); !s.WentBack() {
				t.Fatalf("refusal does not tell that the node went back: %q", s.Error)
			}
		})
	}
}

func TestWindowsSwitchPreservesSupersedingRequest(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(map[bool]string{false: "during shutdown", true: "during confirmation"}[after], func(t *testing.T) {
			f := newSwitchFixture(t)
			f.prepare()
			later := f.Next
			replace := func() {
				f.write(f.Request, later)
				f.write(runtimeFailureFile, RuntimeFailure{Error: "later preparation"})
				f.write("runtime/control-next.exe", "later image")
			}
			want := f.Current
			if after {
				// Even the same selection is a new request once ours was consumed.
				want = f.Next
			} else {
				later.Version = "later"
				replace()
			}
			err := f.Run(t.Context(), succeed, f.restart, func(context.Context) error {
				if !after {
					t.Fatal("superseded switch reached confirmation")
				}
				replace()
				return errors.New("not ready")
			})
			if err == nil || !strings.Contains(err.Error(), "request changed") || len(f.restarted) != 0 {
				t.Fatalf("restarts = %q, %v", f.restarted, err)
			}
			f.selects(want)
			var saved RuntimeBinary
			var failure RuntimeFailure
			var staged string
			if store.Read(f.path(f.Request), &saved) != nil || saved != later ||
				store.Read(f.path(runtimeFailureFile), &failure) != nil || failure.Error != "later preparation" ||
				store.Read(f.staged(), &staged) != nil || staged != "later image" {
				t.Fatal("recovery changed a later preparation")
			}
		})
	}
}

func TestWindowsSwitchLocksInstallationBeforeRestore(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(map[bool]string{false: "held through restart", true: "installer active"}[busy], func(t *testing.T) {
			f := newSwitchFixture(t)
			f.Config = f.path("profile.json")
			f.prepare()
			installer := flock.New(f.Config + ".install.lock")
			defer func() { _ = installer.Close() }()
			err := f.Run(t.Context(), succeed, func(ctx context.Context, executable string) error {
				if locked, err := installer.TryLock(); err != nil || locked {
					t.Fatalf("installation lock missing during restart: %v", err)
				}
				return f.restart(ctx, executable)
			}, func(context.Context) error {
				if busy {
					if locked, err := installer.TryLock(); err != nil || !locked {
						t.Fatalf("installer could not acquire lock: %v", err)
					}
				}
				return errors.New("not ready")
			})
			if busy {
				if err == nil || !strings.Contains(err.Error(), "another installation") || len(f.restarted) != 0 {
					t.Fatalf("restarts = %q, %v", f.restarted, err)
				}
				f.selects(f.Next)
				return
			}
			if err == nil || len(f.restarted) != 1 {
				t.Fatalf("restarts = %q, %v", f.restarted, err)
			}
			f.selects(f.Current)
			if locked, err := installer.TryLock(); err != nil || !locked {
				t.Fatalf("installation lock retained after restart: %v", err)
			}
		})
	}
}

func TestWindowsSwitchRecoversAfterItsDeadline(t *testing.T) {
	f := newSwitchFixture(t)
	f.prepare()
	ctx, cancel := context.WithCancel(t.Context())
	err := f.Run(ctx, succeed, func(ctx context.Context, executable string) error {
		if ctx.Err() != nil {
			t.Error("the previous runtime inherited the expired deadline")
		}
		return f.restart(ctx, executable)
	}, func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || len(f.restarted) != 1 {
		t.Fatalf("restarts = %q, %v", f.restarted, err)
	}
	f.selects(f.Current)
}

func TestWindowsSwitchKeepsAConfirmedRuntime(t *testing.T) {
	f := newSwitchFixture(t)
	f.prepare()
	f.selects(f.Current) // Preparation runs beside the serving node.
	if err := f.Run(t.Context(), succeed, f.restart, confirmed); err != nil || len(f.restarted) != 0 {
		t.Fatalf("restarts = %q, %v", f.restarted, err)
	}
	f.selects(f.Next)
	f.absent(runtimeFailureFile, f.Request, "runtime/control-next.exe")
	var previous RuntimeBinary
	if err := store.Read(f.path("runtime-previous.json"), &previous); err != nil || previous != f.Current {
		t.Fatalf("previous selection = %+v, %v", previous, err)
	}
}

func TestWindowsSwitchLeavesARunningRuntimeAlone(t *testing.T) {
	f := newSwitchFixture(t)
	f.prepare()
	lock := flock.New(f.path("runtime.lock"))
	defer func() { _ = lock.Close() }()
	err := f.Run(t.Context(), func(context.Context, string) error {
		_, err := lock.TryLock()
		return err
	}, f.restart, func(context.Context) error { return errors.New("not ready") })
	if err == nil || !strings.Contains(err.Error(), "still in use") || len(f.restarted) != 0 {
		t.Fatalf("restarts = %q, %v", f.restarted, err)
	}
	f.selects(f.Next)
	if failure, err := recentRuntimeFailure(f.Dir, f.Next.Asset.SHA256); err != nil || failure == nil || failure.Restored {
		t.Fatalf("failure record = %+v, %v", failure, err)
	}
}

func TestWindowsSwitchWithoutAPreviousVersion(t *testing.T) {
	broken := func(context.Context, string) error { return errors.New("fixture failure") }
	t.Run("first update", func(t *testing.T) {
		f := newSwitchFixture(t)
		// A console process that never saved a selection only knows its path.
		installed := f.Current
		f.Current = RuntimeBinary{Path: installed.Path}
		for _, name := range []string{"runtime.json", "runtime/control.exe"} {
			if err := os.Remove(f.path(name)); err != nil {
				t.Fatal(err)
			}
		}
		f.prepare()
		if err := f.Run(t.Context(), broken, f.restart, confirmed); err == nil {
			t.Fatal("failure was not reported")
		}
		if len(f.restarted) != 1 || f.restarted[0] != installed.Path {
			t.Fatalf("previous runtime starts: %q", f.restarted)
		}
		var selected RuntimeBinary
		if err := store.Read(f.path("runtime.json"), &selected); err != nil || selected != f.Current {
			t.Fatalf("selection = %+v, %v", selected, err)
		}
	})
	t.Run("relocation", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.Next = f.Current
		f.write(f.Request, f.Next)
		f.prepare()
		if err := f.Run(t.Context(), broken, f.restart, confirmed); err == nil || len(f.restarted) != 0 {
			t.Fatalf("restarts = %q, %v", f.restarted, err)
		}
		f.absent(runtimeFailureFile)
	})
	t.Run("migration", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.Next, f.Migration = f.Current, true
		f.write(f.Request, f.Next)
		f.prepare()
		if err := f.Run(t.Context(), broken, f.restart, confirmed); err == nil || len(f.restarted) != 1 {
			t.Fatalf("restarts = %q, %v", f.restarted, err)
		}
		f.selects(f.Current)
	})
}

func TestWindowsSwitchStopsBeforeShutdownWithoutSpace(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs enforced directory permissions")
	}
	f := newSwitchFixture(t)
	dir := filepath.Dir(WindowsRuntimePath(f.Dir))
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if err := f.Prepare(); err == nil || !strings.Contains(err.Error(), "stage the next runtime") {
		t.Fatalf("preparation error = %v", err)
	}
	f.selects(f.Current)
	f.absent(runtimeFailureFile)
}

func TestWindowsSwitchRestoresWhenTheExecutableCannotBeReplaced(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs enforced directory permissions")
	}
	f := newSwitchFixture(t)
	f.prepare()
	dir := filepath.Dir(WindowsRuntimePath(f.Dir))
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if err := f.Run(t.Context(), succeed, f.restart, confirmed); !errors.Is(err, os.ErrPermission) || len(f.restarted) != 1 {
		t.Fatalf("restarts = %q, %v", f.restarted, err)
	}
	f.selects(f.Current)
}

func TestUpdaterReportsAFailedUpdateInsteadOfRepeatingIt(t *testing.T) {
	old := buildinfo.Info{Version: "v1", OS: "windows", Arch: "amd64", SHA256: strings.Repeat("a", 64)}
	command := Command{ID: strings.Repeat("c", 64), Version: "v2", Asset: Asset{OS: "windows", Arch: "amd64", File: AssetName("windows", "amd64"), Size: 3, SHA256: strings.Repeat("b", 64)}, LeaseUntil: time.Now().Add(time.Minute)}
	for _, test := range []struct {
		name             string
		reserved, failed bool
		age              time.Duration
	}{
		{name: "offer", failed: true},
		{name: "reservation from before the restart", reserved: true, failed: true},
		{name: "old failure", age: 2 * RuntimeRetryDelay},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := store.Write(filepath.Join(dir, runtimeFailureFile), RuntimeFailure{Version: "v2", SHA256: command.Asset.SHA256, At: time.Now().Add(-test.age), Error: "fixture failure", Restored: true}); err != nil {
				t.Fatal(err)
			}
			if test.reserved {
				if err := store.Write(filepath.Join(dir, "update-maintenance.json"), command); err != nil {
					t.Fatal(err)
				}
			}
			a, err := NewUpdater(UpdaterOptions{Gateway: "http://127.0.0.1:1", Dir: dir, CacheDir: t.TempDir(), Software: old,
				Busy: func() bool { return false }, Pause: func() bool { return true }, Resume: func() {}, Report: func(context.Context, Status) error { return nil }})
			if err != nil {
				t.Fatal(err)
			}
			if !test.reserved {
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				a.process(ctx, queuedCommand{"update.offer", command})
			}
			s := a.Snapshot()
			reported := s.State == "error" && !s.Paused && s.Restored && s.ID == command.ID && strings.Contains(s.Error, "fixture failure")
			if reported != test.failed {
				t.Fatalf("status = %+v", s)
			}
			if _, err := os.Stat(a.marker()); test.failed && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("reservation remains: %v", err)
			}
			if data, err := json.Marshal(s); err != nil || strings.Contains(string(data), `"restored":true`) != test.failed {
				t.Fatalf("reported status: %s, %v", data, err)
			}
		})
	}
}
