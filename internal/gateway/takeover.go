package gateway

import "context"

// validInstance accepts what identity.NewID returns.
func validInstance(instance string) bool {
	if len(instance) != 32 {
		return false
	}
	for _, c := range []byte(instance) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// replacedBy reports whether the peer that opened c has given it up: the login
// is a later one of the same running peer, which holds one connection at a time.
// Another process with a copy of the identity has a different instance.
func (c *connection) replacedBy(h Hello) bool {
	return h.Instance != "" && h.Instance == c.instance && h.Attempt > c.attempt
}

// retireReplaced ends the connection that a verified login replaces and waits
// until it is unregistered. That needs no liveness check, and even interrupts a
// blocked write. Any other existing connection is left to such a check.
func (g *Gateway) retireReplaced(ctx context.Context, id, userID string, h Hello) {
	g.mu.Lock()
	existing := g.peers[id]
	g.mu.Unlock()
	if existing == nil || existing.userID != userID || !existing.replacedBy(h) {
		return
	}
	existing.cancel()
	select {
	case <-existing.gone:
	case <-ctx.Done():
	}
}
