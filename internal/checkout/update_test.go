package checkout

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// heldBy returns the tickets a hold has, sorted.
func heldBy(t *testing.T, conn Conn, holdID int64) []int64 {
	t.Helper()
	rows, err := conn.Query(context.Background(), `SELECT ticket_id FROM tickets WHERE hold_id = $1 AND ticket_status = 'held' ORDER BY ticket_id`, holdID)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func expiresAt(t *testing.T, conn Conn, holdID int64) time.Time {
	t.Helper()
	var at time.Time
	if err := conn.QueryRow(context.Background(), `SELECT expires_at FROM holds WHERE hold_id = $1`, holdID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// Add, remove and swap; the expiry never moves.
func TestUpdateHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 6)
	fan := f.user(t, tx, "fan")
	s := newTestService(t, tx)
	tk := f.tickets
	id := rawHold(t, tx, fan, f.eventID, testDuration, tk[0])
	before := expiresAt(t, tx, id)

	steps := []struct {
		name        string
		add, remove []int64
		want        []int64
	}{
		{"add, out of order", []int64{tk[2], tk[1]}, nil, []int64{tk[0], tk[1], tk[2]}},
		{"remove", nil, []int64{tk[1]}, []int64{tk[0], tk[2]}},
		{"swap", []int64{tk[3], tk[4]}, []int64{tk[0], tk[2]}, []int64{tk[3], tk[4]}},
	}
	for _, step := range steps {
		hold, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: step.add, Remove: step.remove})
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		got := make([]int64, len(hold.Tickets))
		for i, t := range hold.Tickets {
			got[i] = t.TicketID
		}
		if !slices.Equal(got, step.want) || !slices.Equal(heldBy(t, tx, id), step.want) {
			t.Errorf("%s: returned %v, stored %v; want %v", step.name, got, heldBy(t, tx, id), step.want)
		}
		if hold.ID != id || hold.Status != "active" || hold.TotalCents() != int64(5000*len(step.want)) || !hold.ExpiresAt.Equal(before) {
			t.Errorf("%s: hold = %+v; want the same hold, expiry %s", step.name, hold, before)
		}
	}
	if !expiresAt(t, tx, id).Equal(before) {
		t.Errorf("expires_at moved from %s to %s", before, expiresAt(t, tx, id))
	}
	for _, freed := range []int64{tk[0], tk[1], tk[2]} {
		if status, h := ticketState(t, tx, freed); status != "available" || h != nil {
			t.Errorf("removed ticket %d: %s, hold %v; want available", freed, status, h)
		}
	}
}

