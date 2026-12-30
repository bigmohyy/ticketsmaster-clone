package e2e_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 5: the worker's jobs, against the real API and fakepay. The
// hold-expiry and refunds jobs each wake at most 30 s apart, so these
// tests take up to about 30 s each.

// workerWait is how long a test waits for one worker job: its 30 s
// maximum sleep, plus a margin for a loaded CI machine.
const workerWait = 50 * time.Second

// TestExpiredHoldFreesSeats: a fan holds two seats; their time runs out
// (ExpireHoldNow moves the expiry into the past). Checks that the worker
// expires the hold: it answers 410 hold_expired, both seats are available
// again on the public seat map (the worker cleared the seat cache, or,
// when that clear failed, the cache's 60 s TTL ran out), and
// another fan can hold them.
func TestExpiredHoldFreesSeats(t *testing.T) {
	env := e2e.Start(t)
	fan := env.NewFan(t)
	seats := env.OnSaleTickets(t, e2e.EventConcert, 2)
	hold := fan.Hold(t, e2e.EventConcert, seats...)
	for _, s := range seats {
		if got := env.SeatStatus(t, s); got != "unavailable" {
			t.Fatalf("held seat %d shows %q, want unavailable", s, got)
		}
	}

	logsBefore := len(env.Logs()) // only the worker's lines from here on can excuse a stale seat map
	env.ExpireHoldNow(t, hold.HoldID)
	e2e.Eventually(t, workerWait, func() bool {
		return env.Count(t, `SELECT count(*) FROM holds WHERE hold_id = $1 AND hold_status = 'expired'`, hold.HoldID) == 1
	}, "the worker to expire hold %d", hold.HoldID)

	fan.Get(t, fmt.Sprintf("/api/v1/holds/%d", hold.HoldID)).ExpectError(t, 410, "hold_expired")
	// The seat map follows once the worker has cleared the sections' cached
	// statuses, just after the expiry's commit: polled, not read once. The
	// clear is tried once (200 ms); when it failed (a loaded machine), the
	// design's net is the cached statuses' 60 s TTL, so the test waits for
	// that instead, and only then.
	wait := 5 * time.Second
	if !seatsShowAvailable(t, env, seats, wait) {
		if !loggedSeatClearFailure(env, logsBefore, e2e.EventConcert) {
			t.Fatalf("seats %v still not available %s after the expiry, and the worker logged no failed clear", seats, wait)
		}
		t.Logf("the worker's seat cache clear failed; waiting for the 60 s TTL")
		if !seatsShowAvailable(t, env, seats, seatTTL+5*time.Second) {
			t.Fatalf("seats %v still not available after the cache's TTL", seats)
		}
	}
	env.NewFan(t).Hold(t, e2e.EventConcert, seats...)
}

// TestLatePaymentRefunded: a fan starts paying; the hold's time runs out
// while the checkout page is still open on fakepay's side; then the fan
// pays. Checks that the success can't become an order (the payment is
// succeeded with no order, a refund owed), that the worker's refunds job
// asks fakepay for the refund, and that fakepay's refund webhook turns the
// payment refunded, still with no order, the seat back on sale.
func TestLatePaymentRefunded(t *testing.T) {
	env := e2e.Start(t)
	// The webhook logs the money it can't keep at ERROR, on purpose.
	env.AllowErrors(`payment succeeded but can't become an order; a refund is owed`)
	p := startPaying(t, env)

	// Our hold and our copy of the session end now; fakepay's own page
	// stays open (it ends at the original time), so the fan can still pay.
	env.ExpireHoldNow(t, p.hold.HoldID)
	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{})

	owed := p.fan.WaitForPayment(t, p.payment.PaymentID, "succeeded")
	if owed.OrderID != nil {
		t.Fatalf("a late payment became order %d", *owed.OrderID)
	}
	if n := env.Count(t, `SELECT count(*) FROM payments WHERE payment_id = $1 AND refund_due_at IS NOT NULL`, p.payment.PaymentID); n != 1 {
		t.Fatalf("payment %d owes no refund", p.payment.PaymentID)
	}

	refunded := p.fan.WaitForPaymentWithin(t, p.payment.PaymentID, "refunded", workerWait)
	if refunded.OrderID != nil {
		t.Errorf("refunded payment has order %d", *refunded.OrderID)
	}
	if n := env.Count(t, `SELECT count(*) FROM fakepay.sessions WHERE id = $1 AND status = 'refunded'`, p.payment.SessionID()); n != 1 {
		t.Error("fakepay's session isn't refunded")
	}
	if n := env.Count(t, `SELECT count(*) FROM orders`); n != 0 {
		t.Errorf("%d orders, want 0", n)
	}
	// The hold ends too (the worker expires it once the payment is
	// settled), and the seat goes back on sale.
	e2e.Eventually(t, workerWait, func() bool {
		return env.SeatStatus(t, p.ticket) == "available"
	}, "seat of ticket %d to be on sale again", p.ticket)
}

// seatTTL is how long section detail caches seat statuses
// (catalog:section-tickets), the net when a clear fails.
const seatTTL = 60 * time.Second

// seatsShowAvailable polls the seat map until every seat shows available,
// for at most within.
func seatsShowAvailable(t *testing.T, env *e2e.Env, seats []int64, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		all := true
		for _, s := range seats {
			if env.SeatStatus(t, s) != "available" {
				all = false
				break
			}
		}
		if all {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// loggedSeatClearFailure reports whether the worker logged a failed seat
// cache clear (checkout's seatForgetter) for the event, among the log
// lines after the first `from`. The API's hold paths log the same message:
// only the worker's, for this event, after the expiry, explains a stale
// seat map.
func loggedSeatClearFailure(env *e2e.Env, from int, eventID int64) bool {
	event := fmt.Sprintf("event_id=%d ", eventID)
	for _, line := range env.Logs()[from:] {
		if strings.Contains(line, "seat cache clear failed") && strings.Contains(line, "service=worker") &&
			strings.Contains(line+" ", event) {
			return true
		}
	}
	return false
}
