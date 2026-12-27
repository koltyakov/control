package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
)

func TestDashboardSupersedesPendingObservations(t *testing.T) {
	for _, refresh := range []bool{true, false} {
		t.Run(map[bool]string{true: "explicit refresh", false: "scope change"}[refresh], func(t *testing.T) {
			c := (Client{}).WithLifetime(t.Context())
			defer func() { _ = c.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p := c.pool
			started := make(chan struct{}, poolObservationLimit)
			stopped := make(chan struct{}, poolObservationLimit)
			release := make(chan struct{})
			defer close(release)
			var stale atomic.Int32
			p.mu.Lock()
			p.scopeLocked(c, "first")
			for i := range poolObservationLimit {
				p.readLocked(c, fmt.Sprint(i), func(ctx context.Context) ([]byte, bool, error) {
					started <- struct{}{}
					<-ctx.Done()
					stopped <- struct{}{}
					<-release // Still occupies its slot during cleanup.
					return nil, false, ctx.Err()
				})
			}
			var queued, overflow func(context.Context) ([]byte, error)
			for i := range poolObservationQueue + 1 {
				queued, overflow = overflow, p.readLocked(c, fmt.Sprintf("queued-%d", i), func(context.Context) ([]byte, bool, error) {
					stale.Add(1)
					return nil, true, nil
				})
			}
			p.mu.Unlock()
			for range poolObservationLimit {
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("observations did not start")
				}
			}
			if _, err := overflow(ctx); !errors.Is(err, errObservationQueueFull) {
				t.Fatalf("expected a bounded queue, got %v", err)
			}
			key := "second"
			if refresh {
				p.expire()
				key = "first"
			}
			p.mu.Lock()
			p.scopeLocked(c, key)
			fresh := p.readLocked(c, "new", func(context.Context) ([]byte, bool, error) {
				return []byte("new"), true, nil
			})
			running, waiting := p.normal.running, len(p.normal.waiting)
			p.mu.Unlock()
			if running != poolObservationLimit || waiting != 1 {
				t.Fatalf("after invalidation: running=%d waiting=%d", running, waiting)
			}
			if _, err := queued(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("superseded waiter: %v", err)
			}
			for range poolObservationLimit {
				select {
				case <-stopped:
				case <-ctx.Done():
					t.Fatal("in-flight observations were not canceled")
				}
			}
			release <- struct{}{}
			if data, err := fresh(ctx); err != nil || string(data) != "new" || stale.Load() != 0 {
				t.Fatalf("fresh reading %q, %v; stale calls %d", data, err, stale.Load())
			}
		})
	}
}

// Machines that stop answering keep neither the dashboard waiting, however many
// they are, nor the readings of other machines from being refreshed and reused.
func TestDashboardHungMachineDelaysNoOther(t *testing.T) {
	t.Parallel()
	f := newScriptedFleet(t)
	var hung atomic.Bool
	release := make(chan struct{})
	defer close(release)
	answer := func(hangs bool) func(model.Request) model.Response {
		var count atomic.Int32
		return func(request model.Request) model.Response {
			if request.Method != "activities.list" {
				return model.Response{Error: "unexpected method"}
			}
			if hangs && hung.Load() {
				<-release
			}
			return model.Response{Result: model.JSON(model.NodeActivitySnapshot{Status: "ready", ObservedAt: time.Now(), ActiveCount: int(count.Add(1))})}
		}
	}
	for _, name := range []string{"a-stuck", "b-stuck", "c-stuck", "stuck"} {
		f.start(t, name, nil, buildinfo.Info{Version: "v1"}, answer(true))
	}
	healthy := f.start(t, "healthy", nil, buildinfo.Info{Version: "v1"}, answer(false))
	poll := func() (map[string]model.NodeActivitySnapshot, time.Duration) {
		t.Helper()
		started := time.Now()
		pool, err := f.c.Dashboard(t.Context(), f.admin, model.PoolActivityQuery{Recent: 5})
		if err != nil {
			t.Fatal(err)
		}
		byName := map[string]model.NodeActivitySnapshot{}
		for _, n := range pool.Nodes {
			byName[n.Name] = n
		}
		return byName, time.Since(started)
	}
	first, _ := poll()
	if first["healthy"].Status != "ready" || first["stuck"].Status != "ready" {
		t.Fatalf("%+v", first)
	}

	hung.Store(true)
	expireReadings(f.c)
	healthy.received()
	second, took := poll()
	if took > 3*time.Second {
		t.Error("the poll waited for the hung machine:", took)
	}
	if n := second["healthy"]; n.Status != "ready" || n.ActiveCount != 2 {
		t.Errorf("the other machine was not read again: %+v", n)
	}
	if n := second["stuck"]; n.Status != "ready" || n.ActiveCount != 1 {
		t.Errorf("the reading of the slow machine was lost: %+v", n)
	}
	// The next poll finds the new reading of the healthy machine in the cache.
	if third, took := poll(); took > time.Second || third["healthy"].ActiveCount != 2 {
		t.Errorf("the reading was not reused after %s: %+v", took, third["healthy"])
	}
	if got := healthy.received(); !slices.Equal(got, []string{"activities.list"}) {
		t.Error("the healthy machine was asked", got)
	}

	// Once the deadline of its request passes, the machine is unavailable, and
	// asking it again takes no time from the polls.
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		nodes, took := poll()
		if took > 3*time.Second {
			t.Fatal("a poll waited for the hung machine:", took)
		}
		if nodes["healthy"].Status != "ready" {
			t.Fatalf("%+v", nodes["healthy"])
		}
		if n := nodes["stuck"]; n.Status == "unavailable" && n.Error != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%+v", nodes["stuck"])
		}
	}
	if _, took := poll(); took > time.Second {
		t.Fatal("a poll waited for an unavailable machine:", took)
	}
	// It is back within the time that a reading is reused.
	hung.Store(false)
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if nodes, _ := poll(); nodes["stuck"].Status == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the machine did not come back")
		}
	}
}

