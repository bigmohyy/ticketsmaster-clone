package catalog

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// countingEvents is an EventReader that counts its loads per event, runs
// during (if set) inside each load, blocks each load until unblock is
// closed when unblock isn't nil (counting the loads cancelled meanwhile),
// fails while err is set, and panics while panics is set.
type countingEvents struct {
	mu        sync.Mutex
	loads     map[int64]int
	cancelled int
	during    func()
	unblock   chan struct{}
	err       error
	panics    bool
}

func (c *countingEvents) EventData(ctx context.Context, eventID int64) (EventData, error) {
	c.mu.Lock()
	if c.loads == nil {
		c.loads = map[int64]int{}
	}
	c.loads[eventID]++
	err, panics, unblock, during := c.err, c.panics, c.unblock, c.during
	c.mu.Unlock()
	if panics {
		panic("boom")
	}
	if during != nil {
		during()
	}
	if unblock != nil {
		select {
		case <-unblock:
		case <-ctx.Done():
			c.mu.Lock()
			c.cancelled++
			c.mu.Unlock()
			return EventData{}, ctx.Err()
		}
	}
	if err != nil {
		return EventData{}, err
	}
	return EventData{Event: Event{ID: eventID, Name: "Event"}}, nil
}

func (c *countingEvents) count(eventID int64) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loads[eventID]
}

func (c *countingEvents) cancelledLoads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancelled
}

// waitFor polls cond for up to a second.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// microClock is a clock the test moves by hand.
type microClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *microClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *microClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newMicroTest(next EventReader) (*EventMicroCache, *microClock) {
	clock := &microClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	return NewEventMicroCache(next, EventMicroCacheTTL, clock.now), clock
}

// The event page's data is loaded once per second per event, however many
// requests arrive; each event has its own entry.
func TestEventMicroCacheLoadsOncePerSecond(t *testing.T) {
	events := &countingEvents{}
	c, clock := newMicroTest(events)

	for range 100 {
		if got, err := c.EventData(context.Background(), 1); err != nil || got.Event.ID != 1 {
			t.Fatalf("EventData = %+v, %v", got.Event, err)
		}
	}
	if _, err := c.EventData(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if events.count(1) != 1 || events.count(2) != 1 {
		t.Errorf("loads: event 1 %d, event 2 %d; want 1 each", events.count(1), events.count(2))
	}

	clock.advance(EventMicroCacheTTL - time.Nanosecond)
	_, _ = c.EventData(context.Background(), 1)
	if n := events.count(1); n != 1 {
		t.Errorf("just before the second is up: %d loads, want still 1", n)
	}
	clock.advance(time.Nanosecond)
	_, _ = c.EventData(context.Background(), 1)
	if n := events.count(1); n != 2 {
		t.Errorf("after the second: %d loads, want 2", n)
	}
}

// Requests arriving while a load runs wait for that same load (stampede
// protection). The first request leaving doesn't fail the others: the load
// isn't tied to its cancellation.
func TestEventMicroCacheSharesOneLoad(t *testing.T) {
	events := &countingEvents{unblock: make(chan struct{})}
	c, _ := newMicroTest(events)

	leaving, leave := context.WithCancel(context.Background())
	first := make(chan error)
	go func() {
		_, err := c.EventData(leaving, 1)
		first <- err
	}()
	for events.count(1) == 0 {
		time.Sleep(time.Millisecond)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			_, err := c.EventData(context.Background(), 1)
			errs <- err
		})
	}
	// Let the 20 arrive while the load is still blocked: each would load on
	// its own if they didn't share it.
	time.Sleep(100 * time.Millisecond)
	leave()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("the request that left: %v, want context.Canceled", err)
	}
	close(events.unblock)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("a waiting request: %v, want the data (the load wasn't cancelled)", err)
		}
	}
	if n := events.count(1); n != 1 {
		t.Errorf("%d loads, want 1 shared by every request", n)
	}
}

