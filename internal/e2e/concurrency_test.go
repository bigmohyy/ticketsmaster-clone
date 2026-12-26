package e2e_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 6: many fans at the same moment. No seat is ever held or sold
// twice, whatever the order the requests land in. The seed has 9 seats on
// sale for the concert and 20 for the match, so the tests needing more
// than 9 use the match.

// holdResult is one concurrent POST /holds: its status, the hold it made
// (201) or its error code, or the transport error.
type holdResult struct {
	status int
	holdID int64
	code   string
	err    error
}

// tryHold sends POST /holds without failing the test, so it can run in
// e2e.Together's goroutines.
func tryHold(c *e2e.Client, eventID int64, ticketIDs ...int64) holdResult {
	r, err := c.Send("POST", "/api/v1/holds", map[string]any{"event_id": eventID, "ticket_ids": ticketIDs})
	if err != nil {
		return holdResult{err: err}
	}
	res := holdResult{status: r.Status}
	var body struct {
		HoldID int64 `json:"hold_id"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(r.Body, &body); err != nil {
		res.err = fmt.Errorf("status %d, body %s: %w", r.Status, r.Body, err)
		return res
	}
	res.holdID, res.code = body.HoldID, body.Error.Code
	return res
}

// TestManyFansOneSeat: 20 fans ask for the same seat at the same moment.
// Checks that exactly one gets it (201) and the other nineteen get 409
// tickets_unavailable, and that the database holds the ticket in that one
// hold only.
func TestManyFansOneSeat(t *testing.T) {
	env := e2e.Start(t)
	fans := env.NewFans(t, 20)
	seat := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]

	results := make([]holdResult, len(fans))
	e2e.Together(len(fans), func(i int) { results[i] = tryHold(fans[i].Client, e2e.EventConcert, seat) })

	winner := -1
	for i, r := range results {
		switch {
		case r.err != nil:
			t.Errorf("fan %d: %v", i, r.err)
		case r.status == 201 && winner == -1:
			winner = i
		case r.status == 201:
			t.Errorf("fans %d and %d both got seat %d", winner, i, seat)
		case r.status != 409 || r.code != "tickets_unavailable":
			t.Errorf("fan %d: status %d %q, want 409 tickets_unavailable", i, r.status, r.code)
		}
	}
	if winner == -1 {
		t.Fatal("no fan got the seat")
	}
	if n := env.Count(t, `SELECT count(*) FROM holds WHERE event_id = $1 AND hold_status = 'active'`, e2e.EventConcert); n != 1 {
		t.Errorf("%d active holds, want 1", n)
	}
	if n := env.Count(t, `SELECT count(*) FROM tickets WHERE ticket_id = $1 AND ticket_status = 'held' AND hold_id = $2`,
		seat, results[winner].holdID); n != 1 {
		t.Errorf("ticket %d isn't held by the winner's hold %d", seat, results[winner].holdID)
	}
}

// TestOverlappingHolds: 12 fans each ask, at the same moment, for two
// neighbouring seats of a row of 13 on sale for the match (fan i wants seats i and i+1), so
// every request overlaps the next. Checks that every answer is a 201 or a
// 409 tickets_unavailable, at least one fan wins, every winner holds both
// their seats, and no seat is in two holds.
func TestOverlappingHolds(t *testing.T) {
	env := e2e.Start(t)
	const n = 12
	fans := env.NewFans(t, n)
	seats := env.OnSaleTickets(t, e2e.EventMatch, n+1)

	results := make([]holdResult, n)
	e2e.Together(n, func(i int) { results[i] = tryHold(fans[i].Client, e2e.EventMatch, seats[i], seats[i+1]) })

	owner := map[int64]int{} // seat → the fan whose 201 covers it
	wins := 0
	for i, r := range results {
		if r.err != nil {
			t.Errorf("fan %d: %v", i, r.err)
			continue
		}
		if r.status == 409 && r.code == "tickets_unavailable" {
			continue
		}
		if r.status != 201 {
			t.Errorf("fan %d: status %d %q, want 201 or 409 tickets_unavailable", i, r.status, r.code)
			continue
		}
		wins++
		for _, s := range []int64{seats[i], seats[i+1]} {
			if prev, taken := owner[s]; taken {
				t.Errorf("seat %d answered 201 to fans %d and %d", s, prev, i)
			}
			owner[s] = i
			if got := env.Count(t, `SELECT count(*) FROM tickets WHERE ticket_id = $1 AND ticket_status = 'held' AND hold_id = $2`,
				s, r.holdID); got != 1 {
				t.Errorf("fan %d's hold %d doesn't hold seat %d", i, r.holdID, s)
			}
		}
	}
	if wins == 0 {
		t.Fatal("no fan got their seats")
	}
	t.Logf("%d of %d fans got their two seats", wins, n)
	// Every held ticket of the row belongs to a winner: no partial claims
	// were left behind by the losers.
	if held := env.Count(t, `SELECT count(*) FROM tickets WHERE ticket_id = ANY($1) AND ticket_status = 'held'`, seats); held != int64(2*wins) {
		t.Errorf("%d tickets of the row held, want %d (two per winner)", held, 2*wins)
	}
}

// TestDoubleSubmitHold: one fan sends the same POST /holds twice at the
// same moment (a double tap). Checks that one answer is 201 and the other
// 409 hold_exists, and the fan has one active hold.
func TestDoubleSubmitHold(t *testing.T) {
	env := e2e.Start(t)
	fan := env.NewFan(t)
	seat := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]

	var results [2]holdResult
	e2e.Together(2, func(i int) { results[i] = tryHold(fan.Client, e2e.EventConcert, seat) })

	created, exists := 0, 0
	for i, r := range results {
		switch {
		case r.err != nil:
			t.Errorf("request %d: %v", i, r.err)
		case r.status == 201:
			created++
		case r.status == 409 && r.code == "hold_exists":
			exists++
		default:
			t.Errorf("request %d: status %d %q, want 201 or 409 hold_exists", i, r.status, r.code)
		}
	}
	if created != 1 || exists != 1 {
		t.Errorf("%d created and %d hold_exists, want one of each", created, exists)
	}
	if n := env.Count(t, `SELECT count(*) FROM holds WHERE user_id = $1 AND hold_status = 'active'`, fan.UserID); n != 1 {
		t.Errorf("the fan has %d active holds, want 1", n)
	}
}

// TestRaceThenBuy: 20 fans race for one seat of the match (the seed's
// event with 20 seats on sale); then, at the same moment,
// the winner starts paying while each of the 19 others tries the taken
// seat again and holds a seat of their own. The winner pays. Checks that
// the retries on the taken seat all get 409, every other seat is held by
// its fan, there is one order, and no ticket has two sale rows.
func TestRaceThenBuy(t *testing.T) {
	env := e2e.Start(t)
	const n = 20
	fans := env.NewFans(t, n)
	seats := env.OnSaleTickets(t, e2e.EventMatch, n)
	target := seats[0]

	first := make([]holdResult, n)
	e2e.Together(n, func(i int) { first[i] = tryHold(fans[i].Client, e2e.EventMatch, target) })
	winner := -1
	for i, r := range first {
		if r.status == 201 {
			if winner != -1 {
				t.Fatalf("fans %d and %d both got seat %d", winner, i, target)
			}
			winner = i
		}
	}
	if winner == -1 {
		t.Fatalf("no fan got seat %d: %+v", target, first)
	}

	// The others are given the remaining seats, one each.
	others := make([]int, 0, n-1)
	for i := range n {
		if i != winner {
			others = append(others, i)
		}
	}
	var paymentStatus int
	var payment e2e.Payment
	var paymentErr error
	retries := make([]holdResult, len(others))
	own := make([]holdResult, len(others))
	e2e.Together(n, func(i int) {
		if i == len(others) {
			r, err := fans[winner].Send("POST", "/api/v1/payments", map[string]int64{"hold_id": first[winner].holdID})
			if err != nil {
				paymentErr = err
				return
			}
			paymentStatus = r.Status
			paymentErr = json.Unmarshal(r.Body, &payment)
			return
		}
		fan := fans[others[i]]
		retries[i] = tryHold(fan.Client, e2e.EventMatch, target)
		own[i] = tryHold(fan.Client, e2e.EventMatch, seats[i+1])
	})
	if paymentErr != nil || paymentStatus != 201 {
		t.Fatalf("winner's POST /payments: status %d, %v", paymentStatus, paymentErr)
	}
	for i := range others {
		if r := retries[i]; r.status != 409 || r.code != "tickets_unavailable" {
			t.Errorf("fan %d retrying the taken seat: status %d %q %v, want 409 tickets_unavailable", others[i], r.status, r.code, r.err)
		}
		if r := own[i]; r.status != 201 {
			t.Errorf("fan %d holding seat %d: status %d %q %v, want 201", others[i], seats[i+1], r.status, r.code, r.err)
		}
	}

	env.Fakepay.Complete(t, payment.SessionID(), e2e.Pay{})
	fans[winner].WaitForPayment(t, payment.PaymentID, "succeeded")

	if got := env.Count(t, `SELECT count(*) FROM orders`); got != 1 {
		t.Errorf("%d orders, want 1", got)
	}
	if got := env.Count(t, `SELECT count(*) FROM tickets WHERE ticket_id = $1 AND ticket_status = 'sold' AND owner_id = $2`,
		target, fans[winner].UserID); got != 1 {
		t.Errorf("seat %d isn't sold to the winner", target)
	}
	if got := env.Count(t, `SELECT count(*) FROM (SELECT ticket_id FROM ticket_orders GROUP BY ticket_id HAVING count(*) > 1) d`); got != 0 {
		t.Errorf("%d tickets have more than one sale row", got)
	}
	if got := env.Count(t, `SELECT count(*) FROM tickets WHERE ticket_id = ANY($1) AND ticket_status = 'held'`, seats[1:]); got != n-1 {
		t.Errorf("%d of the other seats held, want %d", got, n-1)
	}
}
