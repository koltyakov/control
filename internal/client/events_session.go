package client

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

// maxEventHintSources bounds hints a follower has not looked at yet. Beyond it
// the follower reads every source instead.
const maxEventHintSources = 1024

// eventSessions holds the one gateway session of a client that receives event
// hints. It exists only while someone follows events, so ordinary commands
// never receive hints, and concurrent followers share it.
type eventSessions struct {
	mu      sync.Mutex
	current *eventSession
	closed  bool
}

type eventSession struct {
	client Client
	refs   int // Guarded by eventSessions.mu.

	mu        sync.Mutex
	followers map[*eventHints]struct{}
	watching  bool
	closed    bool
	stop      chan struct{}
	wg        sync.WaitGroup
}

// acquire returns a client to read events with, and its peer when that client
// has a gateway session of its own rather than the local node API. release
// ends the session with its last user.
func (c Client) acquireEventSession(ctx context.Context, hints *eventHints) (Client, *transport.Peer, func(), error) {
	if c.routing == nil || c.eventSessions == nil {
		return c, nil, func() {}, nil
	}
	pool := c.eventSessions
	pool.mu.Lock()
	if pool.closed {
		pool.mu.Unlock()
		return Client{}, nil, nil, errors.New("client is closed")
	}
	s := pool.current
	if s == nil {
		s = &eventSession{followers: map[*eventHints]struct{}{}, stop: make(chan struct{})}
		cfg := c.routing.cfg
		cfg.eventHint = s.hint
		s.client = (Client{URL: c.URL, Token: c.Token}).WithStandalone(c.routing.ctx, cfg)
		pool.current = s
	}
	s.refs++
	pool.mu.Unlock()
	s.mu.Lock()
	s.followers[hints] = struct{}{}
	s.mu.Unlock()
	release := sync.OnceFunc(func() {
		s.mu.Lock()
		delete(s.followers, hints)
		s.mu.Unlock()
		pool.mu.Lock()
		s.refs--
		last := s.refs == 0
		if last && pool.current == s {
			pool.current = nil
		}
		pool.mu.Unlock()
		if last {
			s.close()
		}
	})
	// Concurrent first users share one attempt, and a cancelled one does not
	// fail the others.
	peer, err := s.client.backend(ctx)
	if err != nil {
		release()
		return Client{}, nil, nil, err
	}
	if peer != nil {
		s.watch(peer)
	}
	return s.client, peer, release, nil
}

func (p *eventSessions) close() {
	p.mu.Lock()
	p.closed = true
	s := p.current
	p.current = nil
	p.mu.Unlock()
	if s != nil {
		s.close()
	}
}

// watch reports every gateway reconnect: hints sent meanwhile are lost.
func (s *eventSession) watch(peer *transport.Peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watching || s.closed {
		return
	}
	s.watching = true
	s.wg.Go(func() {
		for {
			select {
			case <-s.stop:
				return
			case <-peer.EventsConnected():
				s.each((*eventHints).reconnect)
			}
		}
	})
}

func (s *eventSession) close() {
	s.mu.Lock()
	closed := s.closed
	s.closed = true
	s.mu.Unlock()
	if !closed {
		close(s.stop)
	}
	_ = s.client.Close()
	s.wg.Wait()
}

func (s *eventSession) each(notify func(*eventHints)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for follower := range s.followers {
		notify(follower)
	}
}

// hint runs on the transport's receive path and only records.
func (s *eventSession) hint(source string, hint model.EventHint) {
	s.each(func(h *eventHints) { h.add(source, hint) })
}

// eventHints collects what changed since a follower last looked.
type eventHints struct {
	mu     sync.Mutex
	latest map[string]model.EventHint
	all    bool
	wake   chan struct{}
}

func newEventHints() *eventHints {
	return &eventHints{latest: map[string]model.EventHint{}, wake: make(chan struct{}, 1)}
}

func (h *eventHints) signal() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *eventHints) reconnect() {
	h.mu.Lock()
	h.all = true
	h.mu.Unlock()
	h.signal()
}

func (h *eventHints) add(source string, hint model.EventHint) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if former, ok := h.latest[source]; ok {
		// Hints can arrive out of order. Between epochs the order is unknown,
		// so drop the position and let the follower read.
		if former.Epoch == hint.Epoch {
			hint.Seq = max(hint.Seq, former.Seq)
		} else {
			hint.Epoch = ""
		}
		if len(hint.Types) == 0 || len(former.Types) == 0 || len(hint.Types)+len(former.Types) > 4*model.MaxEventHintTypes {
			hint.Types = nil
		} else {
			hint.Types = slices.Concat(former.Types, hint.Types)
		}
	} else if len(h.latest) >= maxEventHintSources {
		h.all = true
		h.signal()
		return
	}
	h.latest[source] = hint
	h.signal()
}

func (h *eventHints) take() (map[string]model.EventHint, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	latest, all := maps.Clone(h.latest), h.all
	clear(h.latest)
	h.all = false
	return latest, all
}