// When every request waiting for a load has left, the load is cancelled
// (found in review, 2026-11-27): requests for many events that disconnect
// at once must not leave loads holding the pool's connections. The next
// request starts a new load instead of joining the cancelled one.
func TestEventMicroCacheCancelsALoadEveryoneLeft(t *testing.T) {
	events := &countingEvents{unblock: make(chan struct{})}
	c, _ := newMicroTest(events)

	var leaves []context.CancelFunc
	errs := make(chan error, 2)
	for range 2 {
		ctx, leave := context.WithCancel(context.Background())
		leaves = append(leaves, leave)
		go func() {
			_, err := c.EventData(ctx, 1)
			errs <- err
		}()
	}
	waitFor(t, "both requests to wait", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		e := c.entries[1]
		return e != nil && e.waiters == 2
	})

	leaves[0]()
	<-errs
	time.Sleep(20 * time.Millisecond)
	if n := events.cancelledLoads(); n != 0 {
		t.Fatalf("the load was cancelled while a request still waited for it")
	}
	leaves[1]()
	<-errs
	waitFor(t, "the load to be cancelled", func() bool { return events.cancelledLoads() == 1 })

	close(events.unblock)
	if _, err := c.EventData(context.Background(), 1); err != nil {
		t.Fatalf("the next request: %v, want a new load's data", err)
	}
	if n := events.count(1); n != 2 {
		t.Errorf("%d loads, want 2: the cancelled one and a new one", n)
	}
}

