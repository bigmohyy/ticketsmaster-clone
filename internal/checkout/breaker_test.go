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
func stuckRedis(t *testing.T) *cache.Redis {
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
	c, err := cache.NewRedis("redis://" + ln.Addr().String() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// breakerOpenRedis is stuckRedis with its breaker opened by a first
// failure: every call returns cache.ErrSkipped at once, for 5 s.
func breakerOpenRedis(t *testing.T) *cache.Redis {
	t.Helper()
	c := stuckRedis(t)
	_, _, _ = c.Get(context.Background(), "x")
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
		s, err := NewService(NewRepository(tx), rushCache, seats, policy)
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
	skipping := breakerOpenRedis(t)
	start := time.Now()
	got := run(t, skipping, catalog.NewSectionTicketsForgetter(skipping))
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the holds with the breaker open took %s; want no cache waits", took)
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
// 1,000 due holds took over 3 minutes. With the breaker, they are all
// expired in seconds: one call waits, the rest are skipped, one probe per
// 5 s waits again. The holds are made in bulk in the test's transaction
// (rolled back with it).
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
	e := NewExpirer(NewRepository(tx), catalog.NewSectionTicketsForgetter(stuckRedis(t)))
	start := time.Now()
	result, err := e.ExpireDue(ctx)
	took := time.Since(start)
	t.Logf("%d holds expired in %s", result.Expired, took)
	if err != nil || result.Expired < n || result.Tickets < n || result.Failed != 0 {
		t.Fatalf("ExpireDue: %+v, %v; want at least %d expired", result, err, n)
	}
	if took > 20*time.Second {
		t.Errorf("%d holds took %s with the cache Redis stuck; want seconds (without the breaker: over %s)", n, took, n*200*time.Millisecond)
	}
	var left int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE event_id = $1 AND ticket_status <> 'available'`, f.eventID).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d tickets not freed, %v; want all free", left, err)
	}
	if c := strings.Count(logs.String(), "seat cache clear failed"); c < 1 || c > 3 {
		t.Errorf("%d seat clear warnings; want the throttled few", c)
	}
}
