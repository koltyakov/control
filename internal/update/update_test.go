package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/workgate"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "version" && os.Args[2] == "--json" {
		_ = json.NewEncoder(os.Stdout).Encode(buildinfo.Current())
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestUnverifiedUploadNeverReplacesPublishedBinary(t *testing.T) {
	data := []byte("trusted binary")
	sum := sha256.Sum256(data)
	a := Asset{OS: "linux", Arch: "amd64", File: AssetName("linux", "amd64"), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	repo, err := OpenRepository(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.Upload(bytes.NewReader(data), a); err != nil {
		t.Fatal(err)
	}
	if err = repo.Upload(strings.NewReader("different data"), a); err == nil {
		t.Fatal("accepted corrupt binary")
	}
	if err = Verify(repo.Blob(a.SHA256), a); err != nil {
		t.Fatal("corrupt upload damaged published binary", err)
	}
	m := Manifest{Version: "v1", Assets: []Asset{a}}
	d, err := repo.Publish(m, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.BeginInstall(d.ID, []string{"worker"}); err != nil {
		t.Fatal(err)
	}
	m.Version = "v2"
	if _, err = repo.Publish(m, "test"); err == nil {
		t.Fatal("superseded an installing update")
	}
	reloaded, err := OpenRepository(repo.dir)
	if err != nil {
		t.Fatal(err)
	}
	if d := reloaded.Current(); d.Phase != "installing" || len(d.Participants) != 1 {
		t.Fatal("lost rollout participants on restart")
	}
}

func TestPublishSkipsRebuiltVersion(t *testing.T) {
	for _, phase := range []string{"staging", "installing", "complete"} {
		t.Run(phase, func(t *testing.T) {
			repo, err := OpenRepository(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			manifest := Manifest{Version: "v1", CreatedAt: time.Now().UTC()}
			for _, data := range []string{"original binary", "rebuilt binary"} {
				sum := sha256.Sum256([]byte(data))
				asset := Asset{OS: "linux", Arch: "amd64", File: AssetName("linux", "amd64"), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
				if err = repo.Upload(strings.NewReader(data), asset); err != nil {
					t.Fatal(err)
				}
				manifest.Assets = []Asset{asset}
				if repo.Current() == nil {
					deployment, err := repo.Publish(manifest, "development")
					if err != nil {
						t.Fatal(err)
					}
					if phase == "installing" {
						err = repo.BeginInstall(deployment.ID, []string{"worker"})
					} else {
						err = repo.SetPhase(deployment.ID, phase, nil)
					}
					if err != nil {
						t.Fatal(err)
					}
					continue
				}
				before := repo.Current()
				manifest.CreatedAt = manifest.CreatedAt.Add(time.Hour)
				deployment, err := repo.Publish(manifest, "rebuilt")
				if err != nil || deployment.ID != before.ID || deployment.Phase != phase || deployment.Source != before.Source || !deployment.UpdatedAt.Equal(before.UpdatedAt) {
					t.Fatalf("rebuilt version changed deployment: %+v, %v", deployment, err)
				}
				reloaded, err := OpenRepository(repo.dir)
				if err != nil || reloaded.Current().ID != before.ID {
					t.Fatalf("rebuilt version changed persisted deployment: %v", err)
				}
			}
		})
	}
}

func TestIsCurrentKeepsBinaryValidationStrict(t *testing.T) {
	asset := Asset{OS: "linux", Arch: "amd64", SHA256: strings.Repeat("a", 64)}
	info := buildinfo.Info{Version: "v1", OS: asset.OS, Arch: asset.Arch, SHA256: strings.Repeat("b", 64)}
	if !IsCurrent(info, "v1", asset) || Matches(info, asset) {
		t.Fatal("same version must skip replacement without matching the checksum")
	}
	if IsCurrent(info, "v2", asset) || IsCurrent(info, "", asset) {
		t.Fatal("different or missing version matched a different checksum")
	}
	info.OS = "windows"
	if IsCurrent(info, "v1", asset) {
		t.Fatal("same version matched a different platform")
	}
	info.OS, info.Arch = asset.OS, "arm64"
	if IsCurrent(info, "v1", asset) {
		t.Fatal("same version matched a different architecture")
	}
}

func TestSupervisedRuntimeStillNeedsMigration(t *testing.T) {
	asset := Asset{OS: "windows", Arch: "amd64", SHA256: strings.Repeat("a", 64)}
	software := buildinfo.Info{Version: "target", OS: asset.OS, Arch: asset.Arch, SHA256: asset.SHA256, Runtime: "supervised"}
	if IsCurrent(software, "target", asset) {
		t.Fatal("a retained legacy supervisor was acknowledged as fully updated")
	}
	if !IsSoftwareCurrent(software, "target", asset) {
		t.Fatal("runtime migration blocked selected-software compatibility")
	}
	if !Matches(software, asset) {
		t.Fatal("runtime observation weakened byte validation")
	}
	software.Runtime = "single"
	if !IsCurrent(software, "target", asset) {
		t.Fatal("the migrated runtime was not acknowledged")
	}
	software.Runtime = ""
	if !IsCurrent(software, "target", asset) {
		t.Fatal("older executable metadata lost compatibility")
	}
}

func TestUpdaterSkipsSameVersionWithoutDownloadOrRestart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("same-version update downloaded a binary")
		http.NotFound(w, r)
	}))
	defer server.Close()
	gate := workgate.New()
	active, err := gate.Enter(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer active()
	info := buildinfo.Info{Version: "v1", OS: "linux", Arch: "amd64", SHA256: strings.Repeat("a", 64)}
	options := UpdaterOptions{Dir: t.TempDir(), CacheDir: filepath.Join(t.TempDir(), "cache"), Gateway: server.URL, Software: info,
		Busy: func() bool { n, _ := gate.State(); return n > 0 }, Pause: gate.PauseIfIdle, Resume: gate.Resume,
		Report: func(context.Context, Status) error { return nil },
		Apply:  func(string) error { t.Error("same-version update restarted node"); return nil },
	}
	a, err := NewUpdater(options)
	if err != nil {
		t.Fatal(err)
	}
	command := Command{ID: strings.Repeat("c", 64), Version: "v1", Asset: Asset{OS: info.OS, Arch: info.Arch, File: AssetName(info.OS, info.Arch), Size: 1, SHA256: strings.Repeat("b", 64)}}
	a.process(t.Context(), queuedCommand{"update.offer", command})
	a.process(t.Context(), queuedCommand{"update.commit", command})
	a.process(t.Context(), queuedCommand{"update.resume", command})
	if s := a.Snapshot(); s.State != "applied" || s.ID != command.ID || s.Paused || a.staged != "" {
		t.Fatalf("same-version update was not skipped: %+v", s)
	}
	active()
	command.LeaseUntil = time.Now().Add(time.Minute)
	a.process(t.Context(), queuedCommand{"update.prepare", command})
	restarted, err := NewUpdater(options)
	if err != nil {
		t.Fatal(err)
	}
	if s := restarted.Snapshot(); !s.Paused || s.State != "applied" {
		t.Fatalf("same-version reservation lost on restart: %+v", s)
	}
	restarted.process(t.Context(), queuedCommand{"update.resume", command})
}

func TestUpdaterWaitsForWorkAndRequiresLiveReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	stat, err := f.Stat()
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	info := buildinfo.Current()
	asset := Asset{OS: info.OS, Arch: info.Arch, File: AssetName(info.OS, info.Arch), Size: stat.Size(), SHA256: info.SHA256}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, executable) }))
	defer server.Close()
	gate := workgate.New()
	active, err := gate.Enter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer active()
	old := info
	old.Version = "old-version"
	old.SHA256 = strings.Repeat("0", 64)
	applied := 0
	options := UpdaterOptions{Dir: t.TempDir(), CacheDir: filepath.Join(t.TempDir(), "cache"), Gateway: server.URL, Software: old, Busy: func() bool { n, _ := gate.State(); return n > 0 }, Pause: gate.PauseIfIdle, Resume: gate.Resume, Report: func(context.Context, Status) error { return nil }, Apply: func(path string) error { applied++; return Verify(path, asset) }}
	a, err := NewUpdater(options)
	if err != nil {
		t.Fatal(err)
	}
	command := Command{ID: strings.Repeat("a", 64), Version: info.Version, Asset: asset, LeaseUntil: time.Now().Add(time.Minute)}
	a.process(ctx, queuedCommand{"update.offer", command})
	if s := a.Snapshot(); s.State != "staged" || s.StagedSoftware != info {
		t.Fatalf("staging: %+v", s)
	}
	a.process(ctx, queuedCommand{"update.prepare", command})
	a.process(ctx, queuedCommand{"update.commit", command})
	if applied != 0 || a.Snapshot().Paused {
		t.Fatal("updated while work was active")
	}
	active()
	a.process(ctx, queuedCommand{"update.commit", command})
	if applied != 0 {
		t.Fatal("commit without reservation")
	}
	a.process(ctx, queuedCommand{"update.prepare", command})
	if !a.Snapshot().Paused {
		t.Fatal("idle reservation missing")
	}
	waitCtx, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	if release, err := gate.Enter(waitCtx); err == nil {
		release()
		t.Fatal("accepted work during reservation")
	}
	stop()
	a.process(ctx, queuedCommand{"update.commit", command})
	if applied != 1 {
		t.Fatal("idle committed update did not apply")
	}
	// A restarted process keeps admissions closed until the coordinator resumes.
	gate.Resume()
	options.Software = info
	restarted, err := NewUpdater(options)
	if err != nil {
		t.Fatal(err)
	}
	if s := restarted.Snapshot(); !s.Paused || s.State != "applied" {
		t.Fatalf("lost restart reservation: %+v", s)
	}
	restarted.process(ctx, queuedCommand{"update.resume", command})
	if _, paused := gate.State(); paused {
		t.Fatal("resume did not release gate")
	}
	if _, err := os.Stat(filepath.Join(options.Dir, "update-maintenance.json")); !os.IsNotExist(err) {
		t.Fatal("reservation marker retained")
	}
	// A truncated candidate must never be executed or applied.
	bad := command
	bad.ID = strings.Repeat("b", 64)
	bad.Asset.Size++
	a.process(ctx, queuedCommand{"update.offer", bad})
	if a.Snapshot().State != "error" {
		t.Fatal("accepted truncated update")
	}
}

