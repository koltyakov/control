package transport

import (
	"context"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// placementViewTTL bounds how long selections share one view of the fleet.
const placementViewTTL = 5 * time.Second

type placementViewKey struct{}

// placementView is what one plan resolution read from the gateway. Selections
// still filter, score and break ties independently.
type placementView struct {
	mu       sync.Mutex
	peer     *Peer
	read     time.Time
	nodes    []model.Node
	health   map[string]model.NodeActivitySnapshot
	measured bool
}

// WithPlacementView lets the selections made with the returned context share
// one directory and health read. Use it for one operation that selects
// repeatedly, never for a context that outlives it.
func WithPlacementView(ctx context.Context) context.Context {
	return context.WithValue(ctx, placementViewKey{}, &placementView{})
}

// view returns the context's view locked, or nil.
func (p *Peer) view(ctx context.Context) *placementView {
	v, _ := ctx.Value(placementViewKey{}).(*placementView)
	if v == nil {
		return nil
	}
	v.mu.Lock()
	if v.peer != p || time.Since(v.read) > placementViewTTL {
		v.peer, v.read, v.nodes, v.health, v.measured = p, time.Time{}, nil, nil, false
	}
	return v
}

func (p *Peer) selectNodes(ctx context.Context) ([]model.Node, error) {
	v := p.view(ctx)
	if v == nil {
		return p.Nodes(ctx)
	}
	defer v.mu.Unlock()
	if v.read.IsZero() {
		started := time.Now()
		nodes, err := p.Nodes(ctx)
		if err != nil {
			return nil, err // Not kept: the next selection asks again.
		}
		v.nodes, v.read = nodes, started
	}
	return v.nodes, nil
}

func (p *Peer) selectHealth(ctx context.Context) map[string]model.NodeActivitySnapshot {
	v := p.view(ctx)
	if v == nil {
		return p.placementHealth(ctx)
	}
	defer v.mu.Unlock()
	if !v.measured {
		v.health = p.placementHealth(ctx)
		v.measured = v.health != nil
	}
	return v.health
}
