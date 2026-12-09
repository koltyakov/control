package transport

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
	"google.golang.org/protobuf/proto"
)

func TestSecretsHandlerIsGatewayOnlyAndBounded(t *testing.T) {
	t.Parallel()
	p := New(Config{}, nil)
	p.ctx, p.cancel = context.WithCancel(t.Context())
	t.Cleanup(func() { _ = p.Close() })
	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	p.SetSecretsHandler(nil, func(context.Context, []byte) []byte {
		calls.Add(1)
		entered <- struct{}{}
		<-p.ctx.Done()
		return nil
	})
	p.receive(&protocol.Packet{Kind: "secrets.request", From: "another-worker", Data: []byte("forged")})
	p.receive(&protocol.Packet{Kind: "secrets.request", From: update.GatewaySender, Data: make([]byte, (12<<10)+1)})
	p.receive(&protocol.Packet{Kind: "secrets.request", From: update.GatewaySender, Data: []byte("accepted")})
	select {
	case <-entered:
	case <-t.Context().Done():
		t.Fatal("handler did not start")
	}
	p.receive(&protocol.Packet{Kind: "secrets.request", From: update.GatewaySender, Data: []byte("excess")})
	if err := p.Close(); err != nil || calls.Load() != 1 {
		t.Fatal("unauthorized or excess handler admitted, or shutdown did not join it")
	}
}

func TestSecretsRequestAfterReply(t *testing.T) {
	t.Parallel()
	p := New(Config{}, nil)
	p.ctx, p.cancel = context.WithCancel(t.Context())
	t.Cleanup(func() { _ = p.Close() })
	// Stand in for the socket writer so we control when sendOn returns.
	p.gatewayWS.Store(new(websocket.Conn))
	p.SetSecretsHandler(nil, func(_ context.Context, data []byte) []byte { return data })
	request := func(id string) {
		p.receive(&protocol.Packet{Kind: "secrets.request", From: update.GatewaySender, Data: []byte(id)})
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request("first")
	for _, want := range []string{"first", "second"} {
		select {
		case write := <-p.priorityWrites:
			var packet protocol.Packet
			err := proto.Unmarshal(write.data, &packet)
			putWriteBuffer(write.pooled)
			if want == "first" {
				// The gateway received the reply and sent the next request
				// before the local writer signaled completion.
				request("second")
			}
			write.done <- nil
			if err != nil || packet.Kind != "secrets.result" || string(packet.Data) != want {
				t.Fatalf("expected reply to %s, got %q %q: %v", want, packet.Kind, packet.Data, err)
			}
		case <-ctx.Done():
			t.Fatalf("missing reply to %s request", want)
		}
	}
}
