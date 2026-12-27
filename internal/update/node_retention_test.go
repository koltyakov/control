package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/store"
	"github.com/koltyakov/control/internal/testutil"
)

type nodeRuntime struct {
	Path    string `json:"path"`
	Version string `json:"version"`
	Asset   Asset  `json:"asset"`
}

func nodeRetentionBinary(t *testing.T, dir, version string) nodeRuntime {
	t.Helper()
	data := []byte(version)
	hash := sha256.Sum256(data)
	asset := Asset{OS: "linux", Arch: "amd64", File: AssetName("linux", "amd64"), Size: int64(len(data)), SHA256: hex.EncodeToString(hash[:])}
	path := filepath.Join(dir, "updates", asset.SHA256, asset.File)
	if err := SaveBinary(strings.NewReader(version), path, asset); err != nil {
		t.Fatal(err)
	}
	return nodeRuntime{Path: path, Version: version, Asset: asset}
}

func TestNodePruneKeepsCurrentAndPendingBinaries(t *testing.T) {
	dir := t.TempDir()
	current := nodeRetentionBinary(t, dir, "current")
	previous := nodeRetentionBinary(t, dir, "previous")
	obsolete := nodeRetentionBinary(t, dir, "obsolete")
	staged := nodeRetentionBinary(t, dir, "staged")
	requested := nodeRetentionBinary(t, dir, "requested")
	for name, binary := range map[string]nodeRuntime{"runtime.json": current, "runtime-previous.json": previous, "runtime-request.json": requested} {
		if err := store.Write(filepath.Join(dir, name), binary); err != nil {
			t.Fatal(err)
		}
	}
	a := &Updater{options: UpdaterOptions{Dir: dir, Software: buildinfo.Info{Version: current.Version, OS: current.Asset.OS, Arch: current.Asset.Arch, SHA256: current.Asset.SHA256}}, staged: staged.Path}
	if err := a.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, binary := range []nodeRuntime{current, staged, requested} {
		if err := Verify(binary.Path, binary.Asset); err != nil {
			t.Fatal("removed a referenced binary", err)
		}
	}
	for _, path := range []string{filepath.Dir(previous.Path), filepath.Dir(obsolete.Path), filepath.Join(dir, "runtime-previous.json")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("obsolete binary or recovery record retained: %s, %v", path, err)
		}
	}
	// Superseding a download releases it without waiting for another restart.
	a.staged = ""
	if err := a.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staged.Path); !os.IsNotExist(err) {
		t.Fatal("superseded download retained", err)
	}
	// A stable Windows launch copy is not under updates. Its versioned source
	// must remain available for supervisor validation and subsequent launches.
	stable := filepath.Join(dir, "runtime", "control.exe")
	if err := SaveBinary(strings.NewReader(current.Version), stable, current.Asset); err != nil {
		t.Fatal(err)
	}
	if err := a.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := Verify(current.Path, current.Asset); err != nil {
		t.Fatal("removed stable runtime source", err)
	}
}

