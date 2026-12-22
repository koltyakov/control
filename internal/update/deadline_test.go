package update

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/workgate"
)

func deadlineFixture(t *testing.T) (*Updater, *workgate.Gate, Command) {
	t.Helper()
	gate := workgate.New()
	a, err := NewUpdater(UpdaterOptions{
		Dir: t.TempDir(), Software: buildinfo.Info{Version: "v1", OS: "linux", Arch: "amd64", SHA256: strings.Repeat("a", 64)},
		Busy: func() bool { n, _ := gate.State(); return n > 0 }, Pause: gate.PauseIfIdle, Resume: gate.Resume,
		Report: func(context.Context, Status) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	command := Command{ID: strings.Repeat("c", 64), Version: "v2", Asset: Asset{OS: "linux", Arch: "amd64", File: AssetName("linux", "amd64"), Size: 1, SHA256: strings.Repeat("b", 64)}}
	a.target, a.staged = command, "staged"
	a.set("staged", nil)
	return a, gate, command
}

func TestSkewedReservationDeadlineIsReported(t *testing.T) {
	for _, test := range []struct {
		name, want string
		offset     time.Duration
	}{
		{"slow clock", "44h30m0s ahead of this machine's clock", 44*time.Hour + 30*time.Minute},
		{"fast clock", "1h0m0s behind this machine's clock", -time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, gate, command := deadlineFixture(t)
			// The margin absorbs the time between here and the check.
			command.LeaseUntil = time.Now().Add(test.offset + 400*time.Millisecond)
			if test.offset < 0 {
				command.LeaseUntil = time.Now().Add(test.offset)
			}
			a.process(t.Context(), queuedCommand{"update.prepare", command})
			s := a.Snapshot()
			if s.State != "error" || s.ID != command.ID || s.Paused ||
				!strings.Contains(s.Error, test.want) || !strings.Contains(s.Error, "time synchronization") {
				t.Fatalf("rejection was not reported: %+v", s)
			}
			if _, paused := gate.State(); paused {
				t.Fatal("rejected deadline reserved the node")
			}

			// The error stays visible, then clears itself so the gateway retries.
			a.retryRejectedDeadline(time.Now())
			if a.Snapshot().State != "error" {
				t.Fatal("error cleared at once")
			}
			a.retryRejectedDeadline(a.nextAttempt)
			if s := a.Snapshot(); s.State != "staged" || s.Error != "" {
				t.Fatalf("a corrected clock could not recover: %+v", s)
			}
			command.LeaseUntil = time.Now().Add(2 * time.Minute)
			a.process(t.Context(), queuedCommand{"update.prepare", command})
			if s := a.Snapshot(); s.State != "ready" || !s.Paused || s.Error != "" {
				t.Fatalf("valid deadline refused after recovery: %+v", s)
			}
		})
	}
}

func TestSkewedDeadlineAndExistingReservation(t *testing.T) {
	a, gate, command := deadlineFixture(t)
	reserve := func() {
		t.Helper()
		command.LeaseUntil = time.Now().Add(time.Minute)
		a.process(t.Context(), queuedCommand{"update.prepare", command})
		if !a.Snapshot().Paused {
			t.Fatal("not reserved")
		}
	}
	reserve()
	// A late duplicate says nothing about the clock.
	stale := command
	stale.LeaseUntil = time.Now().Add(-time.Minute)
	a.process(t.Context(), queuedCommand{"update.prepare", stale})
	if s := a.Snapshot(); s.State != "ready" || !s.Paused {
		t.Fatalf("delayed duplicate ended a live reservation: %+v", s)
	}
	// A clock set back during a reservation would otherwise extend it by hours.
	skewed := command
	skewed.LeaseUntil = time.Now().Add(time.Hour)
	a.process(t.Context(), queuedCommand{"update.prepare", skewed})
	if _, paused := gate.State(); paused || a.Snapshot().State != "error" {
		t.Fatalf("skewed renewal kept the node reserved: %+v", a.Snapshot())
	}
	// Accepting a deadline within the retry delay must not be undone by it.
	reserve()
	a.retryRejectedDeadline(time.Now().Add(time.Hour))
	if !a.Snapshot().Paused {
		t.Fatal("retry released an accepted reservation")
	}
}
