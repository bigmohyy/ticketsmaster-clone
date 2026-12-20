package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seatClear is one ForgetSectionTickets call.
type seatClear struct {
	eventID  int64
	sections []int64 // sorted, each once
}

// fakeSeatCache records what it was asked to clear, or fails with err.
// Like the real one, it refuses a context that has ended.
type fakeSeatCache struct {
	err error

	mu     sync.Mutex
	clears []seatClear
}

func (c *fakeSeatCache) ForgetSectionTickets(ctx context.Context, eventID int64, sectionIDs []int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clears = append(c.clears, seatClear{eventID, slices.Compact(slices.Sorted(slices.Values(sectionIDs)))})
	return c.err
}

// take returns the clears so far and forgets them.
func (c *fakeSeatCache) take() []seatClear {
	c.mu.Lock()
	defer c.mu.Unlock()
	clears := c.clears
	c.clears = nil
	return clears
}

// newSeatService is a holds service on conn clearing seats through seats.
func newSeatService(t *testing.T, conn Conn, seats SeatCache) *Service {
	t.Helper()
	s, err := NewService(NewRepository(conn), nil, seats, newPresaleStore(), testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// splitSections moves the seats of tickets into a new section "T" of the
// fixture's layout, and returns the sections: the fixture's "S", then "T".
func (f fixture) splitSections(t *testing.T, conn Conn, tickets []int64) (s, tSection int64) {
	t.Helper()
	ctx := context.Background()
	err := conn.QueryRow(ctx, `
WITH sec AS (
  INSERT INTO sections (layout_id, section_name) SELECT layout_id, 'T' FROM events WHERE event_id = $1
  RETURNING section_id)
UPDATE seats SET section_id = (SELECT section_id FROM sec)
WHERE seat_id IN (SELECT seat_id FROM tickets WHERE ticket_id = ANY($2))
RETURNING section_id`, f.eventID, tickets).Scan(&tSection)
	if err != nil {
		t.Fatalf("split sections: %v", err)
	}
	err = conn.QueryRow(ctx, `SELECT s.section_id FROM sections s JOIN events e USING (layout_id) WHERE e.event_id = $1 AND s.section_name = 'S'`,
		f.eventID).Scan(&s)
	if err != nil {
		t.Fatal(err)
	}
	return s, tSection
}

// Every committed change clears the sections of the tickets it claimed or
// freed, once each, after the commit (Step 4 design 4.7): POST (the stale
// hold's expiry and the claim, each its own), PATCH (claimed and freed
// together), DELETE, the PATCH that finds its hold past its expiry. What
// changes nothing, or rolls back, clears nothing.
func TestHoldChangesClearTheirSections(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 4)
	secS, secT := f.splitSections(t, tx, f.tickets[2:])
	c := &fakeSeatCache{}
	s := newSeatService(t, tx, c)
	ann, bob := f.user(t, tx, "ann"), f.user(t, tx, "bob")
	check := func(step string, want ...seatClear) {
		t.Helper()
		if got := c.take(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: cleared %v; want %v", step, got, want)
		}
	}
	e := f.eventID

	hold, err := s.CreateHold(ctx, CreateHoldInput{UserID: ann, EventID: e, TicketIDs: f.tickets[:2]})
	if err != nil {
		t.Fatal(err)
	}
	check("POST", seatClear{e, []int64{secS}})

	if _, err := s.CreateHold(ctx, CreateHoldInput{UserID: bob, EventID: e, TicketIDs: f.tickets[1:3]}); err == nil {
		t.Fatal("bob took ann's ticket")
	}
	check("a POST that rolled back")

	if _, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: ann, HoldID: hold.ID, Add: f.tickets[2:3], Remove: f.tickets[:1]}); err != nil {
		t.Fatal(err)
	}
	check("PATCH swapping S for T", seatClear{e, []int64{secS, secT}})

	if err := s.ReleaseHold(ctx, ann, hold.ID); err != nil {
		t.Fatal(err)
	}
	check("DELETE", seatClear{e, []int64{secS, secT}})
	if err := s.ReleaseHold(ctx, ann, hold.ID); err != nil {
		t.Fatal(err)
	}
	check("DELETE of an ended hold")

	// A stale hold: POST expires it (its sections), then claims (its own).
	stale, err := s.CreateHold(ctx, CreateHoldInput{UserID: bob, EventID: e, TicketIDs: f.tickets[:1]})
	if err != nil {
		t.Fatal(err)
	}
	c.take()
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, stale.ID)
	fresh, err := s.CreateHold(ctx, CreateHoldInput{UserID: bob, EventID: e, TicketIDs: f.tickets[3:]})
	if err != nil {
		t.Fatal(err)
	}
	check("POST over a stale hold", seatClear{e, []int64{secS}}, seatClear{e, []int64{secT}})

	// A PATCH finding its hold past its expiry expires it: 410, cleared.
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, fresh.ID)
	if _, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: bob, HoldID: fresh.ID, Add: f.tickets[:1]}); !errors.Is(err, errHoldExpired) {
		t.Fatalf("PATCH past expiry: %v; want 410 hold_expired", err)
	}
	check("PATCH past expiry", seatClear{e, []int64{secT}})
}

