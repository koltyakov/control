package client

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// One stream's notifications that the host has not read yet. Waiting for
	// room paces a replay; a host that takes nothing for mcpStreamStall loses
	// the stream and continues from its last cursor.
	maxMCPStreamMessages = 64
	maxMCPStreamBytes    = 1 << 20
	mcpStreamStall       = 5 * time.Second
	// mcpShutdownGrace bounds the wait for requests whose output is stuck. It
	// leaves others time to withdraw grants and shares.
	mcpShutdownGrace = 30 * time.Second
)

// connectionCapture remembers the connection a session runs on. It returns the
// transport's own connection, not a wrapper: the SDK finds optional behavior,
// such as dropping the response to a cancelled request, on the concrete type.
type connectionCapture struct {
	mcp.Transport
	captured atomic.Value
}

type capturedConnection struct{ mcp.Connection }

func (c *connectionCapture) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := c.Transport.Connect(ctx)
	if err == nil {
		c.captured.Store(capturedConnection{conn})
	}
	return conn, err
}

// SupportsProtocolVersion forwards an optional method of the transport, without
// which the SDK assumes every version.
func (c *connectionCapture) SupportsProtocolVersion(version string) bool {
	supporter, ok := c.Transport.(mcp.ProtocolVersionSupporter)
	return !ok || supporter.SupportsProtocolVersion(version)
}

// connection is set before the session handles its first request.
func (c *connectionCapture) connection() mcp.Connection {
	captured, _ := c.captured.Load().(capturedConnection)
	return captured.Connection
}

// ServeMCP serves one MCP session until ctx ends or the client disconnects. On
// stdio it also offers push delivery of events, in contrast to MCPServer: the
// SDK cannot send notifications it does not define, so they are written to the
// session's connection, which has to be known for that. Other transports offer
// poll only, because they route a request's notifications in ways this has not
// been shown to follow.
func (c Client) ServeMCP(ctx context.Context, transport mcp.Transport) error {
	return c.serveMCP(ctx, transport, mcpShutdownGrace)
}

func (c Client) serveMCP(ctx context.Context, transport mcp.Transport, grace time.Duration) error {
	disconnected := make(chan struct{})
	input := func(r io.ReadCloser) io.ReadCloser {
		return &inputEnd{ReadCloser: r, ended: sync.OnceFunc(func() { close(disconnected) })}
	}
	switch t := transport.(type) { // Both are one newline-delimited stream.
	case *mcp.StdioTransport:
		transport = &mcp.IOTransport{Reader: input(os.Stdin), Writer: unclosedWriter{os.Stdout}, MaxLineLength: t.MaxLineLength}
	case *mcp.IOTransport:
		transport = &mcp.IOTransport{Reader: input(t.Reader), Writer: t.Writer, MaxLineLength: t.MaxLineLength}
	default:
		return c.MCPServer().Run(ctx, transport)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	capture := &connectionCapture{Transport: transport}
	push := &eventPush{output: newEventOutput(ctx, func(ctx context.Context, message jsonrpc.Message) error {
		return capture.connection().Write(ctx, message)
	})}
	done := make(chan error, 1)
	go func() { done <- c.mcpServer(push).Run(ctx, capture) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	case <-disconnected:
	}
	// The SDK waits for responses being written, and an operating system write
	// to a host that stopped reading cannot be cancelled. The process is about
	// to exit, so do not wait for such a write forever.
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.Join(ctx.Err(), errors.New("the MCP client stopped reading; its output was abandoned"))
	}
}

// inputEnd reports when the client has closed its end.
type inputEnd struct {
	io.ReadCloser
	ended func()
}

func (r *inputEnd) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil {
		r.ended()
	}
	return n, err
}

// unclosedWriter leaves standard output open, as the SDK's transport does.
type unclosedWriter struct{ io.Writer }

func (unclosedWriter) Close() error { return nil }

// eventPush carries what events/stream needs from its session.
type eventPush struct {
	// output ends with the server and then ends open streams. The SDK waits for
	// running requests while closing a session and does not cancel them itself.
	output  *eventOutput
	streams atomic.Int32
}

// errEventOutput ends a stream whose notifications cannot be delivered.
var errEventOutput = errors.New("the MCP client does not read event notifications")

