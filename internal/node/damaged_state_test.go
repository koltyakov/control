package node

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// damage replaces the content of a state file and returns the content.
func damage(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func keptAside(t *testing.T, path, content string) {
	t.Helper()
	if kept, err := os.ReadFile(path + ".corrupt"); err != nil || string(kept) != content {
		t.Fatalf("damaged %s was not kept: %q, %v", filepath.Base(path), kept, err)
	}
}

func TestDamagedTaskRecordKeepsItsIDReserved(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"empty": "", "zeroed": strings.Repeat("\x00", 64), "cut": `{"id":"lost","state":"succ`, "no ID": `{}`, "wrong type": `{"id":"lost","state":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{Name: "local", Gateway: "http://127.0.0.1:1", Token: testToken, DataDir: t.TempDir(), WorkDir: t.TempDir()}
			n := openLocalNode(t, cfg)
			spec := model.TaskSpec{ID: "kept", Capability: "exec.run", Args: model.JSON(tailProcess(t, "none"))}
			if _, err := n.startTaskContext(t.Context(), "owner", spec); err != nil {
				t.Fatal(err)
			}
			if _, err := n.waitTask(t.Context(), "owner", "kept", 30*time.Second); err != nil {
				t.Fatal(err)
			}
			path := n.taskPath("lost")
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			damage(t, path, content)
			// The second start finds only the file that the first one moved.
			for range 2 {
				n = openLocalNode(t, cfg)
				keptAside(t, path, content)
				if task, err := n.ownedTask("owner", "kept"); err != nil || task.State != "succeeded" {
					t.Fatal("an intact task was lost", task.State, err)
				}
				for _, id := range []string{"lost", "LOST"} {
					spec.ID = id
					if _, err := n.startTaskContext(t.Context(), "owner", spec); err == nil {
						t.Fatalf("task %s ran although its record is damaged", id)
					}
					if status, message, _ := n.checkTaskID(id, "owner", ""); status != model.TaskCheckFail {
						t.Fatal("the check does not report the reserved ID", status, message)
					}
				}
				if _, err := n.taskMethod(t.Context(), "owner", "tasks.get", model.JSON(map[string]string{"id": "lost"})); err == nil || !strings.Contains(err.Error(), "damaged") {
					t.Fatal("the read does not name the damage", err)
				}
				if err := n.Close(); err != nil {
					t.Fatal(err)
				}
			}
			// Removing the file releases the ID.
			if err := os.Remove(path + ".corrupt"); err != nil {
				t.Fatal(err)
			}
			n = openLocalNode(t, cfg)
			spec.ID = "lost"
			if _, err := n.startTaskContext(t.Context(), "owner", spec); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDamagedLeaseKeepsTheNodeReserved(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{"empty": "", "cut": `{"id":"abc","ow`, "incomplete": `{"id":"abc"}`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{Name: "local", Gateway: "http://127.0.0.1:1", Token: testToken, DataDir: t.TempDir(), WorkDir: t.TempDir()}
			path := filepath.Join(cfg.DataDir, "lease.json")
			damage(t, path, content)
			written := time.Now().Add(-time.Hour)
			if err := os.Chtimes(path, written, written); err != nil {
				t.Fatal(err)
			}
			var lease model.Lease
			for range 2 {
				n := openLocalNode(t, cfg)
				keptAside(t, path, content)
				if n.lease == nil || n.lease.Expires.Sub(written.Add(24*time.Hour)).Abs() > 2*time.Second {
					t.Fatal("the node is not leased until the lost lease must have expired", n.lease)
				}
				if lease.ID != "" && *n.lease != lease {
					t.Fatal("the replacement changed on restart", *n.lease, lease)
				}
				lease = *n.lease
				spec := model.TaskSpec{ID: "intruder", Capability: "exec.run", Args: model.JSON(tailProcess(t, "none"))}
				if _, err := n.startTaskContext(t.Context(), "owner", spec); err == nil {
					t.Fatal("a task started although a lease may be held")
				}
				if _, err := n.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": lease.ID})); err == nil {
					t.Fatal("another caller released the replacement")
				}
				if err := n.Close(); err != nil {
					t.Fatal(err)
				}
			}
			n := openLocalNode(t, cfg)
			if _, err := n.leaseMethod(n.Identity.ID, "leases.release", model.JSON(map[string]string{"id": lease.ID})); err != nil {
				t.Fatal(err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			if n = openLocalNode(t, cfg); n.lease != nil {
				t.Fatal("released replacement came back", n.lease)
			}
		})
	}
	t.Run("old", func(t *testing.T) {
		cfg := Config{Name: "local", Gateway: "http://127.0.0.1:1", Token: testToken, DataDir: t.TempDir(), WorkDir: t.TempDir()}
		path := filepath.Join(cfg.DataDir, "lease.json")
		damage(t, path, "")
		written := time.Now().Add(-25 * time.Hour)
		if err := os.Chtimes(path, written, written); err != nil {
			t.Fatal(err)
		}
		if n := openLocalNode(t, cfg); n.lease != nil {
			t.Fatal("a lease that must have expired still reserves the node", n.lease)
		}
	})
}

func TestDamagedMachineStateWaitsForTheGateway(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{false, true} {
		g, err := gateway.New(t.TempDir(), testToken)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = g.Close() })
		handler := g.Handler()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if legacy && r.URL.Path == "/v1/node/state" {
				http.NotFound(w, r)
				return
			}
			handler.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		cfg := Config{Name: "damaged-state", Gateway: server.URL, Token: testToken, DataDir: t.TempDir(), WorkDir: t.TempDir(), MetricsIntervalSeconds: -1}
		path := filepath.Join(cfg.DataDir, "machine-state.json")
		damage(t, path, `{"revi`)
		// Disabled survives a restart before the gateway has answered.
		for range 2 {
			n, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			keptAside(t, path, `{"revi`)
			if !n.currentMachineState().Disabled {
				t.Fatal("a node with an unknown policy accepts work")
			}
			if _, err := n.work.Enter(t.Context()); err == nil {
				t.Fatal("work was admitted")
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
		}
		n, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Close() })
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		n.ctx, n.cancel = context.WithCancel(ctx)
		if err := n.Peer.Start(n.ctx); err != nil {
			t.Fatal(err)
		}
		if err := n.syncMachineState(ctx); err != nil {
			t.Fatal(err)
		}
		if n.currentMachineState().Disabled {
			t.Fatal("the gateway's answer did not enable the machine; legacy gateway:", legacy)
		}
		var saved model.MachineState
		if err := store.Read(path, &saved); err != nil || saved.Disabled {
			t.Fatal("the restored state was not saved", saved, err)
		}
	}
}