// Clearing runs apart from the request's cancellation (a fan who has gone
// doesn't leave a stale seat), and a failure never fails the change: it is
// logged at most once per 10 s, ended request or not.
func TestSeatClearFailuresAreOnlyLogged(t *testing.T) {
	logs := captureLogs(t)
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	c := &fakeSeatCache{}
	s := newSeatService(t, tx, c)
	gone, cancel := context.WithCancel(ctx)
	cancel()

	s.seats.forget(gone, f.eventID, []ticketInSection{{TicketID: 1, SectionID: 9}})
	if got := c.take(); len(got) != 1 {
		t.Errorf("cleared %v after the request ended; want the section cleared", got)
	}

	c.err = errors.New("redis down")
	for i := range 2 {
		if _, err := s.CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "fan"+itoa(int64(i))), EventID: f.eventID, TicketIDs: f.tickets[i : i+1]}); err != nil {
			t.Fatalf("POST with the seat cache failing: %v; want the hold", err)
		}
	}
	s.seats.forget(gone, f.eventID, []ticketInSection{{TicketID: 1, SectionID: 9}})
	if n := strings.Count(logs.String(), "seat cache clear failed"); n != 1 {
		t.Errorf("log %q; want one warning for three failures within 10 s", logs.String())
	}
}

// Nothing to clear sends nothing; without Redis (nil), nothing is sent at
// all.
func TestSeatForgetterSendsOnlyChanges(t *testing.T) {
	c := &fakeSeatCache{}
	newSeatForgetter(c).forget(context.Background(), 1, nil, []ticketInSection{})
	if got := c.take(); len(got) != 0 {
		t.Errorf("cleared %v; want nothing for no tickets", got)
	}
	newSeatForgetter(nil).forget(context.Background(), 1, []ticketInSection{{TicketID: 1, SectionID: 1}}) // must not panic
}

// commitWitness is a SeatCache that, when asked to clear, reads the
// statuses of tickets from another connection (the pool): only what has
// committed is visible there.
type commitWitness struct {
	pool    *pgxpool.Pool
	tickets []int64

	mu       sync.Mutex
	statuses [][]string // one read per clear
}

func (w *commitWitness) ForgetSectionTickets(ctx context.Context, _ int64, _ []int64) error {
	rows, err := w.pool.Query(ctx, `SELECT ticket_status FROM tickets WHERE ticket_id = ANY($1) ORDER BY ticket_id`, w.tickets)
	if err != nil {
		return err
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.statuses = append(w.statuses, got)
	w.mu.Unlock()
	return nil
}

func (w *commitWitness) take() [][]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	got := w.statuses
	w.statuses = nil
	return got
}

// Every clear runs after its change has committed (4.7): a clear inside
// the transaction would let a reader refill the cache with the old
// statuses before the commit, for the full 60 s. Seen from another
// connection at the moment of the clear, POST's tickets are already held,
// PATCH's added one held and its removed one free, DELETE's free, and the
// worker's expired hold's free.
func TestSeatClearsHappenAfterTheCommit(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 3)
	w := &commitWitness{pool: pool, tickets: f.tickets}
	s := newSeatService(t, pool, w)
	fan := f.user(t, pool, "fan")
	check := func(step string, want ...string) {
		t.Helper()
		got := w.take()
		if len(got) != 1 || !slices.Equal(got[0], want) {
			t.Errorf("%s: statuses at the clear %v; want one clear seeing %v", step, got, want)
		}
	}

	h, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:1]})
	if err != nil {
		t.Fatal(err)
	}
	check("POST", "held", "available", "available")
	if _, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: h.ID, Add: f.tickets[1:2], Remove: f.tickets[:1]}); err != nil {
		t.Fatal(err)
	}
	check("PATCH", "available", "held", "available")
	if err := s.ReleaseHold(ctx, fan, h.ID); err != nil {
		t.Fatal(err)
	}
	check("DELETE", "available", "available", "available")

	h, err = s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[2:]})
	if err != nil {
		t.Fatal(err)
	}
	check("POST again", "available", "available", "held")
	pastExpiry(t, pool, h.ID)
	if _, _, err := mustExpirer(NewRepository(pool), w).expire(ctx, h.ID); err != nil {
		t.Fatal(err)
	}
	check("the worker's expiry", "available", "available", "available")
}
