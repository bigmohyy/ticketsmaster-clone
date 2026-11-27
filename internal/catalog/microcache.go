package catalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// EventMicroCacheTTL is how long the event page's data is reused (decided
// 2026-11-27, after review): one second. The event page is the busiest page
// of an on-sale, and its data comes from five queries, one of which counts
// every ticket of the event. With the data reused for a second, each server
// runs them about once a second per event, however many fans load the
// page. The stock shown is then at most a second old, which is fine for a
// page view: holding a ticket always checks for real.
const EventMicroCacheTTL = time.Second

// eventLoadTimeout bounds one load of an event's data. The load runs apart
// from the request that started it (see EventMicroCache), so it needs a
// limit of its own; the request timeout (REQUEST_TIMEOUT, 10s) still bounds
// how long each request waits for it.
const eventLoadTimeout = 5 * time.Second

// eventLoadRetryAfter is the Retry-After of errEventLoadTimeout.
const eventLoadRetryAfter = time.Second

// errEventLoadTimeout is the answer when a load runs past eventLoadTimeout
// (decided 2026-11-27, after review): 503 timeout with Retry-After, like a
// request that ran out of its own time, logged at WARN. Without it, the
// load's own deadline isn't the request's, so WriteError would take it for
// a failing dependency: a 500, logged at ERROR, for what is a slow moment.
var errEventLoadTimeout = apperr.Unavailable("timeout", "The request took too long. Please try again.", eventLoadRetryAfter)

// maxMicroCachedEvents bounds how many events the micro-cache holds. Only
// events that loaded without error are kept, each for a second, so this is
// reached only if a very large number of real events is viewed within the
// same second; past it, expired entries are swept, and while it is still
// full, new events are served without being kept. Expired entries are also
// swept every minute by RunCleanup, so the memory of events viewed once
// doesn't stay until the bound is reached (found in review, 2026-11-27).
const maxMicroCachedEvents = 10_000

// EventMicroCache is an EventReader that keeps each event's data in this
// server's memory for ttl, in front of another EventReader (the
// repository). The whole EventData is kept, not just the stock counts
// (decided 2026-11-27), so the five queries run together, in their one
// snapshot (Repository.EventData), and the page stays one moment.
//
// When an event's data is missing or expired, the first request loads it
// and every request for the same event arriving meanwhile waits for that
// same load, so a burst at the moment an entry expires runs the queries once
// (stampede protection). The load runs with the first request's values but
// not its cancellation (and eventLoadTimeout), so a first request that goes
// away doesn't fail the others; each request still stops waiting when its
// own context ends. When the last waiting request has gone, the load is
// cancelled (found in review, 2026-11-27): otherwise requests for many
// events that disconnect at once would leave their loads running, each
// holding one of the pool's connections, unseen by the in-progress cap.
//
// The data is fresh for ttl from the moment its load started, not from when
// it finished, so it is never more than ttl old however slow the load was
// (found in review, 2026-11-27). Errors are never kept: the requests already
// waiting get the error, and the next one loads again. Callers must not
// modify the EventData they get: it is shared by every request within the
// second.
type EventMicroCache struct {
	next        EventReader
	ttl         time.Duration
	now         func() time.Time
	loadTimeout time.Duration // eventLoadTimeout; shorter in tests

	mu      sync.Mutex
	entries map[int64]*eventEntry
}

// eventEntry is one event's data, or its load in progress.
type eventEntry struct {
	done    chan struct{}      // closed when the load has ended
	cancel  context.CancelFunc // stops the load
	started time.Time          // when the load started: the data's age counts from here
	waiters int                // requests waiting for the load; guarded by EventMicroCache.mu
	data    EventData          // set before done is closed
	err     error              // set before done is closed
	expires time.Time          // set before done is closed; only for loads without error
}

// NewEventMicroCache returns an EventMicroCache in front of next that keeps
// each event's data for ttl. now is the clock (time.Now, or a fake in tests).
func NewEventMicroCache(next EventReader, ttl time.Duration, now func() time.Time) *EventMicroCache {
	return &EventMicroCache{next: next, ttl: ttl, now: now, loadTimeout: eventLoadTimeout, entries: map[int64]*eventEntry{}}
}

