package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltyakov/control/internal/screen"
)

const (
	maxScreenRelays = 8
	// maxScreenAddresses bounds the network addresses offered besides loopback.
	maxScreenAddresses = 3
	screenRelayIdle    = time.Minute
	screenRelayBuffer  = 4 << 20
)

// screenRelay carries one TailRemote media port to browsers on this host.
type screenRelay struct {
	addresses []netip.AddrPort
	sockets   []*net.UDPConn
	local     map[netip.Addr]bool
	seen      atomic.Int64 // The last packet from a browser.
	ctx       context.Context
	cancel    context.CancelFunc

	mu    sync.Mutex
	flows []screenFlow // Indexed by flow ID.
}

type screenFlow struct {
	socket  *net.UDPConn
	browser netip.AddrPort
}

// relay returns local addresses for a media port of the worker's TailRemote.
// An audio change answers with the port that its session already uses. A new
// session can get the port of an earlier one, whose browser flows must not take
// up its own.
func (v *screenView) relay(ctx context.Context, port int, newSession bool) ([]netip.AddrPort, error) {
	v.relayMu.Lock()
	defer v.relayMu.Unlock()
	if r := v.relays[port]; r != nil {
		if !newSession && r.ctx.Err() == nil {
			r.seen.Store(time.Now().UnixNano())
			return r.addresses, nil
		}
		r.cancel()
		delete(v.relays, port)
	}
	if len(v.relays) >= maxScreenRelays {
		// A reloaded page leaves its relay behind until that becomes idle.
		oldest := -1
		for port, r := range v.relays {
			if oldest < 0 || r.seen.Load() < v.relays[oldest].seen.Load() {
				oldest = port
			}
		}
		v.relays[oldest].cancel()
		delete(v.relays, oldest)
	}
	r := &screenRelay{local: map[netip.Addr]bool{}}
	// Firefox does not combine a network interface with a loopback address, so
	// loopback alone is not enough.
	for _, ip := range append([]netip.Addr{screen.Loopback}, screen.LocalAddresses()...) {
		r.local[ip] = true
		if len(r.sockets) > maxScreenAddresses {
			continue
		}
		socket, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0)))
		if err != nil {
			if ip == screen.Loopback {
				return nil, err
			}
			continue // The address has just disappeared.
		}
		_ = socket.SetReadBuffer(screenRelayBuffer)
		r.sockets = append(r.sockets, socket)
		r.addresses = append(r.addresses, socket.LocalAddr().(*net.UDPAddr).AddrPort())
	}
	stream, _, err := v.start(ctx, screen.OpenRequest{Channel: screen.ChannelMedia, Port: port})
	if err != nil {
		r.closeSockets()
		return nil, err
	}
	r.seen.Store(time.Now().UnixNano())
	r.ctx, r.cancel = context.WithCancel(v.ctx)
	v.relays[port] = r
	// The request that needs this relay already keeps the view's group busy.
	v.wg.Go(func() {
		if err := r.run(r.ctx, stream); err != nil {
			v.report(fmt.Errorf("screen media stream ended: %w", err))
		}
		v.relayMu.Lock()
		defer v.relayMu.Unlock()
		if v.relays[port] == r {
			delete(v.relays, port)
		}
	})
	return r.addresses, nil
}

func (r *screenRelay) closeSockets() {
	for _, socket := range r.sockets {
		_ = socket.Close()
	}
}

// run returns an error if the stream failed while a browser was using it.
func (r *screenRelay) run(ctx context.Context, stream net.Conn) (err error) {
	var wg sync.WaitGroup
	defer wg.Wait()
	defer r.cancel()
	failure := make(chan error, 1)
	fail := func(err error) {
		if ctx.Err() == nil && time.Since(time.Unix(0, r.seen.Load())) < screenRelayIdle/2 {
			select {
			case failure <- err:
			default:
			}
		}
		r.cancel()
	}
	context.AfterFunc(ctx, func() {
		_ = stream.SetDeadline(time.Now())
		_ = stream.Close()
		r.closeSockets()
	})
	sender := screen.NewSender(stream)
	wg.Go(func() { fail(sender.Run(ctx)) })
	for _, socket := range r.sockets {
		wg.Go(func() { r.receive(ctx, socket, sender) })
	}
	wg.Go(func() {
		defer r.cancel()
		ticker := time.NewTicker(screenRelayIdle / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, r.seen.Load())) > screenRelayIdle {
					return
				}
			}
		}
	})
	reader := bufio.NewReaderSize(stream, 64<<10)
	packet := make([]byte, screen.MaxDatagram)
	for {
		flow, size, err := screen.ReadDatagram(reader, packet)
		if err != nil {
			fail(err)
			select {
			case err := <-failure:
				return err
			default:
				return nil
			}
		}
		r.mu.Lock()
		var target screenFlow
		if int(flow) < len(r.flows) {
			target = r.flows[flow]
		}
		r.mu.Unlock()
		if target.socket != nil {
			_, _ = target.socket.WriteToUDPAddrPort(packet[:size], target.browser)
		}
	}
}

func (r *screenRelay) receive(ctx context.Context, socket *net.UDPConn, sender *screen.Sender) {
	packet := make([]byte, screen.MaxDatagram+1)
	for {
		size, from, err := socket.ReadFromUDPAddrPort(packet)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// Windows reports an earlier packet that nobody received.
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		// A network interface is offered only for browsers on this host.
		if !r.local[from.Addr()] || !screen.WebRTCPacket(packet[:size]) {
			continue
		}
		if flow, ok := r.flow(socket, from); ok {
			r.seen.Store(time.Now().UnixNano())
			sender.Send(flow, packet[:size])
		}
	}
}

func (r *screenRelay) flow(socket *net.UDPConn, browser netip.AddrPort) (uint8, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := screenFlow{socket: socket, browser: browser}
	if i := slices.Index(r.flows, key); i >= 0 {
		return uint8(i), true
	}
	if len(r.flows) == screen.MaxFlows {
		return 0, false
	}
	r.flows = append(r.flows, key)
	return uint8(len(r.flows) - 1), true
}
