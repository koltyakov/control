package client

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
	"github.com/koltyakov/control/internal/transport/transporttest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeWakeDirectory answers each read with the next step and repeats the last.
type fakeWakeDirectory struct {
	mu    sync.Mutex
	steps []any
	reads []string
}

func (d *fakeWakeDirectory) step(read string) (model.Node, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads = append(d.reads, read)
	step := d.steps[0]
	if read == "directory" && len(d.steps) > 1 {
		d.steps = d.steps[1:]
	}
	n, ok := step.(model.Node)
	if !ok || !n.Online {
		if read != "directory" && len(d.steps) > 1 {
			d.steps = d.steps[1:]
		}
		if !ok {
			return n, step.(error)
		}
	}
	// Only the directory reports a pending policy.
	n.ControlPending = n.ControlPending && read == "directory"
	return n, nil
}

func (d *fakeWakeDirectory) Lookup(_ context.Context, id string) (model.Node, error) {
	return d.step(id)
}

func (d *fakeWakeDirectory) Nodes(context.Context) ([]model.Node, error) {
	n, err := d.step("directory")
	return []model.Node{{ID: "other", Name: n.Name, Online: true, Disabled: true}, n}, err
}

func TestAwaitOnline(t *testing.T) {
	const interval = time.Millisecond
	offline := model.Node{ID: "target", Name: "sleeper"}
	online := model.Node{ID: "target", Name: "renamed", Online: true}
	disabled, pending := online, online
	disabled.Disabled, pending.ControlPending = true, true
	unreadable := errors.New("gateway unavailable")
	for _, test := range []struct {
		name  string
		steps []any
		limit time.Duration
		want  WakeWait
	}{
		{"comes online under another name", []any{offline, unreadable, offline, online}, time.Minute, WakeWait{Online: true, Ready: true}},
		{"disabled", []any{offline, disabled}, time.Minute, WakeWait{Online: true, Disabled: true}},
		{"confirms its policy", []any{pending, pending, online}, time.Minute, WakeWait{Online: true, Ready: true}},
		{"never confirms its policy", []any{pending}, time.Minute, WakeWait{Online: true, ControlPending: true}},
		{"stays offline", []any{offline}, 30 * time.Millisecond, WakeWait{}},
		{"gone again", []any{pending, offline}, 30 * time.Millisecond, WakeWait{}},
		{"unreadable directory", []any{offline, unreadable}, 30 * time.Millisecond, WakeWait{LastError: unreadable.Error()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := &fakeWakeDirectory{steps: test.steps}
			got, err := awaitOnline(t.Context(), directory, "target", test.limit, interval)
			if err != nil {
				t.Fatal(err)
			}
			got.WaitedSeconds = 0
			if got != test.want {
				t.Fatalf("observed %+v, want %+v", got, test.want)
			}
			for _, read := range directory.reads {
				if read != "target" && read != "directory" {
					t.Fatal("looked up something other than the pinned ID", directory.reads)
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	if got, err := awaitOnline(ctx, &fakeWakeDirectory{steps: []any{offline}}, "target", time.Minute, interval); !errors.Is(err, context.Canceled) || got.Online {
		t.Fatal("cancelled wait", got, err)
	}
}

// Another machine takes the target's name while the target is still offline.
func TestAwaitOnlineFollowsIdentityAcrossRename(t *testing.T) {
	ctx, c, workers, admin := delegationCluster(t, true)
	sleeper := workers[2]
	id := sleeper.Identity.ID
	peer, err := c.backend(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = sleeper.Close(); err != nil {
		t.Fatal(err)
	}
	for {
		nodes, err := peer.Nodes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(nodes, func(n model.Node) bool { return n.ID == id && !n.Online }) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, err := awaitOnline(ctx, peer, id, 50*time.Millisecond, 10*time.Millisecond); err != nil || got.Online || got.LastError != "" {
		t.Fatalf("offline machine: %+v, %v", got, err)
	}
	type outcome struct {
		wait WakeWait
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		wait, err := awaitOnline(ctx, peer, id, 30*time.Second, 10*time.Millisecond)
		done <- outcome{wait, err}
	}()
	if err = admin.RenameMachine(ctx, id, "moved"); err != nil {
		t.Fatal(err)
	}
	if err = admin.RenameMachine(ctx, workers[1].Identity.ID, "third"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		t.Fatalf("mistook the new holder of the name for the target: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
	woken, err := node.New(sleeper.Config, transporttest.Loopback())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = woken.Close() })
	if err = woken.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || !got.wait.Online || !got.wait.Ready || got.wait.WaitedSeconds < 0.2 {
		t.Fatalf("woken machine: %+v", got)
	}
}

func TestWakeWaitReturnsAtOnceForAnOnlineMachine(t *testing.T) {
	t.Parallel()
	ctx, c, workers, _ := delegationCluster(t, true)
	started := time.Now()
	report, err := c.Wake(ctx, WakeSpec{Node: "third", WaitOnlineSeconds: 30})
	if err != nil || report.WakeWait == nil || !report.AlreadyOnline || !report.Online || !report.Ready || report.Packets != 0 || report.Target != workers[2].Identity.ID {
		t.Fatalf("online machine: %+v, %v", report, err)
	}
	for _, seconds := range []int{-1, MaxWakeWaitSeconds + 1} {
		var rpc *model.RPCError
		if _, err = c.Wake(ctx, WakeSpec{Node: "third", WaitOnlineSeconds: seconds}); !errors.As(err, &rpc) || rpc.Outcome != "not_sent" {
			t.Fatal("unbounded wait accepted", seconds, err)
		}
	}
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server, err := c.MCPServer().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "wake-test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	tool, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "control_wake", Arguments: map[string]any{"node": "third", "waitOnlineSeconds": 30}})
	if err != nil || tool.IsError {
		t.Fatal(tool, err)
	}
	var fields map[string]any
	if err = json.Unmarshal([]byte(tool.Content[0].(*mcp.TextContent).Text), &fields); err != nil || fields["online"] != true || fields["alreadyOnline"] != true || fields["ready"] != true || fields["packets"] != 0.0 {
		t.Fatal(fields, err)
	}
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatal("waited for a machine that was online", elapsed)
	}
	// A wake without a wait keeps its earlier result.
	if data := string(model.JSON(WakeReport{WakeResult: model.WakeResult{Target: "t", Source: "s", Packets: 1}})); data != `{"target":"t","source":"s","packets":1}` {
		t.Fatal("result without a wait changed", data)
	}
}
