package control

import (
	"context"
	"sync/atomic"
)

// Gate bounds how many turns run at once across the sessions that share it.
// A turn past the bound waits for a free place, or, with Refuse, is not
// started at all and its message is refused.
type Gate struct {
	slots   chan struct{}
	refuse  bool
	waiting atomic.Int64
}

// NewGate is a gate for n turns at once (n < 1 means 1).
func NewGate(n int, refuse bool) *Gate {
	return &Gate{slots: make(chan struct{}, max(n, 1)), refuse: refuse}
}

// Size is how many turns may run at once.
func (g *Gate) Size() int { return cap(g.slots) }

// Running is how many turns hold a place.
func (g *Gate) Running() int { return len(g.slots) }

// Waiting is how many turns wait for a place.
func (g *Gate) Waiting() int { return int(g.waiting.Load()) }

func (g *Gate) try() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g *Gate) acquire(ctx context.Context) error {
	if g.try() {
		return nil
	}
	g.waiting.Add(1)
	defer g.waiting.Add(-1)
	select {
	case g.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *Gate) release() { <-g.slots }

// Options are the bounds a session works within; the zero value bounds nothing.
type Options struct {
	// Gate, when set, is shared by the sessions whose turns it bounds.
	Gate *Gate
	// Queue is how many messages may wait while the model works (0: no bound).
	Queue int
	// Seq is the number the session's events continue after: the last one a
	// previous opening of the same session gave, so a stream that reconnects
	// with an older Last-Event-ID sees a gap instead of new events taken for
	// the ones it missed.
	Seq int64
}
