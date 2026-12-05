package transport

import (
	"context"

	"github.com/koltyakov/control/internal/consoleevents"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
)

// EventHints reports whether the last authenticated gateway fans out event
// hints. A client receives them only when Config.EventHints is also set.
func (p *Peer) EventHints() bool { return p.eventHints.Load() }

// EventsConnected signals like GatewayConnected, on a channel reserved for one
// event consumer: hints sent while disconnected are lost, so it reconciles and
// announces its own events again. Unread signals coalesce.
func (p *Peer) EventsConnected() <-chan struct{} { return p.eventsConnected }

// SetEventHintHandler receives hints from other nodes of the fleet. Configure
// it before Start. source is the gateway-authenticated stable node ID. Calls
// run concurrently, may arrive out of order, and are dropped when too many are
// still running, so the handler should only record the hint and return.
func (p *Peer) SetEventHintHandler(handler func(source string, hint model.EventHint)) {
	p.eventHint = handler
}

// AnnounceEvents tells the fleet that this node has new events. It does nothing
// for a client or a gateway without hint support, which would close the
// connection. It waits for the write, and fails while disconnected; callers
// announce again after EventsConnected instead of retrying.
func (p *Peer) AnnounceEvents(ctx context.Context, hint model.EventHint) error {
	// Take the connection before checking support. Support is stored before a
	// new connection is published, so this pair cannot send to an older gateway
	// that replaced the one that advertised hints.
	ws := p.gatewayWS.Load()
	if p.cfg.Client || !p.eventHints.Load() {
		return nil
	}
	data, err := model.EncodeEventHint(hint)
	if err != nil {
		return err
	}
	return p.sendOn(ctx, ws, &protocol.Packet{Kind: model.EventHintKind, Data: data})
}

// AnnounceConsoleEvents tells the gateway where this node's console shares
// stand. Like AnnounceEvents it does nothing for a gateway without support.
func (p *Peer) AnnounceConsoleEvents(ctx context.Context, position model.ConsoleEventPosition) error {
	ws := p.gatewayWS.Load()
	if p.cfg.Client || p.consoleEvents == nil || !p.consoleReads.Load() {
		return nil
	}
	return p.sendOn(ctx, ws, &protocol.Packet{Kind: consoleevents.PositionKind, Data: model.JSON(position)})
}

func (p *Peer) receiveEventHint(msg *protocol.Packet) {
	if p.eventHint == nil || msg.From == "" || msg.From == update.GatewaySender || msg.From == p.cfg.Identity.ID || len(msg.Data) > model.MaxEventHintBytes {
		return
	}
	p.runBounded(p.eventHintSlots, func() {
		if hint, err := model.DecodeEventHint(msg.Data); err == nil {
			p.eventHint(msg.From, hint)
		}
	})
}
