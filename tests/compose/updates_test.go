//go:build compose

package compose_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/update"
)

func TestManagedUpdateIndependentlyRestartsIdleNodesAndDrainsGateway(t *testing.T) {
	ctx, c := environment(t)
	before := nodes(t, ctx, c)
	started := map[string]managedProcess{}
	for _, name := range composeNodes {
		started[name] = probeManagedProcess(t, ctx, c, name)
	}
	dir := t.TempDir()
	version := "compose-update-" + time.Now().UTC().Format("150405")
	cmd := exec.CommandContext(ctx, "go", "run", "./cmd/control-bundle", "--out", dir, "--version", version, "--repository", "compose/fixture", "--platforms", runtime.GOOS+"/"+runtime.GOARCH)
	cmd.Dir = "/workspace"
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build update: %v\n%s", err, output)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Dependency installation is an approved GUI setup step, not release work.
	// The network-isolated builder must emit only its binary and metadata.
	if len(entries) != 3 {
		t.Fatalf("bundle includes unexpected dependency assets: %v", entries)
	}
	admin := client.Admin{URL: os.Getenv("CONTROL_GATEWAY"), Key: os.Getenv("CONTROL_SUPERUSER_KEY")}
	var keys struct {
		Token string `json:"token"`
	}
	if err := admin.JSON(ctx, "POST", "/v1/admin/keys", map[string]string{"name": "compose-common"}, &keys); err != nil {
		t.Fatal(err)
	}
	common := client.Admin{URL: admin.URL, Key: keys.Token}
	if _, err := common.Push(ctx, dir); err == nil {
		t.Fatal("common key published executable update")
	}
	cmd = exec.CommandContext(ctx, "control", "--token", keys.Token, "help")
	if output, err := cmd.CombinedOutput(); err != nil || strings.Contains(string(output), "update push") {
		t.Fatalf("common help exposed administration: %v %s", err, output)
	}
	// Use an explicit lease to make the no-work reservation deterministic, then
	// leave a real accepted task running while the rollout stages its binaries.
	var lease model.Lease
	call(t, ctx, c, "worker", "leases.acquire", map[string]any{"ttlSeconds": 300}, &lease)
	// A reverse listener holds an interactive stream even without connected
	// sockets. In relay mode this must block only the gateway and this worker.
	listener, err := c.StartForward(ctx, client.ForwardSpec{Node: "worker", Address: "127.0.0.1:1", Listen: "127.0.0.1:0", Reverse: true})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var task model.Task
	call(t, ctx, c, "worker", "tasks.start", model.TaskSpec{ID: "update-held-task", Capability: "exec.run", LeaseID: lease.ID, Args: model.JSON(map[string]any{"command": "sleep", "args": []string{"300"}})}, &task)
	defer func() {
		_ = c.Call(context.Background(), "worker", "tasks.cancel", map[string]string{"id": task.ID}, nil)
	}()
	deployment, err := admin.Push(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	type rollout struct {
		Deployment *update.Deployment       `json:"deployment"`
		Gateway    buildinfo.Info           `json:"gateway"`
		Nodes      map[string]update.Status `json:"nodes"`
	}
	var status rollout
	waitUpdate(t, ctx, func() bool {
		if admin.JSON(ctx, "GET", "/v1/admin/updates", nil, &status) != nil || status.Deployment == nil {
			return false
		}
		if status.Deployment.ID != deployment.ID {
			return false
		}
		for name, node := range before {
			s, ok := status.Nodes[node.ID]
			if !ok {
				return false
			}
			if name == "worker" {
				if s.Software.Version == version {
					t.Fatal("busy worker was interrupted")
				}
			} else if s.Software.Version != version || s.Paused {
				return false
			}
		}
		return true
	})
	if os.Getenv("CONTROL_EXPECT_TRANSPORT") == "relay" && status.Gateway.Version == version {
		t.Fatal("gateway interrupted an open relayed reverse listener")
	}
	listener.Close()
	// Local accepted work and the lease still run. With the relay drained they
	// must no longer veto the gateway restart.
	waitUpdate(t, ctx, func() bool {
		return admin.JSON(ctx, "GET", "/v1/admin/updates", nil, &status) == nil && status.Gateway.Version == version
	})
	if status.Nodes[before["worker"].ID].Software.Version == version {
		t.Fatal("gateway restart also restarted busy worker")
	}
	// A running task survives independently of the gateway connection. Wait
	// for fresh directory presence before sending a mutation, never replay it
	// after an offline response or an uncertain delivery.
	waitUpdate(t, ctx, func() bool {
		var directory []model.Node
		if common.JSON(ctx, "GET", "/v1/nodes", nil, &directory) != nil {
			return false
		}
		for _, node := range directory {
			if node.ID == before["worker"].ID {
				return node.Online
			}
		}
		return false
	})
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c = newTestClient(ctx)
	t.Cleanup(func() { _ = c.Close() })
	call(t, ctx, c, "worker", "tasks.cancel", map[string]string{"id": task.ID}, nil)
	finished, err := c.Wait(ctx, "worker", task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.State != "cancelled" {
		t.Fatalf("task interrupted by update: %s", finished.State)
	}
	call(t, ctx, c, "worker", "leases.release", map[string]string{"id": lease.ID}, nil)
	waitUpdate(t, ctx, func() bool {
		if admin.JSON(ctx, "GET", "/v1/admin/updates", nil, &status) != nil || status.Deployment == nil {
			return false
		}
		if status.Deployment.Phase != "complete" || status.Gateway.Version != version {
			return false
		}
		for _, n := range before {
			s, ok := status.Nodes[n.ID]
			if !ok || s.Software.Version != version || s.Paused {
				return false
			}
		}
		return true
	})
	for name, n := range nodes(t, ctx, c) {
		if n.ID != before[name].ID || n.Software.Version != version {
			t.Fatalf("identity/version after rollout: %+v", n)
		}
	}
	// Rollout completion describes the fleet, not this client's old TLS/yamux
	// sessions or gateway re-registration. Resume as a new CLI invocation using
	// the same saved owner instead of sending work over a possibly stale stream.
	previousSession, err := c.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	resumed := newTestClient(ctx)
	t.Cleanup(func() { _ = resumed.Close() })
	resumedSession, err := resumed.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if resumedSession.OwnerID != previousSession.OwnerID || resumedSession.TransportID == previousSession.TransportID {
		t.Fatal("post-rollout client did not retain its owner with a fresh transport", previousSession, resumedSession)
	}
	// Send execution only once. An uncertain side effect must never be retried.
	call(t, ctx, resumed, "worker", "exec.run", map[string]any{"command": "true"}, nil)
	// Keys and task records must survive the gateway/node process replacements.
	if err = common.JSON(ctx, "GET", "/v1/nodes", nil, nil); err != nil {
		t.Fatal("issued key lost across update", err)
	}
	call(t, ctx, resumed, "worker", "tasks.get", map[string]string{"id": task.ID}, &finished)
	if finished.State != "cancelled" {
		t.Fatal("task record changed across update")
	}
	b, err := os.ReadFile(filepath.Join(dir, "control-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest update.Manifest
	if err = json.Unmarshal(b, &manifest); err != nil {
		t.Fatal(err)
	}
	if status.Gateway.SHA256 != manifest.Assets[0].SHA256 {
		t.Fatal("gateway binary hash mismatch")
	}
	if built, err := time.Parse(time.RFC3339Nano, status.Gateway.BuildTime); err != nil || !built.Equal(manifest.CreatedAt) {
		t.Fatalf("gateway build timestamp does not match bundle: %q, %v", status.Gateway.BuildTime, err)
	}
	if status.Gateway.ReleaseRepo != "compose/fixture" {
		t.Fatalf("embedded repository missing: %q", status.Gateway.ReleaseRepo)
	}
	// Each updated node replaced its image in place: the same PID now runs the
	// stable launch copy, while the selection still names the release asset.
	for _, name := range composeNodes {
		p := probeManagedProcess(t, ctx, resumed, name)
		assertStableManagedProcess(t, name, p, version)
		if p.PID != started[name].PID {
			t.Fatalf("%s update changed PID %d to %d; the handoff must exec in place", name, started[name].PID, p.PID)
		}
	}
	t.Log("idle nodes updated independently; active relay protected gateway restart; busy worker stayed pending; fresh client recovered task state; updated nodes run /state/runtime/control in their original processes")
}

// tests/compose/test.sh runs this after stopping and starting the containers
// that TestManagedUpdateIndependentlyRestartsIdleNodesAndDrainsGateway updated.
// Each restart enters through /usr/local/bin/control, as a service manager
// would, and must settle on the stable launch copy without another handoff.
func TestManagedUpdateRestartKeepsStableExecutable(t *testing.T) {
	if os.Getenv("CONTROL_TEST_RESTART") != "1" {
		t.Skip("tests/compose/test.sh runs this after restarting updated containers")
	}
	ctx, c := environment(t)
	admin := client.Admin{URL: os.Getenv("CONTROL_GATEWAY"), Key: os.Getenv("CONTROL_SUPERUSER_KEY")}
	var status struct {
		Deployment *update.Deployment `json:"deployment"`
		Gateway    buildinfo.Info     `json:"gateway"`
	}
	// The restarted gateway may still be opening its listener.
	waitUpdate(t, ctx, func() bool { return admin.JSON(ctx, "GET", "/v1/admin/updates", nil, &status) == nil })
	if status.Deployment == nil {
		t.Skip("no managed update was deployed before the restart")
	}
	version := status.Deployment.Manifest.Version
	if status.Gateway.Version != version {
		t.Fatalf("restarted gateway runs %q, want %q", status.Gateway.Version, version)
	}
	// A service caught in a relocation loop never opens its listener or
	// registers, so serving the selected version proves that startup settled.
	waitUpdate(t, ctx, func() bool {
		var pool []model.Node
		if c.Call(ctx, "", "nodes.list", map[string]any{}, &pool) != nil {
			return false
		}
		ready := 0
		for _, n := range pool {
			for _, name := range composeNodes {
				if n.Name == name && n.Online && n.Software.Version == version {
					ready++
				}
			}
		}
		return ready == len(composeNodes)
	})
	for _, name := range composeNodes {
		assertStableManagedProcess(t, name, probeManagedProcess(t, ctx, c, name), version)
	}
	t.Log("restarted gateway and nodes entered through the installed CLI and settled on /state/runtime/control")
}

const stableRuntimePath = "/state/runtime/control"

// composeNodes run node.sh with their state volume mounted at /state.
var composeNodes = []string{"source", "worker", "consumer"}

type managedProcess struct {
	PID     int    `json:"pid"`
	Exe     string `json:"exe"`
	Comm    string `json:"comm"`
	Argv0   string `json:"argv0"`
	Request bool   `json:"request"`
	// Selected is the persisted runtime.json selection, or nil before updates.
	Selected *struct {
		Path    string `json:"path"`
		Version string `json:"version"`
	} `json:"selected"`
}

// The node service is the only process whose arguments are "node --config".
// The kernel's exe link and comm name are what process tools display.
const managedProcessProbe = `set -eu
found=0
for d in /proc/[0-9]*; do
	cmdline=$(tr '\0' '\n' < "$d/cmdline" 2>/dev/null) || continue
	set -f
	set -- $cmdline
	set +f
	if [ "${2:-}" = node ] && [ "${3:-}" = --config ]; then
		found=$((found + 1))
		pid=${d#/proc/}
		exe=$(readlink "$d/exe")
		comm=$(cat "$d/comm")
		argv0=$1
	fi
done
if [ "$found" -ne 1 ]; then
	echo "expected one node service process, found $found" >&2
	exit 1
fi
request=false
if [ -e /state/runtime-request.json ]; then request=true; fi
selected=null
if [ -e /state/runtime.json ]; then selected=$(cat /state/runtime.json); fi
printf '{"pid":%s,"exe":"%s","comm":"%s","argv0":"%s","request":%s,"selected":%s}\n' "$pid" "$exe" "$comm" "$argv0" "$request" "$selected"
`

func probeManagedProcess(t *testing.T, ctx context.Context, c client.Client, name string) managedProcess {
	t.Helper()
	var result struct {
		ExitCode int    `json:"exitCode"`
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
	}
	call(t, ctx, c, name, "exec.run", map[string]any{"command": "sh", "args": []string{"-c", managedProcessProbe}}, &result)
	var p managedProcess
	if result.ExitCode != 0 || json.Unmarshal([]byte(result.Stdout), &p) != nil || p.PID <= 1 {
		t.Fatalf("%s process probe failed (exit %d): %s %s", name, result.ExitCode, result.Stdout, result.Stderr)
	}
	return p
}

func assertStableManagedProcess(t *testing.T, name string, p managedProcess, version string) {
	t.Helper()
	if p.Exe != stableRuntimePath || p.Argv0 != stableRuntimePath || p.Comm != "control" {
		t.Fatalf("%s runs exe=%q argv0=%q comm=%q, want %s named control", name, p.Exe, p.Argv0, p.Comm, stableRuntimePath)
	}
	if strings.Contains(p.Exe+p.Comm+p.Argv0, update.AssetName(runtime.GOOS, runtime.GOARCH)) {
		t.Fatalf("%s still exposes the release asset name: %+v", name, p)
	}
	if p.Request {
		t.Fatalf("%s left runtime-request.json after startup", name)
	}
	// Recovery records keep the verified versioned source, not the launch copy.
	if p.Selected == nil || p.Selected.Version != version || filepath.Base(p.Selected.Path) != update.AssetName(runtime.GOOS, runtime.GOARCH) || !strings.HasPrefix(p.Selected.Path, "/state/updates/") {
		t.Fatalf("%s selection does not name the versioned %s source: %+v", name, version, p.Selected)
	}
}

func waitUpdate(t *testing.T, ctx context.Context, condition func() bool) {
	t.Helper()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if condition() {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("update condition timed out", ctx.Err())
		case <-ticker.C:
		}
	}
}
