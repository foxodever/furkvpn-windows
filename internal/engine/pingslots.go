package engine

import (
	"context"
	"sync"
	"time"
)

// pingSlots is the queue of the ping buttons. Six measurements start at a time, as they always
// did. One that has no answer after a second (a blocked server takes the whole timeout, 5 seconds)
// moves to one of ten waiting places and lets the next one start: before, it kept its place, and
// with a dozen such servers in a subscription the ones after them waited 20 seconds for their turn
// to show 80 ms. With every waiting place taken, a slow measurement keeps its starting place, the
// way it used to be.
//
// The move is timed by the measurement itself, not by the run that queued it: a measurement goes
// on after its run is cancelled (the core can't be interrupted) and must not hold up the run that
// replaced it either.
type pingSlots struct {
	starting, waiting chan struct{}
	startFor          time.Duration
}

func newPingSlots() *pingSlots {
	return &pingSlots{make(chan struct{}, 6), make(chan struct{}, 10), time.Second}
}

// acquire takes a starting place; false when ctx ended first.
func (p *pingSlots) acquire(ctx context.Context) bool {
	select {
	case p.starting <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// release gives back a starting place taken by acquire and not passed to run.
func (p *pingSlots) release() { <-p.starting }

// run does measure in the starting place taken by acquire and frees the place it holds at the end.
func (p *pingSlots) run(measure func()) {
	var mu sync.Mutex
	held := p.starting
	aside := time.AfterFunc(p.startFor, func() {
		select {
		case p.waiting <- struct{}{}:
		default:
			return // no waiting place: it keeps its starting one
		}
		mu.Lock()
		moved := held == p.starting
		if moved {
			held = p.waiting
		}
		mu.Unlock()
		if moved {
			<-p.starting
		} else {
			<-p.waiting // it finished meanwhile
		}
	})
	defer func() {
		aside.Stop()
		mu.Lock()
		place := held
		held = nil
		mu.Unlock()
		<-place
	}()
	measure()
}
