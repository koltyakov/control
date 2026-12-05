package node

import (
	"context"
	"log/slog"
	"time"

	"github.com/koltyakov/control/internal/consoleevents"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/secrets"
)

const (
	consolePositionInterval = time.Second
	// consolePositionRepeat makes up for a position that the gateway dropped.
	consolePositionRepeat  = 5 * time.Minute
	consolePositionTimeout = 10 * time.Second
	consoleReadTimeout     = 8 * time.Second
)

// consoleEventsAllowed reports whether the fleet owner may read events at all.
// A console share selects what the browser sees. It does not replace the node's
// allow rules, unlike a share for a worker, which has no rules of its own.
func (n *Node) consoleEventsAllowed() bool {
	return secrets.SecureURL(n.Config.Gateway) && accountMayCall(n.Config.Allow, model.EventsRead)
}

func (n *Node) configureConsoleEvents() {
	if !n.consoleEventsAllowed() {
		return
	}
	n.consolePositions = &consoleAnnouncer{
		position: n.consoleEventPosition, send: n.Peer.AnnounceConsoleEvents, session: n.Peer.GatewaySession,
		interval: consolePositionInterval, repeat: consolePositionRepeat, wake: make(chan struct{}, 1),
	}
	n.Peer.SetConsoleEventsHandler(func(data []byte) {
		var q consoleevents.Request
		if !consoleevents.Decode(data, consoleevents.MaxRequestBytes, &q) || !secrets.ValidRequestID(q.ID) {
			return
		}
		ctx, cancel := context.WithTimeout(n.ctx, consoleReadTimeout)
		defer cancel()
		if err := n.Peer.SendControl(ctx, consoleevents.ResultKind, model.JSON(n.readConsoleEvents(q))); err != nil {
			slog.Debug("answer console event read", "error", err)
		}
	})
}

// readConsoleEvents answers a read that the gateway relayed for a signed-in
// fleet owner. Like events.read it observes, so it needs no work admission. The
// owner's browser session stands behind it, so a fleet lock is not asked about
// the key that created the share.
func (n *Node) readConsoleEvents(q consoleevents.Request) consoleevents.Reply {
	refuse := func(reason string) consoleevents.Reply { return consoleevents.Reply{ID: q.ID, Error: reason} }
	switch {
	case !q.Valid(time.Now()):
		return refuse(consoleevents.RefusedInvalid)
	case !n.consoleEventsAllowed():
		return refuse(consoleevents.RefusedDenied)
	case n.currentMachineState().Disabled:
		return refuse(consoleevents.RefusedBusy)
	}
	shared := true
	page, err := n.events.latest(q.Query, func() []string {
		types := n.eventShares.console().types
		shared = len(types) != 0
		return types
	})
	if err != nil {
		return refuse(consoleevents.RefusedBusy)
	}
	if !shared {
		return refuse(consoleevents.RefusedNotShared)
	}
	sealed, err := consoleevents.Seal(n.Identity.ID, q, page)
	if err != nil {
		return refuse(consoleevents.RefusedBusy)
	}
	return consoleevents.Reply{ID: q.ID, Sealed: sealed}
}

// consoleEventPosition is computed from the log and the shares each time, so no
// order of events and share changes can leave it wrong. It also returns what
// changes it without an event.
func (n *Node) consoleEventPosition() (model.ConsoleEventPosition, eventAccess) {
	access := n.eventShares.console()
	if len(access.types) == 0 {
		return model.ConsoleEventPosition{}, access
	}
	return model.ConsoleEventPosition{Epoch: n.events.epoch, Seq: n.events.newest(access.types)}, access
}

// consoleAnnouncer keeps the gateway's copy of the console position current. It
// is best effort: the gateway forgets it with the connection, and a position
// tells the browser when to read, never what.
type consoleAnnouncer struct {
	position func() (model.ConsoleEventPosition, eventAccess)
	send     func(context.Context, model.ConsoleEventPosition) error
	session  func() uint64 // Changes with each gateway connection.

	interval, repeat time.Duration
	wake             chan struct{}
}

// signal looks at the position again. It never blocks.
func (a *consoleAnnouncer) signal() {
	if a == nil {
		return
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *consoleAnnouncer) run(ctx context.Context) {
	var sent model.ConsoleEventPosition
	var sentSession uint64
	var due time.Time // When to repeat what the gateway should already have.
	for {
		session := a.session()
		position, access := a.position()
		if position != sent || session != sentSession || !time.Now().Before(due) {
			sendCtx, cancel := context.WithTimeout(ctx, consolePositionTimeout)
			err := a.send(sendCtx, position)
			cancel()
			if err != nil {
				slog.Debug("announce console events", "error", err)
			}
			// A failed write ends with a new connection, which signals again. If
			// not, the repetition covers it.
			sent, sentSession, due = position, session, time.Now().Add(a.repeat)
			if !sleepFor(ctx, a.interval) {
				return
			}
		}
		wait := time.Until(due)
		if !access.expires.IsZero() {
			wait = min(wait, time.Until(access.expires)+time.Millisecond)
		}
		timer := time.NewTimer(max(wait, 0))
		select {
		case <-ctx.Done():
		case <-a.wake:
		case <-access.changed:
		case <-timer.C:
		}
		timer.Stop()
		if ctx.Err() != nil {
			return
		}
	}
}

func sleepFor(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