// Every check of PATCH, each with its code; a refused change leaves the
// hold as it was.
func TestUpdateHoldChecks(t *testing.T) {
	tests := []struct {
		name string
		// setup changes the fixture (the fan holds tickets 0 and 1) and
		// returns the change.
		setup func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput
		code  string
	}{
		{"remove a ticket not in the hold", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			return UpdateHoldInput{Remove: []int64{f.tickets[1], f.tickets[2]}}
		}, "tickets_not_in_hold"},
		{"add a ticket already in the hold", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			return UpdateHoldInput{Add: []int64{f.tickets[0], f.tickets[2]}}
		}, "tickets_already_in_hold"},
		{"remove everything", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			return UpdateHoldInput{Remove: f.tickets[:2]}
		}, "hold_would_be_empty"},
		{"over ticket_limit", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			return UpdateHoldInput{Add: f.tickets[2:5]}
		}, "ticket_limit_exceeded"},
		{"over ticket_limit with owned tickets", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = $2`, fan, f.tickets[5])
			return UpdateHoldInput{Add: f.tickets[2:4]}
		}, "ticket_limit_exceeded"},
		{"a sold ticket", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = $2`,
				f.user(t, tx, "owner"), f.tickets[3])
			return UpdateHoldInput{Add: f.tickets[2:4]}
		}, "tickets_unavailable"},
		{"taken, said after the presale code", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			rawHold(t, tx, f.user(t, tx, "other"), f.eventID, testDuration, f.tickets[3])
			f.moveToRelease(t, tx, f.tickets[2:4], "presale:FANS")
			return UpdateHoldInput{Add: f.tickets[2:4]}
		}, "presale_code_required"},
		{"cancelled, said before ticket_limit (POST's order)", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE events SET event_status = 'cancelled' WHERE event_id = $1`, f.eventID)
			return UpdateHoldInput{Add: append(slices.Clone(f.tickets[2:6]), newFixture(t, tx, 1).tickets[0])} // 5 > ticket_limit 4
		}, "not_on_sale"},
		{"adding to a postponed event refused (6.8)", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE events SET event_status = 'postponed' WHERE event_id = $1`, f.eventID)
			return UpdateHoldInput{Add: f.tickets[2:3]}
		}, "not_on_sale"},
		{"removing from a cancelled event is allowed, emptying still isn't", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE events SET event_status = 'cancelled' WHERE event_id = $1`, f.eventID)
			return UpdateHoldInput{Remove: f.tickets[:2]}
		}, "hold_would_be_empty"},
		{"more added than ticket_limit, said before the tickets are checked", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			return UpdateHoldInput{Add: append(slices.Clone(f.tickets[2:6]), newFixture(t, tx, 1).tickets[0])}
		}, "ticket_limit_exceeded"},
		{"a ticket taken by another fan", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			rawHold(t, tx, f.user(t, tx, "other"), f.eventID, testDuration, f.tickets[3])
			return UpdateHoldInput{Add: f.tickets[2:4], Remove: f.tickets[:1]}
		}, "tickets_unavailable"},
		{"a ticket of another event", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			return UpdateHoldInput{Add: []int64{newFixture(t, tx, 1).tickets[0]}}
		}, "tickets_not_in_event"},
		{"a ticket whose seat is outside the event's layout", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			return UpdateHoldInput{Add: []int64{f.ticketOutsideLayout(t, tx)}}
		}, "tickets_not_in_event"},
		{"already in the hold, said before not on sale", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			f.moveToRelease(t, tx, f.tickets[2:3], "later")
			return UpdateHoldInput{Add: []int64{f.tickets[0], f.tickets[2]}}
		}, "tickets_already_in_hold"},
		{"already in the hold, said before the presale code", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			f.moveToRelease(t, tx, f.tickets[2:3], "presale:FANS")
			return UpdateHoldInput{Add: []int64{f.tickets[0], f.tickets[2]}}
		}, "tickets_already_in_hold"},
		{"not in the hold, said before not on sale", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			f.moveToRelease(t, tx, f.tickets[2:3], "later")
			return UpdateHoldInput{Add: f.tickets[2:3], Remove: f.tickets[3:4]}
		}, "tickets_not_in_hold"},
		{"a draft event looks missing", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE events SET event_status = 'draft' WHERE event_id = $1`, f.eventID)
			return UpdateHoldInput{Remove: f.tickets[:1]}
		}, "event_not_found"},
		{"past its expiry, said before the added tickets are checked", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE user_id = $1`, fan)
			return UpdateHoldInput{Add: []int64{newFixture(t, tx, 1).tickets[0]}}
		}, "hold_expired"},
		{"not on sale", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			f.moveToRelease(t, tx, f.tickets[2:3], "later")
			return UpdateHoldInput{Add: f.tickets[2:3]}
		}, "not_on_sale"},
		{"the event cancelled", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE events SET event_status = 'cancelled' WHERE event_id = $1`, f.eventID)
			return UpdateHoldInput{Add: f.tickets[2:3]}
		}, "not_on_sale"},
		{"presale without a code", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			f.moveToRelease(t, tx, f.tickets[2:3], "presale:FANS")
			return UpdateHoldInput{Add: f.tickets[2:3]}
		}, "presale_code_required"},
		{"presale with a wrong code", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			f.moveToRelease(t, tx, f.tickets[2:3], "presale:FANS")
			return UpdateHoldInput{Add: f.tickets[2:3], PresaleCode: "VIP"}
		}, "wrong_presale_code"},
		{"another fan's hold", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			return UpdateHoldInput{UserID: f.user(t, tx, "other"), Add: f.tickets[2:3]}
		}, "hold_not_found"},
		{"released", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE holds SET hold_status = 'released', ended_at = now() WHERE user_id = $1`, fan)
			return UpdateHoldInput{Add: f.tickets[2:3]}
		}, "hold_released"},
		{"released, said before the added tickets are checked", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) UpdateHoldInput {
			exec(t, tx, `UPDATE holds SET hold_status = 'released', ended_at = now() WHERE user_id = $1`, fan)
			return UpdateHoldInput{Add: []int64{newFixture(t, tx, 1).tickets[0]}}
		}, "hold_released"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			f := newFixture(t, tx, 6)
			fan := f.user(t, tx, "fan")
			id := rawHold(t, tx, fan, f.eventID, testDuration, f.tickets[0], f.tickets[1])
			in := tc.setup(t, tx, f, fan)
			if in.UserID == 0 {
				in.UserID = fan
			}
			in.HoldID = id
			_, err := newTestService(t, tx).UpdateHold(context.Background(), in)
			e := wantCode(t, err, tc.code)
			if tc.code == "tickets_unavailable" && !slices.Equal(e.Details["unavailable_ticket_ids"].([]int64), f.tickets[3:4]) {
				t.Errorf("unavailable_ticket_ids = %v; want %v", e.Details["unavailable_ticket_ids"], f.tickets[3:4])
			}
			if strings.HasPrefix(tc.code, "tickets_") && tc.code != "tickets_unavailable" && e.Details["invalid_ticket_ids"] == nil {
				t.Errorf("details = %v; want the tickets listed", e.Details)
			}
			ended := tc.code == "hold_released" || tc.code == "hold_expired"
			if got := heldBy(t, tx, id); !ended && !slices.Equal(got, f.tickets[:2]) {
				t.Errorf("the hold has %v; want %v, unchanged", got, f.tickets[:2])
			}
			if status, _ := ticketState(t, tx, f.tickets[2]); status != "available" {
				t.Errorf("ticket 2 is %s; want available", status)
			}
		})
	}
}

// Swapping within ticket_limit: the removed tickets make room.
func TestUpdateHoldSwapAtTheLimit(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 6)
	fan := f.user(t, tx, "fan")
	id := rawHold(t, tx, fan, f.eventID, testDuration, f.tickets[:4]...)
	hold, err := newTestService(t, tx).UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[4:6], Remove: f.tickets[:2]})
	if err != nil || len(hold.Tickets) != 4 {
		t.Fatalf("a swap at the limit: %+v, %v; want 4 tickets", hold, err)
	}
}

// Over ticket_limit (lowered after the fan held): a change that makes the
// hold smaller or keeps its size passes; one that makes it bigger is 409.
func TestUpdateHoldOverALoweredLimit(t *testing.T) {
	tests := []struct {
		name        string
		add, remove []int // indexes into the fixture's tickets
		code        string
	}{
		{"remove only", nil, []int{0}, ""},
		{"one-for-one swap", []int{4}, []int{0}, ""},
		{"two-for-two swap", []int{4, 5}, []int{0, 1}, ""},
		{"three-for-three swap (more added than the limit, the size kept)", []int{4, 5, 6}, []int{0, 1, 2}, ""},
		{"three for two", []int{4, 5, 6}, []int{0, 1}, "ticket_limit_exceeded"},
		{"two for one", []int{4, 5}, []int{0}, "ticket_limit_exceeded"},
		{"add only", []int{4}, nil, "ticket_limit_exceeded"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			f := newFixture(t, tx, 7)
			fan := f.user(t, tx, "fan")
			id := rawHold(t, tx, fan, f.eventID, testDuration, f.tickets[:4]...)
			exec(t, tx, `UPDATE events SET ticket_limit = 2 WHERE event_id = $1`, f.eventID)
			in := UpdateHoldInput{UserID: fan, HoldID: id}
			for _, i := range tc.add {
				in.Add = append(in.Add, f.tickets[i])
			}
			for _, i := range tc.remove {
				in.Remove = append(in.Remove, f.tickets[i])
			}
			hold, err := newTestService(t, tx).UpdateHold(context.Background(), in)
			if tc.code != "" {
				wantCode(t, err, tc.code)
				return
			}
			if err != nil || len(hold.Tickets) != 4-len(tc.remove)+len(tc.add) {
				t.Fatalf("%+v, %v; want the change made", hold, err)
			}
		})
	}
}

// Holds run on Postgres's clock, never the API's: inside one transaction
// now() stays at its start, so a 1 s hold is still active there after
// 1.5 s of real time, for GET and for PATCH. Code that compared
// expires_at with Go's time.Now() would call it expired.
func TestHoldsUsePostgresClock(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	fan := f.user(t, tx, "fan")
	policy := testPolicy
	policy.Duration, policy.RushDuration = time.Second, time.Second/2
	s, err := NewService(NewRepository(tx), nil, nil, newPresaleStore(), policy)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:1]})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	// Docker's clock may differ a little from this machine's: make sure the
	// API's clock is past expires_at, or the test proves nothing.
	if wait := time.Until(hold.ExpiresAt); wait > -200*time.Millisecond {
		if wait > 5*time.Second {
			t.Fatalf("expires_at %s is %s ahead of this machine's clock", hold.ExpiresAt, wait)
		}
		time.Sleep(wait + 200*time.Millisecond)
	}

	if _, err := s.GetHold(ctx, fan, hold.ID); err != nil {
		t.Errorf("GET after 1.5 s: %v; want the hold, still active by Postgres's clock", err)
	}
	if _, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: hold.ID, Add: f.tickets[1:2]}); err != nil {
		t.Errorf("PATCH after 1.5 s: %v; want the change, still active by Postgres's clock", err)
	}
	if status, _ := holdStatus(t, tx, hold.ID); status != "active" {
		t.Errorf("hold %s; want active", status)
	}
}

// A hold past its expiry: expired there, committed, its tickets freed,
// and 410.
func TestUpdateHoldPastExpiry(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 3)
	fan := f.user(t, tx, "fan")
	id := rawHold(t, tx, fan, f.eventID, -time.Second, f.tickets[0])

	_, err := newTestService(t, tx).UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1:2]})
	wantCode(t, err, "hold_expired")
	if status, ended := holdStatus(t, tx, id); status != "expired" || !ended {
		t.Errorf("hold: %s, ended_at set %v; want expired (committed)", status, ended)
	}
	for _, tk := range f.tickets[:2] {
		if status, _ := ticketState(t, tx, tk); status != "available" {
			t.Errorf("ticket %d is %s; want available", tk, status)
		}
	}
}

// RACE: concurrent PATCHes of one hold can't pass ticket_limit together:
// the count runs under the hold's lock.
func TestConcurrentUpdatesKeepTheLimit(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 11)
	fan := f.user(t, pool, "fan")
	s := newTestService(t, pool)
	id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0])

	// 1 held + 2 = 3 fits the limit of 4; a second +2 would make 5.
	var wg sync.WaitGroup
	errs := make([]error, 5)
	start := make(chan struct{})
	for i := range errs {
		wg.Go(func() {
			<-start
			_, errs[i] = s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1+2*i : 3+2*i]})
		})
	}
	close(start)
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if e, _ := apperr.As(err); e == nil || e.Code != "ticket_limit_exceeded" {
			t.Errorf("err = %v; want ticket_limit_exceeded", err)
		}
	}
	if held := heldBy(t, pool, id); ok != 1 || len(held) != 3 {
		t.Errorf("%d changes succeeded, the hold has %v; want exactly 1 and 3 tickets", ok, held)
	}
}

// RACE: a swap (PATCH adding and removing) against other fans claiming
// overlapping seats, the freed seat among them: every seat ends up in at
// most one hold, the swap happens whole or not at all, every claim gets
// all its seats or none, and nobody deadlocks (the PATCH locks the added
// and removed tickets together, sorted, after the hold).
func TestSwapAgainstOverlappingClaims(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 6)
	s := newTestService(t, pool)
	tk := f.tickets
	// The swapper holds 0 and 1, and swaps 0 for 2 and 3; the others ask
	// for seats around those, 0 included (free once the swap commits).
	asks := [][]int64{{tk[2], tk[4]}, {tk[3], tk[5]}, {tk[4], tk[0]}, {tk[0], tk[2]}, {tk[5], tk[3]}}

	for round := range 10 {
		// New fans each round: the anti-spinning limit (build step 7)
		// counts one fan's ended holds per event.
		r := "r" + strconv.Itoa(round)
		swapper := f.user(t, pool, r+"swapper")
		id := rawHold(t, pool, swapper, f.eventID, testDuration, tk[0], tk[1])
		fans := make([]int64, len(asks))
		for i := range asks {
			fans[i] = f.user(t, pool, r+"fan"+strconv.Itoa(i))
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		var swapErr error
		holds := make([]Hold, len(asks))
		errs := make([]error, len(asks))
		wg.Go(func() {
			<-start
			_, swapErr = s.UpdateHold(context.Background(), UpdateHoldInput{UserID: swapper, HoldID: id, Add: []int64{tk[2], tk[3]}, Remove: []int64{tk[0]}})
		})
		for i, ids := range asks {
			wg.Go(func() {
				<-start
				holds[i], errs[i] = s.CreateHold(context.Background(), CreateHoldInput{UserID: fans[i], EventID: f.eventID, TicketIDs: ids})
			})
		}
		close(start)
		wg.Wait()

		owner := map[int64]string{}
		take := func(who string, ids []int64) {
			for _, ticket := range ids {
				if prev, taken := owner[ticket]; taken {
					t.Errorf("round %d: ticket %d in the holds of %s and %s", round, ticket, prev, who)
				}
				owner[ticket] = who
			}
		}
		swapped := heldBy(t, pool, id)
		switch {
		case swapErr == nil && slices.Equal(swapped, []int64{tk[1], tk[2], tk[3]}):
		case swapErr != nil && slices.Equal(swapped, []int64{tk[0], tk[1]}):
			wantCode(t, swapErr, "tickets_unavailable")
		default:
			t.Errorf("round %d: swap error %v, the hold has %v; want the whole swap or none", round, swapErr, swapped)
		}
		take("the swapper", swapped)
		for i, err := range errs {
			if err != nil {
				wantCode(t, err, "tickets_unavailable")
				continue
			}
			got := heldBy(t, pool, holds[i].ID)
			if len(got) != 2 {
				t.Errorf("round %d, fan %d: %v; want both seats", round, i, got)
			}
			take("fan "+strconv.Itoa(i), got)
		}

		if err := s.ReleaseHold(context.Background(), swapper, id); err != nil {
			t.Fatal(err)
		}
		for i, h := range holds {
			if errs[i] == nil {
				if err := s.ReleaseHold(context.Background(), fans[i], h.ID); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// countDeadlockRetries counts inTx's "deadlocked; retrying" warnings
// until the test ends. The retry hides a deadlock from the caller, so a
// test that wants none must count them. It swaps the default logger:
// don't use it in a parallel test. The counter drops every record rather
// than passing it to the old default handler: after slog.SetDefault, that
// handler writes through the log package, which now sends its output back
// to slog, and the first warning would hang on log's lock.
func countDeadlockRetries(t *testing.T) *atomic.Int64 {
	t.Helper()
	n := new(atomic.Int64)
	old := slog.Default()
	slog.SetDefault(slog.New(deadlockCounter{n: n}))
	t.Cleanup(func() { slog.SetDefault(old) })
	return n
}

// deadlockCounter is a slog.Handler that counts deadlock warnings and
// drops every record.
type deadlockCounter struct{ n *atomic.Int64 }

func (h deadlockCounter) Enabled(context.Context, slog.Level) bool { return true }
func (h deadlockCounter) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "deadlocked") {
		h.n.Add(1)
	}
	return nil
}
func (h deadlockCounter) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h deadlockCounter) WithGroup(string) slog.Handler      { return h }

// RACE: a swap against another fan's PATCH asking for both of its seats:
// the swapper frees seat r and claims seat x (r < x) while the other's
// PATCH locks r and x. Every PATCH locks its added and removed tickets
// together, sorted by ID, before changing any, so both take r before x
// and never deadlock, not even once (the retry would hide it; the
// warnings are counted). LockTickets is the only query that locks a
// ticket whatever its status, so it is what could deadlock: had the swap
// locked only its added tickets, it would hold x (locked, then claimed)
// while waiting for r (its freeing), and the other PATCH r while waiting
// for x (14-15 deadlocks in 30 rounds). Without LockTickets at all,
// nothing would deadlock: the claim locks only available tickets, and
// freeing only the hold's own, which its lock already guards.
func TestSwapAgainstAnotherFansPatch(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 3)
	s := newTestService(t, pool)
	retries := countDeadlockRetries(t)
	r, x, y := f.tickets[0], f.tickets[1], f.tickets[2]

	for round := range 30 {
		// New fans each round: the anti-spinning limit (build step 7)
		// counts one fan's ended holds per event.
		n := "r" + strconv.Itoa(round)
		ann, bob := f.user(t, pool, n+"ann"), f.user(t, pool, n+"bob")
		annHold := rawHold(t, pool, ann, f.eventID, testDuration, r)
		bobHold := rawHold(t, pool, bob, f.eventID, testDuration, y)

		var wg sync.WaitGroup
		start := make(chan struct{})
		var annErr, bobErr error
		wg.Go(func() {
			<-start
			_, annErr = s.UpdateHold(context.Background(), UpdateHoldInput{UserID: ann, HoldID: annHold, Add: []int64{x}, Remove: []int64{r}})
		})
		wg.Go(func() {
			<-start
			_, bobErr = s.UpdateHold(context.Background(), UpdateHoldInput{UserID: bob, HoldID: bobHold, Add: []int64{r, x}})
		})
		close(start)
		wg.Wait()

		for who, err := range map[string]error{"Ann": annErr, "Bob": bobErr} {
			if err != nil {
				if e, ok := apperr.As(err); !ok || e.Code != "tickets_unavailable" {
					t.Errorf("round %d: %s: %v; want success or tickets_unavailable", round, who, err)
				}
			}
		}
		annHas, bobHas := heldBy(t, pool, annHold), heldBy(t, pool, bobHold)
		if slices.ContainsFunc(annHas, func(id int64) bool { return slices.Contains(bobHas, id) }) {
			t.Errorf("round %d: Ann has %v, Bob %v: a seat in both", round, annHas, bobHas)
		}
		for _, h := range []struct{ fan, hold int64 }{{ann, annHold}, {bob, bobHold}} {
			if err := s.ReleaseHold(context.Background(), h.fan, h.hold); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := retries.Load(); n > 0 {
		t.Errorf("%d deadlocks (retried); want none", n)
	}
}

// blockerTx begins a transaction the test uses to hold locks, rolled back
// when the test ends unless committed, and returns its backend's PID.
func blockerTx(t *testing.T, pool *pgxpool.Pool) (pgx.Tx, int) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	var pid int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}

// waitBlockedBy waits until some session waits for a lock that the
// backend pid holds (up to 5 s).
func waitBlockedBy(t *testing.T, pool *pgxpool.Pool, pid int) {
	t.Helper()
	for waited := 0; ; waited++ {
		var blocked bool
		if err := pool.QueryRow(context.Background(),
			`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		if waited == 500 {
			t.Fatal("nothing ever waited for the test's lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A hold that passes its expiry while the PATCH waits for its lock (the
// review's probe, 2026-12-03). Postgres's now() is the PATCH
// transaction's start, before the wait, so by that clock the hold was
// still active: the change is made and answered 200 (decided 2026-12-03:
// one clock everywhere; the window is as long as another hold transaction
// keeps the lock, and payment re-checks expiry under its own lock in step
// 5). The next request sees it past its expiry: GET answers 410.
func TestUpdateHoldThatExpiresWhileWaitingForTheLock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 3)
	s := newTestService(t, pool)
	ann := f.user(t, pool, "ann")
	id := rawHold(t, pool, ann, f.eventID, 2*time.Second, f.tickets[0])

	blocker, pid := blockerTx(t, pool)
	exec(t, blocker, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE`, id)
	done := make(chan error, 1)
	go func() {
		_, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: ann, HoldID: id, Add: f.tickets[1:2]})
		done <- err
	}()
	waitBlockedBy(t, pool, pid)
	for waited := 0; ; waited++ { // until Postgres's clock passes expires_at
		var past bool
		if err := pool.QueryRow(ctx, `SELECT expires_at <= now() FROM holds WHERE hold_id = $1`, id).Scan(&past); err != nil {
			t.Fatal(err)
		}
		if past {
			break
		}
		if waited == 100 {
			t.Fatal("the hold never passed its expiry")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if err := <-done; err != nil {
		t.Fatalf("PATCH = %v; want the change (the hold was active at its transaction's start)", err)
	}
	if got := heldBy(t, pool, id); !slices.Equal(got, f.tickets[:2]) {
		t.Errorf("the hold has %v; want %v (the change committed)", got, f.tickets[:2])
	}
	if status, _ := holdStatus(t, pool, id); status != "active" {
		t.Errorf("hold %s; want still active until the worker or the next request", status)
	}
	_, err := s.GetHold(ctx, ann, id)
	wantCode(t, err, "hold_expired")
}

// Refusals the unlocked checks can make lock nothing: with the hold and
// the taken tickets locked by the test, more added tickets than
// ticket_limit, and added tickets held by another hold or sold, are
// answered at once, not after waiting for those locks.
func TestUpdateHoldRefusalsLockNothing(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 7)
	s := newTestService(t, pool)
	ann, bob, carl := f.user(t, pool, "ann"), f.user(t, pool, "bob"), f.user(t, pool, "carl")
	tk := f.tickets
	id := rawHold(t, pool, ann, f.eventID, testDuration, tk[0])
	rawHold(t, pool, bob, f.eventID, testDuration, tk[1])
	exec(t, pool, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = $2 WHERE ticket_id = $3`, carl, f.tag+"-sold", tk[2])

	blocker, _ := blockerTx(t, pool)
	exec(t, blocker, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE`, id)
	exec(t, blocker, `SELECT 1 FROM tickets WHERE ticket_id = ANY ($1) FOR UPDATE`, tk[1:3])

	for _, tc := range []struct {
		name   string
		add    []int64
		remove []int64
		code   string
	}{
		{"held by another hold, and sold", tk[1:3], nil, "tickets_unavailable"},
		{"more than ticket_limit", tk[1:6], nil, "ticket_limit_exceeded"},
		{"the hold left empty", nil, tk[:1], "hold_would_be_empty"},
	} {
		start := time.Now()
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.UpdateHold(callCtx, UpdateHoldInput{UserID: ann, HoldID: id, Add: tc.add, Remove: tc.remove})
		cancel()
		e := wantCode(t, err, tc.code)
		if took := time.Since(start); took > time.Second {
			t.Errorf("%s: answered after %s; want at once, without waiting for a lock", tc.name, took)
		}
		if tc.code == "tickets_unavailable" && !slices.Equal(e.Details["unavailable_ticket_ids"].([]int64), tk[1:3]) {
			t.Errorf("%s: unavailable_ticket_ids = %v; want %v", tc.name, e.Details["unavailable_ticket_ids"], tk[1:3])
		}
	}
}

// The checks under the hold's lock decide (decided 2026-12-03): whatever
// another session changes after the unlocked checks passed, and before
// the lock (the beforeLock hook, run inside the transaction), is caught
// there, and the hold is left as it was, or expired when past its expiry.
func TestUpdateHoldChecksUnderTheLock(t *testing.T) {
	tests := []struct {
		name   string
		change string // run by another session at the hook; $1 the hold, $2 the event, $3 the release
		code   string
	}{
		{"the hold passed its expiry", `UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1 AND $2::bigint > 0 AND $3::bigint > 0`, "hold_expired"},
		{"the event was cancelled", `UPDATE events SET event_status = 'cancelled' WHERE event_id = $2 AND $1::bigint > 0 AND $3::bigint > 0`, "not_on_sale"},
		{"the event went back to draft", `UPDATE events SET event_status = 'draft' WHERE event_id = $2 AND $1::bigint > 0 AND $3::bigint > 0`, "event_not_found"},
		{"the window closed", `UPDATE release_windows SET ends_at = now() - interval '1 minute' WHERE release_id = $3 AND $1::bigint > 0 AND $2::bigint > 0`, "not_on_sale"},
		{"ticket_limit was lowered", `UPDATE events SET ticket_limit = 1 WHERE event_id = $2 AND $1::bigint > 0 AND $3::bigint > 0`, "ticket_limit_exceeded"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPool(t)
			f := committedFixture(t, pool, 3)
			fan := f.user(t, pool, "fan")
			id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0])
			s := newTestService(t, pool)
			s.setHooks(testHooks{beforeLock: func() { exec(t, pool, tc.change, id, f.eventID, f.releaseID) }})

			_, err := s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1:2]})
			wantCode(t, err, tc.code)
			if status, _ := ticketState(t, pool, f.tickets[1]); status != "available" {
				t.Errorf("the added ticket is %s; want available", status)
			}
			if tc.code == "hold_expired" {
				if status, ended := holdStatus(t, pool, id); status != "expired" || !ended {
					t.Errorf("hold: %s, ended_at set %v; want expired (committed)", status, ended)
				}
				if status, _ := ticketState(t, pool, f.tickets[0]); status != "available" {
					t.Errorf("the expired hold's ticket is %s; want freed", status)
				}
			} else if got := heldBy(t, pool, id); !slices.Equal(got, f.tickets[:1]) {
				t.Errorf("the hold has %v; want %v, unchanged", got, f.tickets[:1])
			}
		})
	}
}

// The empty-hold check under the lock decides: the hold has a and b, the
// PATCH removes a, and another session removes b after the unlocked checks
// passed (at beforeLock). Under the lock the hold would be left empty: 400
// hold_would_be_empty, and the hold keeps a.
func TestUpdateHoldEmptyCheckUnderTheLock(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 2)
	fan := f.user(t, pool, "fan")
	id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets...)
	other := newTestService(t, pool)
	s := newTestService(t, pool)
	s.setHooks(testHooks{beforeLock: func() {
		if _, err := other.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Remove: f.tickets[1:]}); err != nil {
			t.Fatal(err)
		}
	}})

	_, err := s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Remove: f.tickets[:1]})
	wantCode(t, err, "hold_would_be_empty")
	if got := heldBy(t, pool, id); !slices.Equal(got, f.tickets[:1]) {
		t.Errorf("the hold has %v; want %v", got, f.tickets[:1])
	}
}

// Under the lock the checks run in the order they run before it
// (decided 2026-12-04/05). The hold has a and b; at beforeLock another
// session removes a from it and changes something a later check would
// refuse; the PATCH removes a and adds tickets. The answer is the check
// that comes first.
func TestUpdateHoldOrderUnderTheLock(t *testing.T) {
	tests := []struct {
		name   string
		change string // besides removing a: $1 the event, $2 the release
		add    int    // tickets to add, from the third
		code   string
	}{
		// The hold checks before the sale: not the closed window.
		{"the window closed", `UPDATE release_windows SET ends_at = now() - interval '1 minute' WHERE release_id = $2 AND $1::bigint > 0`, 1, "tickets_not_in_hold"},
		// The early limit before the hold checks: more added than the
		// lowered limit at all.
		{"ticket_limit lowered below the added", `UPDATE events SET ticket_limit = 1 WHERE event_id = $1 AND $2::bigint > 0`, 3, "ticket_limit_exceeded"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPool(t)
			f := committedFixture(t, pool, 5)
			fan := f.user(t, pool, "fan")
			id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[:2]...)
			other := newTestService(t, pool)
			s := newTestService(t, pool)
			s.setHooks(testHooks{beforeLock: func() {
				if _, err := other.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Remove: f.tickets[:1]}); err != nil {
					t.Fatal(err)
				}
				exec(t, pool, tc.change, f.eventID, f.releaseID)
			}})

			_, err := s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Remove: f.tickets[:1], Add: f.tickets[2 : 2+tc.add]})
			wantCode(t, err, tc.code)
			if got := heldBy(t, pool, id); !slices.Equal(got, f.tickets[1:2]) {
				t.Errorf("the hold has %v; want %v (only the other session's change)", got, f.tickets[1:2])
			}
		})
	}
}

// Added tickets whose seats are no longer in the event's layout when the
// PATCH claims them (the event moved to another layout at beforeLock) are
// not claimed (decided 2026-12-05): 409 tickets_unavailable, the hold
// unchanged.
func TestUpdateHoldEventMovedToAnotherLayout(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 2)
	fan := f.user(t, pool, "fan")
	id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0])
	s := newTestService(t, pool)
	s.setHooks(testHooks{beforeLock: func() { f.moveToNewLayout(t, pool) }})

	_, err := s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1:]})
	e := wantCode(t, err, "tickets_unavailable")
	if got := e.Details["unavailable_ticket_ids"]; !slices.Equal(got.([]int64), f.tickets[1:]) {
		t.Errorf("unavailable_ticket_ids = %v; want %v", got, f.tickets[1:])
	}
	if got := heldBy(t, pool, id); !slices.Equal(got, f.tickets[:1]) {
		t.Errorf("the hold has %v; want %v, unchanged", got, f.tickets[:1])
	}
}

// expirePastHold answers from the hold's state as it is when it runs (it
// locks the hold with LockHold and re-checks it, decided 2026-12-05): the
// PATCH finds the hold past its expiry under the lock (made so at
// beforeLock), and before expirePastHold locks it, a payment converts it
// (at beforeExpire). 410 hold_converted, and the hold stays converted.
func TestExpirePastHoldAnswersTheStateItFinds(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 2)
	fan := f.user(t, pool, "fan")
	id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0])
	s := newTestService(t, pool)
	s.setHooks(testHooks{
		beforeLock: func() {
			exec(t, pool, `UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1`, id)
		},
		beforeExpire: func() {
			exec(t, pool, `UPDATE holds SET hold_status = 'converted', ended_at = now() WHERE hold_id = $1`, id)
		},
	})

	_, err := s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1:]})
	wantCode(t, err, "hold_converted")
	if status, _ := holdStatus(t, pool, id); status != "converted" {
		t.Errorf("the hold is %s; want converted, untouched", status)
	}
}

// The re-run is done once only: when every run finds the hold extended
// (past its expiry at beforeLock, extended again at beforeExpire, each
// time), the PATCH runs exactly twice, then answers an internal error (not
// an apperr: a 500, logged) rather than looping.
func TestUpdateHoldRerunsOnlyOnce(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 2)
	fan := f.user(t, pool, "fan")
	id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0])
	s := newTestService(t, pool)
	var runs atomic.Int32
	s.setHooks(testHooks{
		beforeLock: func() {
			runs.Add(1)
			exec(t, pool, `UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1`, id)
		},
		beforeExpire: func() {
			exec(t, pool, `UPDATE holds SET expires_at = now() + interval '10 minutes' WHERE hold_id = $1`, id)
		},
	})

	_, err := s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1:]})
	if _, isAppErr := apperr.As(err); err == nil || isAppErr || !errors.Is(err, errNoLongerPastExpiry) {
		t.Errorf("err = %v; want an internal error wrapping errNoLongerPastExpiry", err)
	}
	if n := runs.Load(); n != 2 {
		t.Errorf("%d runs; want exactly 2", n)
	}
	if got := heldBy(t, pool, id); !slices.Equal(got, f.tickets[:1]) {
		t.Errorf("the hold has %v; want %v, unchanged", got, f.tickets[:1])
	}
}

// When expirePastHold finds the hold's expiry extended (a payment extends
// it, step 5) after the PATCH found it past expiry, the PATCH runs once
// more from the hold's fresh state (decided 2026-12-05): 200 with the
// change made. The hooks fire once each: past its expiry at beforeLock,
// extended at beforeExpire.
func TestUpdateHoldRerunsWhenTheExpiryWasExtended(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 2)
	fan := f.user(t, pool, "fan")
	id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0])
	s := newTestService(t, pool)
	var expired, extended sync.Once
	s.setHooks(testHooks{
		beforeLock: func() {
			expired.Do(func() {
				exec(t, pool, `UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1`, id)
			})
		},
		beforeExpire: func() {
			extended.Do(func() {
				exec(t, pool, `UPDATE holds SET expires_at = now() + interval '10 minutes' WHERE hold_id = $1`, id)
			})
		},
	})

	hold, err := s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1:]})
	if err != nil || len(hold.Tickets) != 2 || hold.Status != statusActive {
		t.Fatalf("UpdateHold = %+v, %v; want 200 with both tickets", hold, err)
	}
	if got := heldBy(t, pool, id); !slices.Equal(got, f.tickets) {
		t.Errorf("the hold has %v; want %v", got, f.tickets)
	}
}

// A ticket moved to another release after the checks (an organizer moving
// seats, here to a release with no windows: held back) is not claimed: the
// claim requires the release whose windows were checked (decided
// 2026-12-04). 409 tickets_unavailable listing it, and the hold unchanged.
func TestUpdateHoldTicketMovedToAnotherRelease(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 3)
	fan := f.user(t, pool, "fan")
	id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0])
	s := newTestService(t, pool)
	s.setHooks(testHooks{beforeLock: func() { f.moveToRelease(t, pool, f.tickets[2:3]) }})

	_, err := s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1:3]})
	e := wantCode(t, err, "tickets_unavailable")
	if got := e.Details["unavailable_ticket_ids"]; !slices.Equal(got.([]int64), f.tickets[2:3]) {
		t.Errorf("unavailable_ticket_ids = %v; want %v", got, f.tickets[2:3])
	}
	if got := heldBy(t, pool, id); !slices.Equal(got, f.tickets[:1]) {
		t.Errorf("the hold has %v; want %v, unchanged", got, f.tickets[:1])
	}
	for _, ticket := range f.tickets[1:] {
		if status, _ := ticketState(t, pool, ticket); status != "available" {
			t.Errorf("ticket %d is %s; want available", ticket, status)
		}
	}
}

// Removing from a cancelled event is allowed (only adding is refused): 1
// of 2 tickets → 200, and the removed one is free again.
func TestUpdateHoldRemoveFromACancelledEvent(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 2)
	fan := f.user(t, tx, "fan")
	id := rawHold(t, tx, fan, f.eventID, testDuration, f.tickets...)
	exec(t, tx, `UPDATE events SET event_status = 'cancelled' WHERE event_id = $1`, f.eventID)

	hold, err := newTestService(t, tx).UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Remove: f.tickets[:1]})
	if err != nil || len(hold.Tickets) != 1 || hold.Tickets[0].TicketID != f.tickets[1] {
		t.Fatalf("UpdateHold = %+v, %v; want the hold with ticket 1 only", hold, err)
	}
	if status, _ := ticketState(t, tx, f.tickets[0]); status != "available" {
		t.Errorf("the removed ticket is %s; want available", status)
	}
}

// PATCH's unlocked reads are one snapshot, proven on every run: another
// session releases the hold between the hold's read and its tickets' (the
// afterHoldRead hook). The tickets are still read as of the hold's read,
// so the checks pass and the transaction answers what happened: 410
// hold_released. Separate reads would see the tickets already freed and
// answer 400 tickets_not_in_hold.
func TestUpdateHoldReadsOneSnapshot(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 3)
	fan := f.user(t, pool, "fan")
	id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0], f.tickets[1])
	releaser := newTestService(t, pool)
	s := newTestService(t, pool)
	s.setHooks(testHooks{afterHoldRead: func() {
		if err := releaser.ReleaseHold(context.Background(), fan, id); err != nil {
			t.Fatal(err)
		}
	}})

	_, err := s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Remove: f.tickets[:1]})
	wantCode(t, err, "hold_released")
}

// The checks against the hold run again under its lock: a change read
// before another PATCH committed must not act on the old hold. Here Ann's
// hold is locked by the test while her PATCH (remove b, add c and d)
// passes its unlocked checks and waits for the lock; the test then
// removes b, as a racing PATCH would, and lets go. Counting b's removal
// would let the hold grow past ticket_limit (a then c and d: 3 of 2).
func TestUpdateHoldRechecksUnderTheLock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 4)
	s := newTestService(t, pool)
	exec(t, pool, `UPDATE events SET ticket_limit = 2 WHERE event_id = $1`, f.eventID)
	ann := f.user(t, pool, "ann")
	a, b, c, d := f.tickets[0], f.tickets[1], f.tickets[2], f.tickets[3]
	id := rawHold(t, pool, ann, f.eventID, testDuration, a, b)

	blocker, blockerPID := blockerTx(t, pool)
	exec(t, blocker, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE`, id)

	done := make(chan error, 1)
	go func() {
		_, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: ann, HoldID: id, Add: []int64{c, d}, Remove: []int64{b}})
		done <- err
	}()
	waitBlockedBy(t, pool, blockerPID) // the PATCH is past its unlocked checks
	if _, err := NewRepository(blocker).freeHoldTickets(ctx, id, []int64{b}); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	e := wantCode(t, <-done, "tickets_not_in_hold")
	if got := e.Details["invalid_ticket_ids"]; !slices.Equal(got.([]int64), []int64{b}) {
		t.Errorf("invalid_ticket_ids = %v; want [%d]", got, b)
	}
	if got := heldBy(t, pool, id); !slices.Equal(got, []int64{a}) {
		t.Errorf("the hold has %v; want only %d", got, a)
	}
}

// RACE: a PATCH against a DELETE of the same hold: whichever goes second
// sees the other's result; a released hold never keeps a ticket.
func TestUpdateAgainstRelease(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 4)
	s := newTestService(t, pool)

	for round := range 10 {
		// A new fan each round: the anti-spinning limit (build step 7)
		// counts one fan's ended holds per event.
		fan := f.user(t, pool, "fan"+strconv.Itoa(round))
		id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0])
		var wg sync.WaitGroup
		var patchErr, releaseErr error
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			_, patchErr = s.UpdateHold(context.Background(), UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1:3], Remove: f.tickets[:1]})
		})
		wg.Go(func() { <-start; releaseErr = s.ReleaseHold(context.Background(), fan, id) })
		close(start)
		wg.Wait()

		if releaseErr != nil {
			t.Fatalf("round %d: release: %v", round, releaseErr)
		}
		if patchErr != nil {
			wantCode(t, patchErr, "hold_released")
		}
		if status, _ := holdStatus(t, pool, id); status != "released" {
			t.Errorf("round %d: hold %s; want released", round, status)
		}
		if held := heldBy(t, pool, id); len(held) != 0 {
			t.Errorf("round %d: the released hold still has %v", round, held)
		}
	}
}