func TestNodePrunePreservesFailedStartupRecovery(t *testing.T) {
	dir := t.TempDir()
	previous := nodeRetentionBinary(t, dir, "previous")
	candidate := nodeRetentionBinary(t, dir, "candidate")
	for name, binary := range map[string]nodeRuntime{"runtime.json": candidate, "runtime-previous.json": previous} {
		if err := store.Write(filepath.Join(dir, name), binary); err != nil {
			t.Fatal(err)
		}
	}
	// Even an equal version is insufficient when the selected checksum differs.
	a := &Updater{options: UpdaterOptions{Dir: dir, Software: buildinfo.Info{Version: candidate.Version, OS: previous.Asset.OS, Arch: previous.Asset.Arch, SHA256: previous.Asset.SHA256}}}
	if err := a.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, binary := range []nodeRuntime{previous, candidate} {
		if err := Verify(binary.Path, binary.Asset); err != nil {
			t.Fatal("removed startup recovery binary", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "runtime-previous.json")); err != nil {
		t.Fatal("removed startup recovery selection", err)
	}
}

// The updater already runs while a new version is still opening its listener.
func TestNodePruneWaitsForConfirmedStartup(t *testing.T) {
	dir := t.TempDir()
	current, previous := nodeRetentionBinary(t, dir, "current"), nodeRetentionBinary(t, dir, "previous")
	starting := filepath.Join(dir, RuntimeStartingFile)
	for path, value := range map[string]any{
		filepath.Join(dir, "runtime.json"): current, filepath.Join(dir, "runtime-previous.json"): previous,
		starting: map[string]string{"sha256": current.Asset.SHA256},
	} {
		if err := store.Write(path, value); err != nil {
			t.Fatal(err)
		}
	}
	a := &Updater{options: UpdaterOptions{Dir: dir, Software: buildinfo.Info{Version: current.Version, OS: current.Asset.OS, Arch: current.Asset.Arch, SHA256: current.Asset.SHA256}}}
	if err := a.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := Verify(previous.Path, previous.Asset); err != nil {
		t.Fatal("removed the previous binary before startup was confirmed", err)
	}
	if err := os.Remove(starting); err != nil {
		t.Fatal(err)
	}
	if err := a.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(previous.Path); !os.IsNotExist(err) {
		t.Fatal("previous binary retained after confirmation", err)
	}
}

func TestNodeUpdaterCleansAtStartupAndAfterOffers(t *testing.T) {
	dir := t.TempDir()
	current := nodeRetentionBinary(t, dir, "current")
	old := nodeRetentionBinary(t, dir, "old")
	if err := store.Write(filepath.Join(dir, "runtime.json"), current); err != nil {
		t.Fatal(err)
	}
	reports := make(chan Status, 8)
	a, err := NewUpdater(UpdaterOptions{
		Dir: dir, Software: buildinfo.Info{Version: current.Version, OS: current.Asset.OS, Arch: current.Asset.Arch, SHA256: current.Asset.SHA256},
		Busy: func() bool { return false }, Pause: func() bool { return true }, Resume: func() {},
		Report: func(_ context.Context, status Status) error { reports <- status; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("updater did not stop")
		}
	})
	select {
	case <-reports:
	case <-time.After(5 * time.Second):
		t.Fatal("updater did not report startup")
	}
	if _, err := os.Stat(old.Path); !os.IsNotExist(err) {
		t.Fatal("startup retained obsolete binary", err)
	}
	obsolete := nodeRetentionBinary(t, dir, "obsolete")
	command := Command{ID: strings.Repeat("c", 64), Version: current.Version, Asset: current.Asset}
	data, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	a.Receive("update.offer", data)
	waitReport := func(matches func(Status) bool) {
		t.Helper()
		wait := time.NewTimer(5 * time.Second)
		defer wait.Stop()
		for {
			select {
			case report := <-reports:
				if matches(report) {
					return
				}
			case <-wait.C:
				t.Fatal("updater did not process command")
			}
		}
	}
	waitReport(func(report Status) bool { return report.ID == command.ID })
	if _, err := os.Stat(obsolete.Path); !os.IsNotExist(err) {
		t.Fatal("update offer retained obsolete binary", err)
	}
	// Queue a distinct reservation after repeated offers so its report proves
	// all preceding duplicates were processed, not just a periodic status tick.
	obsolete = nodeRetentionBinary(t, dir, "obsolete")
	for range 3 {
		a.Receive("update.offer", data)
	}
	command.LeaseUntil = time.Now().Add(time.Minute)
	data, err = json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	a.Receive("update.prepare", data)
	waitReport(func(report Status) bool { return report.Paused })
	if err := Verify(obsolete.Path, obsolete.Asset); err != nil {
		t.Fatal("duplicate offer ran binary cleanup", err)
	}
	// A new deployment still cleans promptly and releases the old reservation.
	command.ID = strings.Repeat("d", 64)
	data, err = json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	a.Receive("update.offer", data)
	waitReport(func(report Status) bool { return report.ID == command.ID && !report.Paused })
	if _, err := os.Stat(obsolete.Path); !os.IsNotExist(err) {
		t.Fatal("new update offer retained obsolete binary", err)
	}
}

func TestNodeUpdaterCleansOnlyEligibleRetries(t *testing.T) {
	dir := t.TempDir()
	current := nodeRetentionBinary(t, dir, "current")
	if err := store.Write(filepath.Join(dir, "runtime.json"), current); err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		// A non-transient failure; restart-window errors retry within an attempt.
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	a, err := NewUpdater(UpdaterOptions{
		Dir: dir, CacheDir: filepath.Join(t.TempDir(), "cache"), Gateway: server.URL, Software: buildinfo.Info{Version: current.Version, OS: current.Asset.OS, Arch: current.Asset.Arch, SHA256: current.Asset.SHA256},
		Busy: func() bool { return false }, Pause: func() bool { return true }, Resume: func() {},
		Report: func(context.Context, Status) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	candidate := current.Asset
	candidate.SHA256 = strings.Repeat("b", 64)
	command := queuedCommand{"update.offer", Command{ID: strings.Repeat("c", 64), Version: "next", Asset: candidate}}
	a.process(t.Context(), command)
	if downloads.Load() != 1 || a.Snapshot().State != "error" {
		t.Fatal("failed offer did not enter retry backoff")
	}
	obsolete := nodeRetentionBinary(t, dir, "obsolete")
	a.process(t.Context(), command)
	if downloads.Load() != 1 {
		t.Fatal("retried download during backoff")
	}
	if err := Verify(obsolete.Path, obsolete.Asset); err != nil {
		t.Fatal("offer in retry backoff ran binary cleanup", err)
	}
	a.nextAttempt = time.Time{}
	a.process(t.Context(), command)
	if downloads.Load() != 2 || a.Snapshot().State != "error" {
		t.Fatal("eligible retry did not attempt download")
	}
	if _, err := os.Stat(obsolete.Path); !os.IsNotExist(err) {
		t.Fatal("eligible retry retained obsolete binary", err)
	}
}

func TestNodePruneFailsClosed(t *testing.T) {
	for _, problem := range []string{"runtime.json", "runtime-request.json", "runtime-previous.json", "missing-current", "cancelled"} {
		t.Run(problem, func(t *testing.T) {
			dir := t.TempDir()
			current := nodeRetentionBinary(t, dir, "current")
			old := nodeRetentionBinary(t, dir, "old")
			if err := store.Write(filepath.Join(dir, "runtime.json"), current); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch problem {
			case "cancelled":
				cancel()
			case "missing-current":
				if err := os.Remove(current.Path); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(filepath.Join(dir, problem), []byte("{broken"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			a := &Updater{options: UpdaterOptions{Dir: dir, Software: buildinfo.Info{Version: current.Version, OS: current.Asset.OS, Arch: current.Asset.Arch, SHA256: current.Asset.SHA256}}}
			if err := a.prune(ctx); err == nil {
				t.Fatal("unsafe cleanup succeeded")
			}
			if err := Verify(old.Path, old.Asset); err != nil {
				t.Fatal("unsafe cleanup removed binary", err)
			}
		})
	}
}

func TestUpdaterReportsDuringLongStaging(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reports atomic.Int32
		a := &Updater{options: UpdaterOptions{
			Busy:   func() bool { return false },
			Report: func(context.Context, Status) error { reports.Add(1); return nil },
		}}
		release := make(chan struct{})
		result := make(chan error, 1)
		go func() { result <- a.whileReporting(t.Context(), func() error { <-release; return nil }) }()
		time.Sleep(61 * time.Second)
		synctest.Wait()
		// The first report is due at the first tick, then at least every five seconds.
		if got := reports.Load(); got < 10 {
			t.Fatalf("got %d status reports during a one-minute stage", got)
		}
		close(release)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	})
}

func TestNodePruneHashesOnlyWhenDeleting(t *testing.T) {
	dir := t.TempDir()
	current := nodeRetentionBinary(t, dir, "current")
	if err := store.Write(filepath.Join(dir, "runtime.json"), current); err != nil {
		t.Fatal(err)
	}
	a := &Updater{options: UpdaterOptions{Dir: dir, Software: buildinfo.Info{Version: current.Version, OS: current.Asset.OS, Arch: current.Asset.Arch, SHA256: current.Asset.SHA256}}}
	// A corrupt binary proves whether hashing ran: with nothing to delete, it did not.
	if err := os.WriteFile(current.Path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.prune(t.Context()); err != nil {
		t.Fatal("idle cleanup hashed the running binary", err)
	}
	old := nodeRetentionBinary(t, dir, "old")
	if err := a.prune(t.Context()); err == nil {
		t.Fatal("cleanup deleted a binary without verifying the current one")
	}
	if err := Verify(old.Path, old.Asset); err != nil {
		t.Fatal("failed verification still removed a binary", err)
	}
	if err := store.Write(filepath.Join(dir, "runtime-previous.json"), old); err != nil {
		t.Fatal(err)
	}
	if err := a.prune(t.Context()); err == nil {
		t.Fatal("cleanup removed recovery state without verifying the current binary")
	}
	if _, err := os.Stat(filepath.Join(dir, "runtime-previous.json")); err != nil {
		t.Fatal("failed verification removed recovery state", err)
	}
}

func TestNodePruneCannotFollowLinksOutsideUpdateStorage(t *testing.T) {
	dir := t.TempDir()
	old := nodeRetentionBinary(t, dir, "old")
	external := t.TempDir()
	path := filepath.Join(external, "keep")
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	testutil.Symlink(t, external, filepath.Join(filepath.Dir(old.Path), "external"))
	linked := filepath.Join(dir, "updates", strings.Repeat("a", 64))
	testutil.Symlink(t, external, linked)
	a := &Updater{options: UpdaterOptions{Dir: dir}}
	if err := a.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
		t.Fatalf("cleanup escaped update storage: %q, %v", data, err)
	}
	if _, err := os.Lstat(linked); err != nil {
		t.Fatal("removed symlink entry", err)
	}
}
