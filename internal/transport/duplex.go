package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

const DuplexVersion = 1
const duplexFrameSize = 32 * 1024

var ErrHalfCloseUnsupported = errors.New("connection does not support write-side EOF")

var bridgeBuffers = sync.Pool{New: func() any { b := make([]byte, 32*1024); return &b }}
var recordBuffers = sync.Pool{New: func() any { b := make([]byte, 4+duplexFrameSize); return &b }}

// DuplexConn adds bounded data records and a write-side EOF record to a byte
// stream. This keeps TCP half-close independent of yamux and WebSocket Close.
type DuplexConn struct {
	net.Conn
	readMu, writeMu   sync.Mutex
	remaining         uint32
	readEOF, writeEOF bool
	readError         error
}

func NewDuplexConn(conn net.Conn) *DuplexConn { return &DuplexConn{Conn: conn} }

func (c *DuplexConn) Read(b []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if len(b) == 0 {
		return 0, nil
	}
	if c.readEOF {
		return 0, io.EOF
	}
	if c.readError != nil {
		return 0, c.readError
	}
	if c.remaining == 0 {
		var header [4]byte
		if _, err := io.ReadFull(c.Conn, header[:]); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		c.remaining = binary.BigEndian.Uint32(header[:])
		if c.remaining == 0 {
			c.readEOF = true
			return 0, io.EOF
		}
		if c.remaining > duplexFrameSize {
			c.readError = errors.New("duplex data record exceeds 32 KiB")
			return 0, c.readError
		}
	}
	n, err := c.Conn.Read(b[:min(len(b), int(c.remaining))])
	c.remaining -= uint32(n)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (c *DuplexConn) Write(b []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.writeEOF {
		return 0, io.ErrClosedPipe
	}
	record := recordBuffers.Get().(*[]byte)
	defer recordBuffers.Put(record)
	written := 0
	for len(b) != 0 {
		n := min(len(b), duplexFrameSize)
		// Send the length and payload together so one record is one stream frame.
		frame := (*record)[:4+n]
		binary.BigEndian.PutUint32(frame, uint32(n))
		copy(frame[4:], b[:n])
		count, err := c.Conn.Write(frame)
		if count > 4 {
			written += count - 4
		}
		if err != nil {
			return written, err
		}
		if count != len(frame) {
			return written, io.ErrShortWrite
		}
		b = b[n:]
	}
	return written, nil
}

func (c *DuplexConn) CloseWrite() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.writeEOF {
		return nil
	}
	c.writeEOF = true
	var header [4]byte
	n, err := c.Conn.Write(header[:])
	if err == nil && n != len(header) {
		err = io.ErrShortWrite
	}
	return err
}

func (c *DuplexConn) Close() error { _ = c.SetDeadline(time.Now()); return c.Conn.Close() }

func CloseWrite(conn net.Conn) error {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return ErrHalfCloseUnsupported
}

// Settle completes a stream after both directions ended. It tells the other
// side that everything it sent was delivered, and returns once the other side
// says the same or closes. Closing earlier starts yamux's close timeout, whose
// reset discards data that a slow receiver has not read yet. Older receivers
// never read past their EOF record and close when they are done.
func (c *DuplexConn) Settle(ctx context.Context) {
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		_, _ = c.Conn.Write(make([]byte, 4))
	}()
	c.readMu.Lock()
	_, _ = io.ReadFull(c.Conn, make([]byte, 4))
	c.readMu.Unlock()
	// The other side is done. Closing tells it the same as an unsent record.
	_ = c.SetWriteDeadline(time.Now())
	<-sent
}

// Settle passes to the innermost connection that needs it, like CloseWrite.
func Settle(ctx context.Context, conn net.Conn) {
	if s, ok := conn.(interface{ Settle(context.Context) }); ok {
		s.Settle(ctx)
	}
}

// Reset ends a TCP socket whose data is incomplete, so that its reader gets an
// error and not what looks like the regular end. Other connections just close.
func Reset(conn net.Conn) {
	if tcp, ok := conn.(interface{ SetLinger(int) error }); ok {
		_ = tcp.SetLinger(0)
	}
	abortStream(conn)
}

// Bridge preserves the opposite direction after graceful EOF when the
// destination supports CloseWrite. Errors, cancellation, and legacy full-close
// streams end both directions. A TCP socket that did not get all its data is
// reset. Every copy goroutine is joined before return.
func Bridge(ctx context.Context, a, b net.Conn) {
	conns := [2]net.Conn{a, b}
	type result struct {
		dst int
		err error
	}
	done := make(chan result, 2)
	copyTo := func(to int) {
		dst, src := conns[to], conns[1-to]
		buffer := bridgeBuffers.Get().(*[]byte)
		_, err := io.CopyBuffer(dst, src, *buffer)
		bridgeBuffers.Put(buffer)
		if err == nil {
			err = CloseWrite(dst)
			if _, tcp := dst.(*net.TCPConn); tcp {
				// This fails only once the socket's other end is gone. It got
				// all data, and the opposite direction notices by itself.
				err = nil
			}
		}
		done <- result{to, err}
	}
	go copyTo(0)
	go copyTo(1)
	var complete [2]bool // Whether the connection got all of its data and EOF.
	end := func() {
		for i, conn := range conns {
			if complete[i] {
				abortStream(conn)
			} else {
				Reset(conn)
			}
		}
	}
	failed := false
	for remaining := 2; remaining != 0; remaining-- {
		select {
		case <-ctx.Done():
			end()
			for range remaining {
				<-done
			}
			return
		case r := <-done:
			switch {
			case r.err == nil:
				complete[r.dst] = true
			case errors.Is(r.err, ErrHalfCloseUnsupported):
				// Closing is the only EOF that such a stream has.
				complete = [2]bool{true, true}
				fallthrough
			default:
				failed = true
				end()
			}
		}
	}
	if !failed {
		var wg sync.WaitGroup
		for _, conn := range conns {
			wg.Go(func() { Settle(ctx, conn); abortStream(conn) })
		}
		wg.Wait()
	}
}
