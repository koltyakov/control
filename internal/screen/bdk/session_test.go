package bdk

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func sockets(t *testing.T) (context.Context, *websocket.Conn, *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		accepted <- ws
	}))
	t.Cleanup(server.Close)
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.CloseNow() })
	host := <-accepted
	t.Cleanup(func() { _ = host.CloseNow() })
	return ctx, client, host
}

func TestClientRequiresEncryptedSession(t *testing.T) {
	ctx, client, host := sockets(t)
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := frame(challenge, 1, 1, 65)
	copy(p[48:], key.PublicKey().Bytes())
	if err := host.Write(ctx, websocket.MessageBinary, p); err != nil {
		t.Fatal(err)
	}
	if err := host.Write(ctx, websocket.MessageBinary, frame(accepted, 0, 2, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := Client(ctx, client, "123456"); !errors.Is(err, errProtocol) {
		t.Fatalf("unexpected result for plaintext AuthOk: %v", err)
	}
	if p, err := receive(ctx, host, proof, 2); err != nil || len(p) != 112 || !bytes.Equal(p[80:], make([]byte, 32)) {
		t.Fatalf("expected a v4 PIN-only proof: %v", err)
	}
}

func TestServerRejectsWrongSecret(t *testing.T) {
	ctx, client, host := sockets(t)
	done := make(chan error, 1)
	go func() {
		_, err := Server(ctx, host, "viewer-secret")
		_ = host.CloseNow()
		done <- err
	}()
	if _, err := Client(ctx, client, "different-secret"); err == nil {
		t.Error("client received AuthOk")
	}
	if err := <-done; err == nil || ctx.Err() != nil {
		t.Fatalf("expected proof rejection: %v", err)
	}
}

func TestEncryptedRecords(t *testing.T) {
	ctx, client, host := sockets(t)
	ch, err := newChannel(make([]byte, 32), "bdk4-h2c", 1)
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := Conn{ws: client, rx: ch}, Conn{ws: host, tx: ch}
	inner := frame(14, 4, 9, 10)
	if err := writer.Write(ctx, inner); err != nil {
		t.Fatal(err)
	}
	// Inspect the record before passing it to the reader.
	wire, err := receive(ctx, client, encrypted, 1)
	if err != nil {
		t.Fatal(err)
	}
	read := func(p []byte, ok bool) {
		t.Helper()
		if err := host.Write(ctx, websocket.MessageBinary, p); err != nil {
			t.Fatal(err)
		}
		got, err := reader.Read(ctx)
		if ok {
			if err != nil || !bytes.Equal(got, inner) {
				t.Fatalf("record round trip: %v", err)
			}
		} else if !errors.Is(err, errProtocol) {
			t.Fatalf("expected record rejection: %v", err)
		}
	}
	damaged := bytes.Clone(wire)
	damaged[len(damaged)-1] ^= 1
	read(inner, false)
	read(damaged, false)
	read(wire, true)
	read(wire, false)
	writer.tx.seq = ^uint32(0)
	if err := writer.Write(ctx, inner); !errors.Is(err, errProtocol) {
		t.Fatalf("expected sequence exhaustion: %v", err)
	}
}