// EventData returns the event's data from memory while it is fresh, or
// waits for a load (starting one if none is running). A request that has
// already ended starts nothing.
func (c *EventMicroCache) EventData(ctx context.Context, eventID int64) (EventData, error) {
	if err := ctx.Err(); err != nil {
		return EventData{}, err
	}
	c.mu.Lock()
	e, ok := c.entries[eventID]
	if ok && isDone(e) {
		if c.now().Before(e.expires) {
			c.mu.Unlock()
			return e.data, e.err
		}
		ok = false // expired
	}
	if !ok {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.loadTimeout)
		e = &eventEntry{done: make(chan struct{}), cancel: cancel, started: c.now()}
		c.store(eventID, e)
		go c.load(loadCtx, eventID, e)
	}
	e.waiters++
	c.mu.Unlock()

	select {
	case <-e.done:
		return e.data, e.err
	case <-ctx.Done():
		c.leave(eventID, e)
		return EventData{}, ctx.Err()
	}
}

// leave is a request that stopped waiting for e's load. The last one to
// leave cancels the load and removes the entry, so the next request starts
// a new load instead of joining the cancelled one.
func (c *EventMicroCache) leave(eventID int64, e *eventEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e.waiters--
	if e.waiters > 0 || isDone(e) {
		return
	}
	e.cancel()
	if c.entries[eventID] == e {
		delete(c.entries, eventID)
	}
}

// store puts e under eventID, unless the cache is full of fresh entries;
// it then still serves the load to the requests waiting on e, without
// keeping it. Called with mu held.
func (c *EventMicroCache) store(eventID int64, e *eventEntry) {
	if _, replacing := c.entries[eventID]; !replacing && len(c.entries) >= maxMicroCachedEvents {
		c.sweepLocked()
		if len(c.entries) >= maxMicroCachedEvents {
			return
		}
	}
	c.entries[eventID] = e
}

// RunCleanup removes expired entries every interval, until ctx is
// cancelled. Start it alongside the cache (main does, every minute).
func (c *EventMicroCache) RunCleanup(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.sweep()
		}
	}
}

// sweep removes the entries whose data has expired.
func (c *EventMicroCache) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked()
}

// sweepLocked removes the entries whose data has expired. A load still
// running is never removed: requests are waiting for it. Called with mu
// held.
func (c *EventMicroCache) sweepLocked() {
	now := c.now()
	for id, e := range c.entries {
		if isDone(e) && !now.Before(e.expires) {
			delete(c.entries, id)
		}
	}
}

// load reads the event from next, stores the result in e and closes done.
// A failed load is removed, so the next request tries again. A load that
// ran past its own limit gives every waiting request errEventLoadTimeout,
// with the deadline as its cause. A panic in
// next becomes an error for the waiting requests, which the handler logs
// like any other: this goroutine isn't a request's, so the Recover
// middleware can't catch it, and an uncaught panic would crash the API.
func (c *EventMicroCache) load(ctx context.Context, eventID int64, e *eventEntry) {
	defer e.cancel()
	defer func() {
		if v := recover(); v != nil {
			e.err = fmt.Errorf("load event %d: panic: %v", eventID, v)
		}
		c.mu.Lock()
		if e.err == nil {
			e.expires = e.started.Add(c.ttl)
		} else if c.entries[eventID] == e {
			delete(c.entries, eventID)
		}
		c.mu.Unlock()
		close(e.done)
	}()
	e.data, e.err = c.next.EventData(ctx, eventID)
	if e.err != nil && errors.Is(e.err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// The load's own limit (its context only ends by it, or by cancel
		// once everyone has left, which is Canceled).
		e.err = errEventLoadTimeout.WithCause(e.err)
	}
}

// isDone reports whether e's load has ended.
func isDone(e *eventEntry) bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}
