package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/gatewayroute"
	"github.com/koltyakov/control/internal/store"
)

// UpdaterOptions supplies node-owned work admission and restart callbacks.
type UpdaterOptions struct {
	Gateway, Token, Dir string
	CacheDir            string // Empty selects the OS machine-wide download cache.
	Software            buildinfo.Info
	// Route carries gateway selection reads and binary downloads.
	Route  gatewayroute.Route
	Busy   func() bool
	Pause  func() bool
	Resume func()
	Report func(context.Context, Status) error
	Apply  func(string) error
	// Only proxied nodes with a known worker can reserve and park for that
	// worker. Parking must refuse live gateway traffic, never cancel it.
	ProxyWorker   string
	ProxyURL      string
	ParkGateway   func(time.Time) bool
	ResumeGateway func()
	// UnchangedInterval, when set, returns how long unchanged status may go
	// unsent; zero keeps the five-second default. Session changes with each
	// gateway connection, which always receives the current status.
	UnchangedInterval func() time.Duration
	Session           func() uint64
}

type queuedCommand struct {
	kind    string
	command Command
}

// Updater stages gateway-published binaries and applies them under an idle reservation.
// It is part of the node service, not an AI agent or a separate execution role.
type Updater struct {
	options     UpdaterOptions
	commands    chan queuedCommand
	mu          sync.Mutex
	status      Status
	target      Command
	lease       time.Time
	staged      string
	nextAttempt time.Time
	// deadlineRejected marks an error that ends by itself at nextAttempt.
	deadlineRejected bool
	reportMu         sync.Mutex
	lastReport       Status
	lastAt           time.Time
	lastSession      uint64
	reported         bool
}

