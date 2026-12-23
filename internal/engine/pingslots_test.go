package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const slotMS = time.Millisecond

func testSlots(starts, waits int, startFor time.Duration) *pingSlots {
	return &pingSlots{make(chan struct{}, starts), make(chan struct{}, waits), startFor}
}

// queue runs the measurements one after another through slots, the way the ping buttons do; the
// returned function waits for all of them.
func queue(ctx context.Context, slots *pingSlots, measures ...func()) (wait func()) {
	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, m := range measures {
			if !slots.acquire(ctx) {
				break
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				slots.run(m)
			}()
		}
	}()
	return func() {
		<-done
		wg.Wait()
	}
}

func assertEmpty(t *testing.T, slots *pingSlots) {
	t.Helper()
	// A place given up at the very end is given up by the timer's goroutine.
	deadline := time.Now().Add(time.Second)
	for len(slots.starting)+len(slots.waiting) > 0 && time.Now().Before(deadline) {
		time.Sleep(slotMS)
	}
	if s, w := len(slots.starting), len(slots.waiting); s != 0 || w != 0 {
		t.Fatalf("places left taken: %d starting, %d waiting", s, w)
	}
}

func TestAServerThatAnswersDoesNotWaitBehindBlockedOnes(t *testing.T) {
	slots := testSlots(6, 10, 50*slotMS)
	release := make(chan struct{})
	blocked := func() { <-release }
	answered := make(chan time.Duration, 1)
	started := time.Now()
	wait := queue(context.Background(), slots,
		blocked, blocked, blocked, blocked, blocked, blocked,
		func() { answered <- time.Since(started) })
	select {
	case after := <-answered:
		if after < 40*slotMS {
			t.Fatalf("it began after %v, before any blocked one stepped aside", after)
		}
	case <-time.After(time.Second):
		t.Fatal("the server that answers is still waiting behind the blocked ones")
	}
	close(release)
	wait()
	assertEmpty(t, slots)
}

func TestNoMorePingsAtOnceThanThereArePlaces(t *testing.T) {
	slots := testSlots(6, 10, 20*slotMS)
	release := make(chan struct{})
	var now, most atomic.Int32
	blocked := func() {
		n := now.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		<-release
		now.Add(-1)
	}
	measures := make([]func(), 40)
	for i := range measures {
		measures[i] = blocked
	}
	wait := queue(context.Background(), slots, measures...)
	time.Sleep(400 * slotMS)
	if got := most.Load(); got != 16 {
		t.Fatalf("%d measurements at once, places: 6 to start and 10 to wait", got)
	}
	close(release)
	wait()
	if got := most.Load(); got != 16 {
		t.Fatalf("%d measurements at once", got)
	}
	assertEmpty(t, slots)
}

func TestWithEveryPlaceToWaitTakenASlowPingKeepsItsPlace(t *testing.T) {
	slots := testSlots(2, 1, 20*slotMS)
	release := make(chan struct{})
	var begun atomic.Int32
	blocked := func() {
		begun.Add(1)
		<-release
	}
	wait := queue(context.Background(), slots, blocked, blocked, blocked, blocked, blocked)
	time.Sleep(300 * slotMS)
	// One stepped aside and let a third begin; the other two keep the starting places.
	if got := begun.Load(); got != 3 {
		t.Fatalf("%d measurements began with 2 places to start and 1 to wait", got)
	}
	if s, w := len(slots.starting), len(slots.waiting); s != 2 || w != 1 {
		t.Fatalf("taken: %d starting, %d waiting", s, w)
	}
	close(release)
	wait()
	assertEmpty(t, slots)
}

// "Ping" pressed again: the first run is cancelled, its measurements go on (the core can't be
// interrupted) and still step aside for the new run's.
func TestACancelledRunsPingStillStepsAside(t *testing.T) {
	slots := testSlots(2, 4, 50*slotMS)
	release := make(chan struct{})
	blocked := func() { <-release }
	ctx, cancel := context.WithCancel(context.Background())
	waitOld := queue(ctx, slots, blocked, blocked, blocked, blocked, blocked, blocked, blocked, blocked)
	time.Sleep(10 * slotMS) // two have begun, the queue waits for a place
	cancel()

	answered := make(chan struct{})
	waitNew := queue(context.Background(), slots, func() { close(answered) })
	select {
	case <-answered:
	case <-time.After(time.Second):
		t.Fatal("the new run waits for the cancelled one's measurements")
	}
	close(release)
	waitOld()
	waitNew()
	assertEmpty(t, slots)
}

// Measurements that end right when they would step aside leave no place taken.
func TestNoPlaceIsLeftTakenWhenAPingEndsAsItStepsAside(t *testing.T) {
	slots := testSlots(6, 10, 5*slotMS)
	measures := make([]func(), 300)
	for i := range measures {
		took := time.Duration(4+i%3)*slotMS + time.Duration(i%7)*100*time.Microsecond
		measures[i] = func() { time.Sleep(took) }
	}
	queue(context.Background(), slots, measures...)()
	assertEmpty(t, slots)
}

// A place taken for a server that turned out to need no ping goes back.
func TestAPlaceNotUsedIsGivenBack(t *testing.T) {
	slots := testSlots(1, 1, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !slots.acquire(ctx) {
		t.Fatal("no place in an empty queue")
	}
	slots.release()
	if !slots.acquire(ctx) {
		t.Fatal("the place was not given back")
	}
	cancel()
	if slots.acquire(ctx) {
		t.Fatal("a place in a full queue after the run was cancelled")
	}
	slots.release()
	assertEmpty(t, slots)
}
