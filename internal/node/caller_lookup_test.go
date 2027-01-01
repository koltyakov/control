package node

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// The gateway forgets a client while it reconnects, although the client's direct
// sessions still work. A refusal then must say that nothing was accepted, or a
// caller takes a short outage for a permanent error or an uncertain effect.
func TestReconnectingCallerIsNotAccepted(t *testing.T) {
	t.Parallel()
	f := newLifetimeFixture(t, false, false, nil)
	if err := f.client.Call(f.ctx, "second", "tasks.start", lifetimeTask("before", false), nil); err != nil {
		t.Fatal(err)
	}
	f.gateway.interrupt(func(r *http.Request) bool { return r.URL.Path == "/v1/client/connect" })
	read := func() error {
		var task model.Task
		return f.client.Call(f.ctx, "second", "tasks.get", map[string]string{"id": "before"}, &task)
	}
	// The worker reuses its last answer for up to 15 seconds if it missed that
	// the client left.
	refused := 0
	for deadline := time.Now().Add(20 * time.Second); refused < 5 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		err := read()
		if err == nil {
			continue
		}
		refused++
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Outcome != model.OutcomeNotAccepted || rpc.Code != model.FleetVaultUnavailable {
			t.Fatalf("refusal %+v: %v", rpc, err)
		}
	}
	if refused == 0 {
		t.Fatal("the disconnected client was never refused")
	}
	f.gateway.restore()
	eventually(t, f.ctx, func() bool { return read() == nil })
}