// eventOutput writes the notifications of all streams of a session from one
// goroutine, so that a stuck write holds up no follower.
type eventOutput struct {
	write func(context.Context, jsonrpc.Message) error

	// broken ends with the session or with the first failed write.
	broken context.Context
	fail   context.CancelFunc

	mu    sync.Mutex
	queue []queuedNotification
	wake  chan struct{}
}

type queuedNotification struct {
	stream  *eventStream
	message *jsonrpc.Request
}

// eventStream is one stream's part of the queue. Its fields are guarded by
// eventOutput.mu.
type eventStream struct {
	out             *eventOutput
	id              jsonrpc.ID
	messages, bytes int           // Queued or being written.
	changed         chan struct{} // Closed and replaced when either falls.
}

func newEventOutput(ctx context.Context, write func(context.Context, jsonrpc.Message) error) *eventOutput {
	o := &eventOutput{write: write, wake: make(chan struct{}, 1)}
	o.broken, o.fail = context.WithCancel(ctx)
	go o.run()
	return o
}

func (o *eventOutput) run() {
	defer o.fail()
	for {
		select {
		case <-o.broken.Done():
			return
		case <-o.wake:
		}
		for {
			o.mu.Lock()
			if len(o.queue) == 0 {
				o.queue = nil
				o.mu.Unlock()
				break
			}
			next := o.queue[0]
			o.queue[0] = queuedNotification{}
			o.queue = o.queue[1:]
			o.mu.Unlock()
			if err := o.write(o.broken, next.message); err != nil {
				return
			}
			o.mu.Lock()
			next.stream.release(next.message)
			o.mu.Unlock()
		}
	}
}

func (o *eventOutput) stream(id jsonrpc.ID) *eventStream {
	return &eventStream{out: o, id: id, changed: make(chan struct{})}
}

// Caller holds out.mu.
func (s *eventStream) release(message *jsonrpc.Request) {
	s.messages--
	s.bytes -= len(message.Params)
	close(s.changed)
	s.changed = make(chan struct{})
}

// send queues a notification of this stream. While the queue is full it waits
// for the host to read, as long as it reads anything at all.
func (s *eventStream) send(ctx context.Context, method string, params map[string]any) error {
	meta, _ := params["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta[mcp.MetaKeySubscriptionID] = s.id.Raw()
	params["_meta"] = meta
	message := &jsonrpc.Request{Method: "notifications/events/" + method, Params: model.JSON(params)}
	err := s.wait(ctx, func() bool {
		if s.messages != 0 && (s.messages >= maxMCPStreamMessages || s.bytes+len(message.Params) > maxMCPStreamBytes) {
			return false
		}
		s.messages++
		s.bytes += len(message.Params)
		s.out.queue = append(s.out.queue, queuedNotification{s, message})
		return true
	})
	if err != nil {
		return err
	}
	select {
	case s.out.wake <- struct{}{}:
	default:
	}
	return nil
}

// wait tries step, under out.mu, whenever this stream's queue shrinks.
func (s *eventStream) wait(ctx context.Context, step func() bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.out.broken.Err() != nil {
			return errEventOutput
		}
		s.out.mu.Lock()
		done, changed := step(), s.changed
		s.out.mu.Unlock()
		if done {
			return nil
		}
		timer := time.NewTimer(mcpStreamStall)
		select {
		case <-changed:
		case <-ctx.Done():
		case <-s.out.broken.Done():
		case <-timer.C:
			return errEventOutput
		}
		timer.Stop()
	}
}

// flush waits until everything queued was written, or cannot be.
func (s *eventStream) flush(ctx context.Context) {
	_ = s.wait(ctx, func() bool { return s.messages == 0 })
}

// discard drops what is still queued. Nothing of a stream that ended may be
// delivered later, except for a notification already being written.
func (s *eventStream) discard() {
	s.out.mu.Lock()
	defer s.out.mu.Unlock()
	kept := s.out.queue[:0]
	for _, queued := range s.out.queue {
		if queued.stream == s {
			s.messages--
			s.bytes -= len(queued.message.Params)
			continue
		}
		kept = append(kept, queued)
	}
	clear(s.out.queue[len(kept):])
	s.out.queue = kept
}
