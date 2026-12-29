package checkout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

// stuckRedis returns a real cache client for a Redis that accepts
// connections and never answers: each call waits its full deadline
// (200 ms) to fail, the slow kind of outage.
func stuckRedis(t *testing.T, opts ...cache.Option) *cache.Redis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(io.Discard, conn) }()
		}
	}()
	c, err := cache.NewRedis("redis://"+ln.Addr().String()+"/0", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// breakerOpenRedis is stuckRedis with its breaker opened by its first
// failures: every call returns cache.ErrSkipped at once, for 5 s.
func breakerOpenRedis(t *testing.T) *cache.Redis {
	t.Helper()
	// A frozen breaker clock: the three failures below must land within
	// its 1 s window, which a loaded machine stretched past (the flaky
	// tests' round, 2026-12-29); frozen, it also never cools down.
	frozen := time.Now()
	c := stuckRedis(t, cache.WithBreakerClock(func() time.Time { return frozen }))
	for range 3 { // three failures within a second open it
		_, _, _ = c.Get(context.Background(), "x")
	}
	if _, _, err := c.Get(context.Background(), "x"); !errors.Is(err, cache.ErrSkipped) {
		t.Fatalf("the breaker isn't open: %v", err)
	}
	return c
}

// warning matches a WARN line's message.
var warning = regexp.MustCompile(`level=WARN msg="([^"]*)"`)

// With the cache's breaker open, holds behave exactly as with the cache
// failing every call (today's behavior, the fakes failing): the rush
// flag's read falls back to the time rule, the count writes no flag, the
// seat clears fail; every hold, change and release still succeeds, and the
// same warnings are logged (each kind once per 10 s).
func TestHoldsWithTheCacheBreakerOpen(t *testing.T) {
	type outcome struct {
		Rush      []bool
		TermsRush bool
		Length    time.Duration
		Released  error
		Warnings  []string
	}
	run := func(t *testing.T, rushCache RushCache, seats SeatCache) outcome {
		logs := captureLogs(t)
		tx := testTx(t)
		ctx := context.Background()
		f := newFixture(t, tx, 3)
		policy := testPolicy
		policy.RushRate = 1
		s, err := NewService(NewRepository(tx), rushCache, seats, newPresaleStore(), policy)
		if err != nil {
			t.Fatal(err)
		}
		var o outcome
		var last Hold
		for i := range 2 {
			h, err := s.CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "fan"+itoa(int64(i))), EventID: f.eventID, TicketIDs: f.tickets[i : i+1]})
			if err != nil {
				t.Fatalf("POST %d: %v", i+1, err)
			}
			o.Rush, last = append(o.Rush, h.Rush), h
		}
		if o.TermsRush, o.Length, err = s.HoldTerms(ctx, f.eventID); err != nil {
			t.Fatalf("HoldTerms: %v", err)
		}
		var owner int64
		if err := tx.QueryRow(ctx, `SELECT user_id FROM holds WHERE hold_id = $1`, last.ID).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		o.Released = s.ReleaseHold(ctx, owner, last.ID)
		for _, m := range warning.FindAllStringSubmatch(logs.String(), -1) {
			o.Warnings = append(o.Warnings, m[1])
		}
		return o
	}

	down := errors.New("redis down")
	want := run(t, &fakeRushCache{err: down}, &fakeSeatCache{err: down})
	// Only the cache calls are timed: the holds' Postgres work around them
	// takes seconds on a machine running the whole suite (the flaky tests'
	// round, 2026-12-29: the whole run was timed, and passed 2 s there).
	skipping := &timedCache{next: breakerOpenRedis(t)}
	got := run(t, skipping, catalog.NewSectionTicketsForgetter(skipping))
	if skipping.calls == 0 || skipping.waited > 500*time.Millisecond {
		t.Errorf("%d cache calls waited %s in all with the breaker open; want calls, skipped at once", skipping.calls, skipping.waited)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("with the breaker open:\n%+v\nwith the cache failing:\n%+v", got, want)
	}
	if len(want.Warnings) != 3 || want.TermsRush || want.Released != nil {
		t.Errorf("the reference itself: %+v; want 3 warnings (flag read, count, seat clear), no rush, the release done", want)
	}
}