func NewUpdater(options UpdaterOptions) (*Updater, error) {
	a := &Updater{options: options, commands: make(chan queuedCommand, 32), status: Status{Software: options.Software, State: "idle"}}
	a.status.ProxyDrain = options.ParkGateway != nil && ValidDigest(options.ProxyWorker) && options.ProxyURL != ""
	var saved Command
	if err := store.Read(a.marker(), &saved); store.Damaged(err) {
		// The marker only keeps a reservation across a restart. Without it the
		// node accepts work, as after the reservation's expiry, and the gateway
		// offers the update again.
		slog.Warn("the update reservation record is damaged; moved it aside and starting without a reservation", "error", err)
		if err := store.MoveAside(a.marker()); err != nil {
			return nil, err
		}
		saved = Command{}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if saved.ID != "" && a.failedBefore(saved) {
		// The reservation ended with the update it was made for.
		if err := os.Remove(a.marker()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		saved = Command{}
	}
	if saved.ID != "" && (saved.ProxyFor == "" || a.validProxy(saved)) && time.Now().Before(saved.LeaseUntil) && options.Pause() {
		a.target, a.lease = saved, saved.LeaseUntil
		a.staged = a.stagePath(saved.Asset)
		a.status.ID, a.status.State, a.status.Paused = saved.ID, "ready", true
		a.status.LeaseUntil = saved.LeaseUntil
		a.status.ProxyFor = saved.ProxyFor
		if IsCurrent(options.Software, saved.Version, saved.Asset) {
			a.status.State = "applied"
		}
	}
	return a, nil
}

func (a *Updater) marker() string { return filepath.Join(a.options.Dir, "update-maintenance.json") }
func (a *Updater) stagePath(asset Asset) string {
	return filepath.Join(a.options.Dir, "updates", asset.SHA256, asset.File)
}

// Receive is called only for messages authenticated as originating at the gateway.
func (a *Updater) Receive(kind string, data []byte) {
	var command Command
	if json.Unmarshal(data, &command) != nil || !ValidDigest(command.ID) {
		return
	}
	select {
	case a.commands <- queuedCommand{kind, command}:
	default:
	}
}

func (a *Updater) Snapshot() Status {
	a.mu.Lock()
	s := a.status
	a.mu.Unlock()
	s.Busy, s.SeenAt = a.options.Busy(), time.Now().UTC()
	return s
}

func (a *Updater) set(state string, err error) {
	a.mu.Lock()
	a.status.State, a.status.Error, a.status.ID, a.status.Restored = state, ShortError(err), a.target.ID, false
	a.mu.Unlock()
}

// failedBefore reports an update that recently stopped this node without
// starting, instead of stopping the node for it again.
func (a *Updater) failedBefore(command Command) bool {
	if IsCurrent(a.options.Software, command.Version, command.Asset) {
		return false
	}
	failure, err := recentRuntimeFailure(a.options.Dir, command.Asset.SHA256)
	if err != nil {
		slog.Warn("read the failed update record", "error", err)
	}
	if failure == nil {
		return false
	}
	slog.Error("node update failed", "version", failure.Version, "error", failure.Error)
	a.target, a.nextAttempt = command, failure.retryAt()
	a.mu.Lock()
	a.status.ID, a.status.State = command.ID, "error"
	a.status.Error, a.status.Restored = ShortError(failure.err()), failure.Restored
	a.mu.Unlock()
	return true
}

// report sends changed status immediately and unchanged status after at least
// five seconds. The two-second Run tick bounds the usual heartbeat at six
// seconds, within the gateway's eight-second freshness window. A gateway with
// telemetry liveness keeps reports fresh through heartbeats, so the node may
// supply a longer unchanged interval; each new connection is still reported.
func (a *Updater) report(ctx context.Context) {
	// The cache miss callback and the staging heartbeat can coincide. Keep
	// snapshots and sends in order without holding the status lock over I/O.
	a.reportMu.Lock()
	defer a.reportMu.Unlock()
	snapshot := a.Snapshot()
	comparable := snapshot
	comparable.SeenAt = time.Time{}
	interval := 5 * time.Second
	if a.options.UnchangedInterval != nil {
		interval = max(interval, a.options.UnchangedInterval())
	}
	var session uint64
	if a.options.Session != nil {
		session = a.options.Session()
	}
	changed := !a.reported || comparable != a.lastReport || session != a.lastSession
	due := time.Since(a.lastAt) >= interval
	if changed || due {
		if err := a.options.Report(ctx, snapshot); err == nil {
			a.lastReport, a.lastAt, a.lastSession, a.reported = comparable, time.Now(), session, true
		}
	}
}

func (a *Updater) Run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	cleanup := time.NewTicker(time.Minute)
	defer cleanup.Stop()
	// Run starts only after the node has connected and passed startup checks.
	a.cleanup(ctx)
	if err := a.checkSelection(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("startup update check; awaiting gateway offer", "error", err)
	}
	a.report(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !a.lease.IsZero() && time.Now().After(a.lease) {
				a.resume()
			}
			a.retryRejectedDeadline(time.Now())
		case <-cleanup.C:
			a.cleanup(ctx)
		case command := <-a.commands:
			a.process(ctx, command)
		}
		a.report(ctx)
	}
}

// A starting node checks the current selection instead of depending on an old
// rollout's participant list. Staging is safe during work; only a later gateway
// commit with an idle reservation may replace the running node.
func (a *Updater) checkSelection(ctx context.Context) error {
	if a.options.Gateway == "" {
		return nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(a.options.Gateway, "/")+"/v1/updates", nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+a.options.Token)
	response, err := a.options.Route.Client(5*time.Second, false).Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	// Older gateways still offer updates over the authenticated connection.
	if response.StatusCode == http.StatusNotFound {
		return nil
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("gateway update selection: %s", response.Status)
	}
	var selection Selection
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&selection); err != nil {
		return err
	}
	if selection.ID == "" {
		return nil
	}
	if err := selection.Manifest.Validate(); err != nil {
		return err
	}
	if selection.ID != selection.Manifest.ID() {
		return errors.New("gateway update selection ID does not match manifest")
	}
	asset, ok := selection.Manifest.Asset(a.options.Software.OS, a.options.Software.Arch)
	if !ok {
		return errors.New("gateway update selection lacks node platform")
	}
	a.process(ctx, queuedCommand{"update.offer", Command{ID: selection.ID, Version: selection.Manifest.Version, Asset: asset, ReleaseRepo: selection.ReleaseRepo}})
	return nil
}

func (a *Updater) cleanup(ctx context.Context) {
	if err := a.prune(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("node update binary cleanup", "error", err)
	}
}

