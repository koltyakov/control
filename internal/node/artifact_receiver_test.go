package node

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// pausedWriter calls pause before accepting the first bytes.
type pausedWriter struct {
	bytes.Buffer
	pause func()
}

func (w *pausedWriter) Write(b []byte) (int, error) {
	if w.pause != nil {
		w.pause()
		w.pause = nil
	}
	return w.Buffer.Write(b)
}

// The whole artifact fits in the stream window, so the sender finishes while
// the receiver still has nearly everything to read.
func TestArtifactReachesSlowReceiver(t *testing.T) {
	t.Parallel()
	source, worker, consumer := cluster(t, true, nil)
	payload := bytes.Repeat([]byte("slow-receiver\n"), 150000)
	if err := os.WriteFile(filepath.Join(worker.Config.WorkDir, "large.bin"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	var artifact model.Artifact
	call(t, source, "worker", "artifacts.export", map[string]any{"path": "large.bin"}, &artifact)
	call(t, source, "worker", "artifacts.grant", map[string]any{"id": artifact.ID, "target": "consumer"}, &artifact)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	received := &pausedWriter{pause: func() {
		// Waiting for the receiver must not keep the artifact from deletion.
		for worker.artifactReading(artifact.ID) {
			if ctx.Err() != nil {
				t.Error("the sender did not finish while the receiver was paused")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		// Outlast the multiplexer's five-second stream close timeout.
		time.Sleep(6 * time.Second)
	}}
	if err := consumer.Download(ctx, artifact, 0, received); err != nil {
		t.Fatalf("received %d of %d bytes: %v", received.Len(), len(payload), err)
	}
	if !bytes.Equal(received.Bytes(), payload) {
		t.Fatal("received bytes differ")
	}
}

func TestAwaitReceiverEndsWithReceiverOrContext(t *testing.T) {
	sender, receiver := net.Pipe()
	defer func() { _ = sender.Close() }()
	done := make(chan error, 1)
	go func() { done <- awaitReceiver(t.Context(), sender) }()
	select {
	case err := <-done:
		t.Fatal("returned while the receiver was still reading", err)
	case <-time.After(50 * time.Millisecond):
	}
	_ = receiver.Close()
	if err := <-done; err != nil {
		t.Fatal("a receiver that closed the stream was reported as a failure", err)
	}

	sender, receiver = net.Pipe()
	defer func() { _, _ = sender.Close(), receiver.Close() }()
	stopped := errors.New("access revoked")
	ctx, cancel := context.WithCancelCause(t.Context())
	go func() { done <- awaitReceiver(ctx, sender) }()
	cancel(stopped)
	if err := <-done; !errors.Is(err, stopped) {
		t.Fatal("cancellation did not end the wait", err)
	}
}