// expireReadings makes the readings in the cache too old to be reused.
func expireReadings(c Client) {
	c.pool.mu.Lock()
	defer c.pool.mu.Unlock()
	for _, r := range c.pool.readings {
		r.at = time.Now().Add(-poolActivityTTL)
	}
}

// A local API answers for all machines at once, so a hung one delays that
// answer. Polls show the previous one meanwhile, until it is too old.
func TestSlowLocalAPIKeepsPreviousReading(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count := calls.Add(1)
		if count == 2 {
			<-release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": model.PoolActivitySnapshot{Nodes: []model.NodeActivitySnapshot{{ActiveCount: int(count)}}}})
	}))
	defer s.Close()
	c := (Client{URL: s.URL}).WithLifetime(t.Context())
	defer func() { _ = c.Close() }()
	read := func(ctx context.Context) (int, error) {
		pool, err := c.observedActivities(ctx, model.PoolActivityQuery{}, "")
		if err != nil {
			return 0, err
		}
		return pool.Nodes[0].ActiveCount, nil
	}
	for range 3 {
		if got, err := read(t.Context()); err != nil || got != 1 || calls.Load() > 2 {
			t.Fatal(got, err, calls.Load())
		}
		expireReadings(c)
	}
	c.pool.mu.Lock()
	c.pool.readings[""].at = time.Now().Add(-poolActivityMaxAge)
	c.pool.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 2*poolActivityPatience)
	defer cancel()
	if got, err := read(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("an old reading passed for a recent one", got, err)
	}
	close(release)
	if got, err := read(t.Context()); err != nil || got != 2 {
		t.Fatal(got, err)
	}
}

// More hung machines than are observed at a time do not hide a healthy one.
func TestDashboardReadsBehindManyHungMachines(t *testing.T) {
	t.Parallel()
	f := newScriptedFleet(t)
	release := make(chan struct{})
	defer close(release)
	for i := range 2*poolObservationLimit + 1 {
		f.start(t, fmt.Sprintf("a-stuck-%02d", i), nil, buildinfo.Info{Version: "v1"}, func(model.Request) model.Response {
			<-release
			return model.Response{Error: "released"}
		})
	}
	f.start(t, "healthy", nil, buildinfo.Info{Version: "v1"}, func(model.Request) model.Response {
		return model.Response{Result: model.JSON(model.NodeActivitySnapshot{Status: "ready", ObservedAt: time.Now()})}
	})
	poll := func() (observed time.Time, silent int) {
		pool, err := f.c.Dashboard(t.Context(), f.admin, model.PoolActivityQuery{Recent: 5})
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range pool.Nodes {
			switch {
			case n.Name == "healthy" && n.Status == "ready":
				observed = n.ObservedAt
			case n.Online && n.Status == "unavailable":
				silent++
			}
		}
		return observed, silent
	}
	for deadline := time.Now().Add(40 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if observed, silent := poll(); !observed.IsZero() && silent == 2*poolObservationLimit+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the machines did not get this far")
		}
	}
	// From now on the hung ones wait among themselves.
	for end := time.Now().Add(14 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		observed, _ := poll()
		if age := time.Since(observed); age > 2*poolActivityTTL {
			t.Fatal("the healthy machine was last read before", age)
		}
	}
}