func (a *Updater) resume() {
	if a.options.ResumeGateway != nil {
		a.options.ResumeGateway()
	}
	_ = os.Remove(a.marker())
	a.lease = time.Time{}
	a.deadlineRejected = false
	a.options.Resume()
	a.mu.Lock()
	a.status.Paused = false
	a.status.LeaseUntil = time.Time{}
	a.status.ProxyFor, a.status.ParkUntil = "", time.Time{}
	a.target.ProxyFor, a.target.ProxyURL = "", ""
	a.mu.Unlock()
	if IsCurrent(a.options.Software, a.target.Version, a.target.Asset) {
		a.set("applied", nil)
	} else if a.staged != "" {
		a.set("staged", nil)
	} else {
		a.set("idle", nil)
	}
}

// whileReporting keeps status fresh during staging, which can include a long
// wait for another context's download on this machine. It waits for work, which
// must honor ctx, so the command loop never runs two stages at once.
func (a *Updater) whileReporting(ctx context.Context, work func() error) error {
	done := make(chan error, 1)
	go func() { done <- work() }()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ticker.C:
			a.report(ctx)
		}
	}
}

func (a *Updater) process(ctx context.Context, message queuedCommand) {
	command := message.command
	switch message.kind {
	case "update.offer":
		if a.target.ID == command.ID && (a.Snapshot().State != "error" || time.Now().Before(a.nextAttempt)) {
			return
		}
		m := Manifest{Version: command.Version, Assets: []Asset{command.Asset}}
		if err := m.Validate(); err != nil {
			return
		}
		if command.Asset.OS != a.options.Software.OS || command.Asset.Arch != a.options.Software.Arch {
			return
		}
		// Cleanup verifies the running binary. Duplicate offers and retries still
		// in backoff must not repeat that work on every gateway rollout tick.
		defer a.cleanup(ctx)
		a.resume()
		a.target, a.staged = command, ""
		a.mu.Lock()
		a.status.StagedSoftware = buildinfo.Info{}
		a.mu.Unlock()
		if IsCurrent(a.options.Software, command.Version, command.Asset) {
			a.set("applied", nil)
			return
		}
		if a.failedBefore(command) {
			return
		}
		a.set("checking-cache", nil)
		a.report(ctx)
		path := a.stagePath(command.Asset)
		var stagedInfo buildinfo.Info
		source := "local"
		err := a.whileReporting(ctx, func() error {
			err := downloadCached(ctx, a.options.CacheDir, path, command.Asset, func() error {
				// Only the profile fetching bytes should report a download.
				source = "network"
				a.set("downloading", nil)
				a.report(ctx)
				return DownloadPreferred(ctx, a.options.Route, command.ReleaseRepo, command.Version, a.options.Gateway+"/v1/updates/blobs/"+command.Asset.SHA256, a.options.Token, path, command.Asset)
			})
			if err != nil {
				return err
			}
			stagedInfo, err = ValidatedExecutable(ctx, path, command.Version, command.Asset)
			return err
		})
		if err != nil {
			a.nextAttempt = time.Now().Add(30 * time.Second)
			a.set("error", err)
			return
		}
		a.staged = path
		a.mu.Lock()
		a.status.StagedSoftware = stagedInfo
		a.mu.Unlock()
		a.set("staged", nil)
		slog.Info("node update staged", "version", command.Version, "sha256", command.Asset.SHA256, "source", source)
	case "update.prepare", "update.proxy-prepare":
		if command.ID != a.target.ID || (a.staged == "" && !IsCurrent(a.options.Software, a.target.Version, a.target.Asset)) {
			return
		}
		if message.kind == "update.proxy-prepare" {
			if !a.validProxy(command) || a.Snapshot().Paused && a.target.ProxyFor != command.ProxyFor {
				return
			}
		} else if a.target.ProxyFor != "" || command.ProxyFor != "" {
			// A child's hold cannot be converted into a software commit.
			return
		}
		if now := time.Now(); command.LeaseUntil.Before(now) || command.LeaseUntil.After(now.Add(maxReservation)) {
			a.rejectDeadline(command.LeaseUntil, now)
			return
		}
		if !a.options.Pause() {
			a.set("busy", nil)
			return
		}
		a.deadlineRejected = false
		a.lease = command.LeaseUntil
		a.target.LeaseUntil = command.LeaseUntil
		a.target.ProxyFor, a.target.ProxyURL = command.ProxyFor, command.ProxyURL
		if err := store.Write(a.marker(), a.target); err != nil {
			a.resume()
			a.set("error", err)
			return
		}
		a.mu.Lock()
		a.status.Paused = true
		a.status.LeaseUntil = a.lease
		a.status.ProxyFor = a.target.ProxyFor
		a.mu.Unlock()
		if IsCurrent(a.options.Software, a.target.Version, a.target.Asset) {
			a.set("applied", nil)
		} else {
			a.set("ready", nil)
		}
	case "update.proxy-park":
		now := time.Now()
		s := a.Snapshot()
		if command.ID != a.target.ID || !a.validProxy(command) || s.ProxyFor != command.ProxyFor || !s.Paused ||
			!now.Before(a.lease) || !now.Before(command.ParkUntil) || command.ParkUntil.After(now.Add(30*time.Second)) ||
			command.ParkUntil.After(a.lease) || now.Before(s.ParkUntil) || !a.options.Pause() {
			return
		}
		// Acknowledgement precedes disconnection. It proves the reservation,
		// not an idle socket: the proxy still checks its actual live tunnels.
		a.mu.Lock()
		a.status.ParkUntil = command.ParkUntil
		a.mu.Unlock()
		if err := a.options.Report(ctx, a.Snapshot()); err != nil || !a.options.ParkGateway(command.ParkUntil) {
			a.mu.Lock()
			a.status.ParkUntil = time.Time{}
			a.mu.Unlock()
		}
	case "update.resume":
		if command.ID == a.target.ID {
			a.resume()
		}
	case "update.commit":
		if command.ID != a.target.ID || a.target.ProxyFor != "" {
			return
		}
		if IsCurrent(a.options.Software, a.target.Version, a.target.Asset) {
			a.set("applied", nil)
			return
		}
		if a.lease.IsZero() || time.Now().After(a.lease) || !a.options.Pause() {
			a.set("busy", nil)
			return
		}
		if a.options.Apply == nil {
			a.resume()
			a.set("error", errors.New("managed updates unavailable"))
			return
		}
		if err := Verify(a.staged, a.target.Asset); err != nil {
			a.resume()
			a.set("error", err)
			return
		}
		a.set("restarting", nil)
		a.report(ctx)
		if err := a.options.Apply(a.staged); err != nil {
			a.resume()
			a.set("error", err)
		}
	}
}

