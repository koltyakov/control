package vaultwire

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// A broker may reply and close the connection at once, as it does after the
// last allowed approval failure. The reader then delivers the reply before
// closing the session, so the caller must receive that reply, not ErrClosed.
// Each iteration makes both outcomes ready before call selects; without the
// fix, select would pick ErrClosed about half the time.
func TestCallPrefersDeliveredReplyOverClose(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := NewCertificate(key)
	if err != nil {
		t.Fatal(err)
	}
	for range 64 {
		s, raw := pipeSession(t, cert)
		reader := make(chan error, 1)
		go func() {
			// One raw byte proves the request is being written, past the
			// session's closed check, and holds the writer on the pipe.
			if _, err := io.ReadFull(raw, make([]byte, 1)); err != nil {
				reader <- err
				return
			}
			s.mu.Lock()
			ch := s.calls[2]
			s.mu.Unlock()
			if ch == nil {
				reader <- errors.New("request was not registered")
				return
			}
			ch <- serverFrame{ID: 2, Type: frameError, Error: &Error{Code: CodeApprovalFailed, Message: "approval proof rejected"}}
			s.closeOnce.Do(func() { close(s.done) })
			reader <- nil
			_, _ = io.Copy(io.Discard, raw)
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		_, err := s.call(ctx, clientFrame{Type: frameStatus}, false)
		cancel()
		if err := <-reader; err != nil {
			t.Fatal(err)
		}
		if errCode(err) != CodeApprovalFailed {
			t.Fatalf("delivered reply lost to session close: %v", err)
		}
	}
}

func pipeSession(t *testing.T, cert tls.Certificate) (*Session, net.Conn) {
	t.Helper()
	clientRaw, serverRaw := net.Pipe()
	t.Cleanup(func() {
		_ = clientRaw.Close()
		_ = serverRaw.Close()
	})
	// No session tickets: nothing reads the client side after the handshake.
	server := tls.Server(serverRaw, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, SessionTicketsDisabled: true})
	client := tls.Client(clientRaw, &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	handshake := make(chan error, 1)
	go func() { handshake <- server.HandshakeContext(ctx) }()
	if err := client.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-handshake; err != nil {
		t.Fatal(err)
	}
	return &Session{conn: client, next: 1, calls: map[uint64]chan serverFrame{}, done: make(chan struct{})}, serverRaw
}
