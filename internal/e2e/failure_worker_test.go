package e2e_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 7, the worker (cases 12 and 13, docs/api-design.md 7.4): the
// worker down while holds come due, and a refund owed while the provider
// is down.

// TestWorkerDownWhileHoldsExpire stops the worker, then a fan's hold comes
// due. Checks that the worker stopped cleanly; that its metrics can't be
// read while it is down (the oldest-due gauge is the worker's: an alert on
// it sees no data, which 3d's WorkerJobNotSucceeding covers); that nothing
// expires the hold meanwhile. Started again, its first scrape shows how
// long the hold has been due (above 1 s), and its runs free the seat, the
// gauge back to 0. The hold's row is locked across the start so its first
// run, which runs at once, can't expire it before the test scrapes: only
// the scrape's timing depends on it, not what is checked.
func TestWorkerDownWhileHoldsExpire(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())
	fan := env.NewFan(t)
	ticket := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]
	hold := fan.Hold(t, e2e.EventConcert, ticket)

	if err := env.StopProgram(t, "worker"); err != nil {
		t.Fatalf("the worker's stop: %v", err)
	}
	if resp, err := http.Get(env.MetricsURLs["worker"]); err == nil {
		resp.Body.Close()
		t.Error("the stopped worker's metrics still answer")
	}
	env.ExpireHoldNow(t, hold.HoldID)
	time.Sleep(2 * time.Second) // due for a while, with no worker
	if n := env.Count(t, `SELECT count(*) FROM holds WHERE hold_id = $1 AND hold_status = 'active'`, hold.HoldID); n != 1 {
		t.Fatal("the hold ended with no worker running")
	}

	release := env.LockRows(t, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE`, hold.HoldID)
	env.StartProgram(t, "worker")
	if age := env.Metric(t, "worker", "checkout_oldest_hold_past_expiry_seconds"); age <= 1 {
		t.Errorf("the restarted worker's first scrape: the oldest hold due %v s ago; want above 1 s", age)
	}
	release()

	e2e.Eventually(t, workerWait, func() bool {
		return env.Count(t, `SELECT count(*) FROM holds WHERE hold_id = $1 AND hold_status = 'expired'`, hold.HoldID) == 1
	}, "the restarted worker to expire hold %d", hold.HoldID)
	e2e.Eventually(t, workerWait, func() bool {
		return env.Metric(t, "worker", "checkout_oldest_hold_past_expiry_seconds") == 0
	}, "the oldest-due gauge to return to 0")
	if n := env.Count(t, `SELECT count(*) FROM tickets WHERE ticket_id = $1 AND ticket_status = 'available'`, ticket); n != 1 {
		t.Errorf("ticket %d isn't available after the expiry", ticket)
	}
}

// refundWait bounds the waits of TestRefundWhileProviderDown: the refunds
// job wakes at most 30 s apart, a refund's tries at least 7 s apart
// (REFUND_RETRY_MIN's lower bound).
const refundWait = 90 * time.Second

// TestRefundWhileProviderDown cuts the link to fakepay, then a fan pays
// after their hold's time ran out, so the money is owed back (group 5's
// TestLatePaymentRefunded: the webhook still reaches the API). Checks that
// the worker's refunds job tries the refund and keeps trying with its
// backoff (refund_attempts_total{result="unavailable"} and the payment's
// refund_attempts rising, still owed, a WARN); after the restore, its next
// try succeeds and the payment is refunded, with no order. Slow (about a
// minute): REFUND_RETRY_MIN can't go below 7 s.
func TestRefundWhileProviderDown(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks(), e2e.Settings{"REFUND_RETRY_MIN": "7s", "REFUND_RETRY_MAX": "7s"})
	// The webhook logs the money it can't keep at ERROR, on purpose.
	env.AllowErrors(`payment succeeded but can't become an order; a refund is owed`)
	provider := env.Link(t, e2e.LinkProvider)
	p := startPaying(t, env)
	unavailable := env.Metric(t, "worker", "refund_attempts_total", "result", "unavailable")

	provider.Cut()

	env.ExpireHoldNow(t, p.hold.HoldID)
	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{}) // the fan reaches fakepay directly
	if owed := p.fan.WaitForPayment(t, p.payment.PaymentID, "succeeded"); owed.OrderID != nil {
		t.Fatalf("a late payment became order %d", *owed.OrderID)
	}
	// Waited on the metric: it counts a try once its call has failed, while
	// the payment's refund_attempts counts it at the claim, before the call.
	e2e.Eventually(t, refundWait, func() bool {
		return env.Metric(t, "worker", "refund_attempts_total", "result", "unavailable") >= unavailable+2
	}, "the refunds job to try the refund twice while fakepay is unreachable")
	if n := env.Count(t, `SELECT count(*) FROM payments WHERE payment_id = $1 AND refund_attempts >= 2 AND refund_due_at IS NOT NULL`,
		p.payment.PaymentID); n != 1 {
		t.Errorf("payment %d: fewer than 2 refund attempts recorded, or no refund owed", p.payment.PaymentID)
	}
	if !logged(env, "level=WARN", "refunds: the payment provider is unavailable") {
		t.Error("no WARN for the refunds the provider couldn't take")
	}

	provider.Restore()

	if refunded := p.fan.WaitForPaymentWithin(t, p.payment.PaymentID, "refunded", refundWait); refunded.OrderID != nil {
		t.Errorf("refunded payment has order %d", *refunded.OrderID)
	}
	if n := env.Count(t, `SELECT count(*) FROM orders`); n != 0 {
		t.Errorf("%d orders, want 0", n)
	}
}