// maxReservation is the longest gateway reservation a node accepts. Gateways
// request two minutes, so a later deadline means that the clocks disagree.
const maxReservation = 5 * time.Minute

// rejectDeadline reports a reservation that this machine's clock places outside
// the accepted window. Ignoring it silently would leave the node looking staged
// and idle while it can never update.
func (a *Updater) rejectDeadline(deadline, now time.Time) {
	state := a.Snapshot()
	// A delayed duplicate must not end a newer reservation or a restart.
	if state.State == "restarting" || deadline.Before(now) && now.Before(a.lease) {
		return
	}
	if state.Paused {
		a.resume()
	}
	a.deadlineRejected = true
	a.nextAttempt = now.Add(30 * time.Second)
	err := deadlineError(deadline, now)
	a.set("error", err)
	slog.Warn("update reservation", "error", err)
}

// retryRejectedDeadline restores the state from before a rejection, so that the
// gateway asks again and a corrected clock needs no other action.
func (a *Updater) retryRejectedDeadline(now time.Time) {
	if a.deadlineRejected && !now.Before(a.nextAttempt) {
		a.resume()
	}
}

func deadlineError(deadline, now time.Time) error {
	direction, offset := "ahead of", deadline.Sub(now)
	if offset < 0 {
		direction, offset = "behind", -offset
	}
	return fmt.Errorf("update reservation rejected: gateway deadline %s is %s %s this machine's clock (%s); check system time synchronization",
		deadline.UTC().Format(time.RFC3339), offset.Round(time.Second), direction, now.UTC().Format(time.RFC3339))
}

func (a *Updater) validProxy(command Command) bool {
	return a.status.ProxyDrain && command.ProxyFor == a.options.ProxyWorker && command.ProxyURL == a.options.ProxyURL
}
