package screen

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync/atomic"
)

const (
	// MaxFlows bounds the browser sockets that share one media stream. A
	// browser tries each of its sockets with each offered address.
	MaxFlows = 16
	// MaxDatagram exceeds what WebRTC sends over a 1500 byte MTU.
	MaxDatagram = 2048

	headerSize = 3
	// maxQueued bounds the delay that the relay itself adds. Beyond it, losing a
	// packet tells the sender about congestion sooner than delivering it late.
	maxQueued = 512
	maxBatch  = 32 << 10
)

var errDatagram = errors.New("invalid media datagram")

// WebRTCPacket reports whether b starts like STUN, DTLS or SRTP (RFC 7983), so
// that a media stream cannot be used to talk to other UDP services.
func WebRTCPacket(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	first := b[0]
	return first <= 3 || first >= 20 && first <= 63 || first >= 128 && first <= 191
}

// Sender writes datagrams to an ordered stream without ever blocking its
// caller. It drops what the stream cannot take, as a congested network would.
type Sender struct {
	w       io.Writer
	queue   chan []byte
	dropped atomic.Uint64
}

func NewSender(w io.Writer) *Sender {
	return &Sender{w: w, queue: make(chan []byte, maxQueued)}
}

// Send copies the payload.
func (s *Sender) Send(flow uint8, payload []byte) {
	if len(payload) == 0 || len(payload) > MaxDatagram || flow >= MaxFlows {
		s.dropped.Add(1)
		return
	}
	frame := make([]byte, headerSize+len(payload))
	frame[0] = flow
	binary.BigEndian.PutUint16(frame[1:], uint16(len(payload)))
	copy(frame[headerSize:], payload)
	select {
	case s.queue <- frame:
	default:
		s.dropped.Add(1)
	}
}

func (s *Sender) Dropped() uint64 { return s.dropped.Load() }

// Run writes until ctx ends or the stream fails. It combines datagrams that are
// already waiting, because every write costs a record on the peer session.
func (s *Sender) Run(ctx context.Context) error {
	batch := make([]byte, 0, maxBatch)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case frame := <-s.queue:
			batch = append(batch[:0], frame...)
		}
		for full := false; !full && len(batch)+headerSize+MaxDatagram <= maxBatch; {
			select {
			case frame := <-s.queue:
				batch = append(batch, frame...)
			default:
				full = true
			}
		}
		if _, err := s.w.Write(batch); err != nil {
			return err
		}
	}
}

// ReadDatagram reads one frame into buf, which must hold MaxDatagram bytes.
func ReadDatagram(r io.Reader, buf []byte) (flow uint8, n int, err error) {
	var header [headerSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, 0, err
	}
	n = int(binary.BigEndian.Uint16(header[1:]))
	if header[0] >= MaxFlows || n == 0 || n > MaxDatagram || n > len(buf) {
		return 0, 0, errDatagram
	}
	if _, err := io.ReadFull(r, buf[:n]); err != nil {
		return 0, 0, err
	}
	return header[0], n, nil
}