// The problem the breaker solves (decided 2026-12-08): with the cache
// Redis stuck, each expired hold's seat clear used to wait its 200 ms, so
// 1,000 due holds took over 3 minutes. With the breaker, only the calls
// that open it (3) and one probe per 5 s cool-down wait; the rest are
// skipped. Counted, not just timed: how long Postgres takes per hold
// varies with the machine (6 to 20 ms here), what the breaker controls is
// how many clears wait, and how long they waited in all, not the run's
// time, which is mostly Postgres's (2 minutes on a machine running the
// whole suite: the flaky tests' round, 2026-12-29). The holds are made in
// bulk in the test's transaction (rolled back with it).
func TestExpiryWithTheCacheRedisStuck(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	const n = 1000
	f := newFixture(t, tx, n)
	exec(t, tx, fmt.Sprintf(`
INSERT INTO users (email, password_hash, first_name, last_name)
  SELECT '%[1]s-bulk' || i || '@test.invalid', 'x', 'Test', 'Bulk' FROM generate_series(1, %[2]d) i;
INSERT INTO holds (user_id, event_id, expires_at)
  SELECT user_id, %[3]d, now() - interval '1 second' FROM users WHERE email LIKE '%[1]s-bulk%%';
UPDATE tickets t SET hold_id = h.hold_id, ticket_status = 'held', held_price = 50.00
  FROM (SELECT hold_id, row_number() OVER (ORDER BY hold_id) rn FROM holds WHERE event_id = %[3]d) h,
       (SELECT ticket_id, row_number() OVER (ORDER BY ticket_id) rn FROM tickets WHERE event_id = %[3]d) k
  WHERE h.rn = k.rn AND t.ticket_id = k.ticket_id;`, f.tag, n, f.eventID))

	logs := captureLogs(t)
	seats := &timedSeatCache{next: catalog.NewSectionTicketsForgetter(stuckRedis(t))}
	e := mustExpirer(NewRepository(tx), seats)
	start := time.Now()
	result, err := e.ExpireDue(ctx)
	took := time.Since(start)
	t.Logf("%d holds expired in %s; %d of %d seat clears waited for Redis, %s in all", result.Expired, took, seats.slow, seats.calls, seats.waited)
	if err != nil || result.Expired < n || result.Tickets < n || result.Failed != 0 {
		t.Fatalf("ExpireDue: %+v, %v; want at least %d expired", result, err, n)
	}
	if most := 3 + int(took/(5*time.Second)) + 1; seats.slow > most {
		t.Errorf("%d seat clears waited for the stuck Redis in %s; want at most %d (3 to open it, one probe per 5 s)", seats.slow, took, most)
	}
	if without := n * 200 * time.Millisecond; seats.waited > without/10 {
		t.Errorf("the seat clears waited %s in all with the cache Redis stuck; want under %s (without the breaker: over %s)", seats.waited, without/10, without)
	}
	var left int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE event_id = $1 AND ticket_status <> 'available'`, f.eventID).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d tickets not freed, %v; want all free", left, err)
	}
	if c, most := strings.Count(logs.String(), "seat cache clear failed"), 1+int(took/(10*time.Second)); c < 1 || c > most {
		t.Errorf("%d seat clear warnings in %s; want 1 to %d (one per 10 s)", c, took, most)
	}
}

// timedCache passes every call to next (the rush flag, the count, the
// seat clears) and adds up how long they took.
type timedCache struct {
	next   *cache.Redis
	calls  int
	waited time.Duration
}

func (c *timedCache) time(start time.Time) {
	c.calls++
	c.waited += time.Since(start)
}

func (c *timedCache) CountDistinct(ctx context.Context, key, member string, ttl time.Duration, flagKey string) (int64, time.Duration, bool, error) {
	defer c.time(time.Now())
	return c.next.CountDistinct(ctx, key, member, ttl, flagKey)
}

func (c *timedCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	defer c.time(time.Now())
	return c.next.Get(ctx, key)
}

func (c *timedCache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	defer c.time(time.Now())
	return c.next.Set(ctx, key, value, ttl)
}

func (c *timedCache) Delete(ctx context.Context, keys ...string) error {
	defer c.time(time.Now())
	return c.next.Delete(ctx, keys...)
}

// timedSeatCache passes clears to next and counts those that waited (100 ms
// or more: a call that reached the stuck Redis).
type timedSeatCache struct {
	next        SeatCache
	calls, slow int
	waited      time.Duration // all the clears' time
}

func (c *timedSeatCache) ForgetSectionTickets(ctx context.Context, eventID int64, sectionIDs []int64) error {
	start := time.Now()
	err := c.next.ForgetSectionTickets(ctx, eventID, sectionIDs)
	c.calls++
	took := time.Since(start)
	c.waited += took
	if took >= 100*time.Millisecond {
		c.slow++
	}
	return err
}