func TestVerifyDetectsChangedFileWithPreservedMetadata(t *testing.T) {
	data := []byte("cached binary")
	sum := sha256.Sum256(data)
	asset := Asset{Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	path := filepath.Join(t.TempDir(), "control")
	if err := os.WriteFile(path, data, 0755); err != nil {
		t.Fatal(err)
	}
	if err := Verify(path, asset); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(path, asset); err != nil {
		t.Fatal(err)
	}
	changed := bytes.Repeat([]byte("x"), len(data))
	if err := os.WriteFile(path, changed, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := Verify(path, asset); err == nil {
		t.Fatal("Verify accepted different bytes with the original size and mtime")
	}
}

func TestUpdaterReportsRetryFailureAndSuppressUnchangedSuccess(t *testing.T) {
	calls := 0
	a := &Updater{options: UpdaterOptions{
		Busy: func() bool { return false },
		Report: func(context.Context, Status) error {
			calls++
			if calls == 1 {
				return errors.New("disconnected")
			}
			return nil
		},
	}}
	a.report(t.Context())
	a.report(t.Context())
	a.report(t.Context())
	if calls != 2 {
		t.Fatalf("failed report wasn't retried, or successful report wasn't suppressed: %d", calls)
	}
	a.lastAt = time.Now().Add(-6 * time.Second)
	a.report(t.Context())
	a.set("staged", nil)
	a.report(t.Context())
	if calls != 4 {
		t.Fatalf("heartbeat or changed state wasn't sent: %d", calls)
	}
}

func TestUpdaterRelaxedUnchangedIntervalStillReportsNewConnections(t *testing.T) {
	calls, session := 0, uint64(1)
	interval := 30 * time.Second
	a := &Updater{options: UpdaterOptions{
		Busy:              func() bool { return false },
		Report:            func(context.Context, Status) error { calls++; return nil },
		UnchangedInterval: func() time.Duration { return interval },
		Session:           func() uint64 { return session },
	}}
	a.report(t.Context())
	a.lastAt = time.Now().Add(-6 * time.Second)
	a.report(t.Context())
	if calls != 1 {
		t.Fatalf("relaxed gateway still received a five-second heartbeat: %d", calls)
	}
	session++
	a.report(t.Context())
	if calls != 2 {
		t.Fatal("a new gateway connection did not receive current status")
	}
	a.lastAt = time.Now().Add(-interval)
	a.report(t.Context())
	a.set("staged", nil)
	a.report(t.Context())
	if calls != 4 {
		t.Fatalf("relaxed heartbeat or changed state wasn't sent: %d", calls)
	}
	interval = 0 // An older gateway keeps the five-second default.
	a.lastAt = time.Now().Add(-6 * time.Second)
	a.report(t.Context())
	if calls != 5 {
		t.Fatalf("default heartbeat wasn't restored: %d", calls)
	}
}

func TestDamagedReservationStartsWithoutOne(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "cut": `{"id":"ab`, "zeroed": "\x00\x00"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "update-maintenance.json")
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			paused := false
			a, err := NewUpdater(UpdaterOptions{Dir: dir, Software: buildinfo.Current(), Busy: func() bool { return false }, Pause: func() bool { paused = true; return true }, Resume: func() {}})
			if err != nil {
				t.Fatal(err)
			}
			if s := a.Snapshot(); paused || s.Paused || s.State != "idle" {
				t.Fatal("a damaged record still reserved the node", s)
			}
			if kept, err := os.ReadFile(path + ".corrupt"); err != nil || string(kept) != content {
				t.Fatal("the damaged record was not kept", err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("the damaged record is still in place", err)
			}
		})
	}
}
