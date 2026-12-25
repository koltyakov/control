package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const (
	readinessTTL     = 3 * time.Second
	readinessTimeout = 2 * time.Second
)

// readiness shares one database check between anonymous probes, so they can
// neither add load nor pile up behind a stalled database.
type readiness struct {
	mu      sync.Mutex
	closed  bool
	ok      bool
	checked time.Time     // when the last check finished
	running chan struct{} // closed when the check in progress finishes
}

// ready answers GET /readyz. It avoids g.mu, which a stalled commit holds, and
// keeps the reason for a refusal from anonymous callers.
func (g *Gateway) ready(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !g.databaseReady(r.Context()) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

func (g *Gateway) databaseReady(ctx context.Context) bool {
	s := &g.readiness
	s.mu.Lock()
	if s.closed || time.Since(s.checked) < readinessTTL {
		defer s.mu.Unlock()
		return s.ok && !s.closed
	}
	done := s.running
	if done == nil {
		done = make(chan struct{})
		s.running = done
		go g.checkDatabase(done)
	}
	s.mu.Unlock()
	// SQLite cannot interrupt a blocked disk read, so callers have their own
	// bound instead of relying on the check to end.
	timer := time.NewTimer(readinessTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ok && !s.closed
}

// checkDatabase reads through the connection that commits use, so it also
// fails while one of them is stuck.
func (g *Gateway) checkDatabase(done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), readinessTimeout)
	defer cancel()
	var users int
	err := g.db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM users LIMIT 1)`).Scan(&users)
	s := &g.readiness
	s.mu.Lock()
	if err != nil && (s.ok || s.checked.IsZero()) {
		slog.Error("gateway database check failed; reporting not ready", "error", err)
	}
	s.ok, s.checked, s.running = err == nil, time.Now(), nil
	s.mu.Unlock()
	close(done)
}

// stop reports the gateway as not ready and waits for a check in progress,
// which must not outlive the database.
func (s *readiness) stop() {
	s.mu.Lock()
	s.closed = true
	running := s.running
	s.mu.Unlock()
	if running != nil {
		<-running
	}
}