// A request that has already ended starts no load.
func TestEventMicroCacheStartsNothingForAnEndedRequest(t *testing.T) {
	events := &countingEvents{}
	c, _ := newMicroTest(events)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.EventData(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	time.Sleep(20 * time.Millisecond)
	if n := events.count(1); n != 0 || len(c.entries) != 0 {
		t.Errorf("%d loads, %d entries; want none", n, len(c.entries))
	}
}

// The data is fresh for a second from when its load started, not from when
// it finished (found in review, 2026-11-27): a slow load must not make the
// page older than a second.
func TestEventMicroCacheCountsFreshnessFromTheLoadsStart(t *testing.T) {
	events := &countingEvents{}
	c, clock := newMicroTest(events)
	events.during = func() { clock.advance(900 * time.Millisecond) } // a slow load
	if _, err := c.EventData(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	events.mu.Lock()
	events.during = nil
	events.mu.Unlock()

	clock.advance(99 * time.Millisecond) // 999ms since the load started
	_, _ = c.EventData(context.Background(), 1)
	if n := events.count(1); n != 1 {
		t.Fatalf("999ms after the load started: %d loads, want still 1", n)
	}
	clock.advance(time.Millisecond) // a second since it started, 100ms since it ended
	_, _ = c.EventData(context.Background(), 1)
	if n := events.count(1); n != 2 {
		t.Errorf("a second after the load started: %d loads, want 2 (the data is a second old)", n)
	}
}

// A load that runs past its own limit gives every waiting request a 503
// timeout with Retry-After (decided 2026-11-27, after review), not the
// generic 500 a failing dependency gets.
func TestEventMicroCacheLoadTimeoutIsA503ForEveryWaiter(t *testing.T) {
	events := &countingEvents{unblock: make(chan struct{})} // never unblocked
	c, _ := newMicroTest(events)
	c.loadTimeout = 50 * time.Millisecond

	errs := make(chan error, 5)
	for range 5 {
		go func() {
			_, err := c.EventData(context.Background(), 1)
			errs <- err
		}()
	}
	for range 5 {
		err := <-errs
		e, ok := apperr.As(err)
		if !ok || e.Kind != apperr.KindUnavailable || e.Code != "timeout" || e.RetryAfter != eventLoadRetryAfter {
			t.Fatalf("err = %v, want 503 timeout with Retry-After %s", err, eventLoadRetryAfter)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want the deadline kept as its cause", err)
		}
	}
	if n := events.count(1); n != 1 {
		t.Errorf("%d loads, want 1 shared", n)
	}
}

// Errors are never kept: the next request loads again, and once the
// database answers, the data is kept as usual.
func TestEventMicroCacheKeepsNoErrors(t *testing.T) {
	events := &countingEvents{err: errEventNotFound}
	c, _ := newMicroTest(events)

	for range 3 {
		if _, err := c.EventData(context.Background(), 1); !errors.Is(err, errEventNotFound) {
			t.Fatalf("err = %v, want errEventNotFound", err)
		}
	}
	if n := events.count(1); n != 3 {
		t.Errorf("%d loads for 3 requests to an event that failed, want 3", n)
	}
	events.mu.Lock()
	events.err = nil
	events.mu.Unlock()
	for range 3 {
		if _, err := c.EventData(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if n := events.count(1); n != 4 {
		t.Errorf("%d loads, want 4: one more, then kept", n)
	}
}

// A panic in the reader becomes an error, not a crash: the load runs on its
// own goroutine, which the Recover middleware can't protect.
func TestEventMicroCacheSurvivesAPanic(t *testing.T) {
	events := &countingEvents{panics: true}
	c, _ := newMicroTest(events)
	if _, err := c.EventData(context.Background(), 1); err == nil {
		t.Fatal("no error from a load that panicked")
	}
	if len(c.entries) != 0 {
		t.Errorf("%d entries kept after a panic, want none", len(c.entries))
	}
}

// When the cache is full of fresh entries, a new event is still served,
// only not kept; once entries expire, they are swept to make room.
// The sweep removes expired entries, and keeps fresh ones and a load still
// running (found in review, 2026-11-27: before it, expired entries stayed
// until the cache was full).
func TestEventMicroCacheSweepRemovesExpiredEntries(t *testing.T) {
	events := &countingEvents{}
	c, clock := newMicroTest(events)
	for id := int64(1); id <= 3; id++ {
		if _, err := c.EventData(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	clock.advance(EventMicroCacheTTL)
	if _, err := c.EventData(context.Background(), 4); err != nil { // fresh
		t.Fatal(err)
	}
	slow := &countingEvents{unblock: make(chan struct{})}
	c.next = slow
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _, _ = c.EventData(ctx, 5) }() // a load still running
	waitFor(t, "the load to start", func() bool { return slow.count(5) == 1 })

	c.sweep()

	c.mu.Lock()
	_, kept4 := c.entries[4]
	_, kept5 := c.entries[5]
	n := len(c.entries)
	c.mu.Unlock()
	if n != 2 || !kept4 || !kept5 {
		t.Errorf("%d entries after the sweep (fresh kept: %v, running kept: %v); want only the fresh one and the running load", n, kept4, kept5)
	}
	close(slow.unblock)
}

// RunCleanup sweeps on its interval and stops with its context.
func TestEventMicroCacheRunCleanup(t *testing.T) {
	c, clock := newMicroTest(&countingEvents{})
	if _, err := c.EventData(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	clock.advance(EventMicroCacheTTL)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { c.RunCleanup(ctx, time.Millisecond); close(stopped) }()
	waitFor(t, "the sweep", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.entries) == 0
	})
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("RunCleanup didn't stop when its context ended")
	}
}

func TestEventMicroCacheStaysBounded(t *testing.T) {
	events := &countingEvents{}
	c, clock := newMicroTest(events)
	for id := int64(1); id <= maxMicroCachedEvents; id++ {
		if _, err := c.EventData(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}

	extra := int64(maxMicroCachedEvents + 1)
	for range 2 {
		if got, err := c.EventData(context.Background(), extra); err != nil || got.Event.ID != extra {
			t.Fatalf("an event past the bound: %+v, %v; want it served", got.Event, err)
		}
	}
	if n := events.count(extra); n != 2 || len(c.entries) != maxMicroCachedEvents {
		t.Errorf("%d loads, %d entries; want 2 loads (not kept) and the bound", n, len(c.entries))
	}

	clock.advance(EventMicroCacheTTL)
	if _, err := c.EventData(context.Background(), extra); err != nil {
		t.Fatal(err)
	}
	if len(c.entries) != 1 {
		t.Errorf("%d entries after the others expired, want only the new one", len(c.entries))
	}
}
