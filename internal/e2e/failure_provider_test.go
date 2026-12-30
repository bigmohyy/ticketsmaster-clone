package e2e_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 7, the provider (cases 8 to 11, docs/api-design.md 7.4): fakepay
// unreachable or hung when a fan starts paying, and its webhooks unable to
// reach the API.

// providerSessions counts fakepay's checkout sessions for the hold's
// payments (fakepay's reference is ours, payments.provider_payment_id):
// how many pages the fan could pay on.
func providerSessions(t *testing.T, env *e2e.Env, holdID int64) int64 {
	t.Helper()
	return env.Count(t, `SELECT count(*) FROM fakepay.sessions s
		JOIN payments p ON p.provider_payment_id = s.reference WHERE p.hold_id = $1`, holdID)
}

// retryPayment sends POST /payments again for a hold whose first try was
// refused (the payment row exists, pending without a page): 200 with that
// payment, now with its checkout page.
func retryPayment(t *testing.T, fan *e2e.Fan, holdID int64) e2e.Payment {
	t.Helper()
	var p e2e.Payment
	fan.Post(t, "/api/v1/payments", map[string]int64{"hold_id": holdID}).Expect(t, 200).JSON(t, &p)
	if p.Status != "pending" || p.SessionID() == "" {
		t.Fatalf("retried payment %+v; want pending with a checkout page", p)
	}
	return p
}

// payAndCheckOneOrder pays the payment on fakepay's page and checks that
// it ends in exactly one order: one payment row for the hold, one order
// for the fan, after fakepay has delivered everything.
func payAndCheckOneOrder(t *testing.T, env *e2e.Env, fan *e2e.Fan, payment e2e.Payment) {
	t.Helper()
	env.Fakepay.Complete(t, payment.SessionID(), e2e.Pay{})
	if paid := fan.WaitForPayment(t, payment.PaymentID, "succeeded"); paid.OrderID == nil {
		t.Fatalf("succeeded payment has no order: %+v", paid)
	}
	waitForDelivered(t, env, payment.SessionID())
	if n := env.Count(t, `SELECT count(*) FROM payments WHERE hold_id = $1`, payment.HoldID); n != 1 {
		t.Errorf("%d payments for the hold, want 1", n)
	}
	if n := env.Count(t, `SELECT count(*) FROM orders WHERE user_id = $1`, fan.UserID); n != 1 {
		t.Errorf("%d orders for the fan, want 1", n)
	}
}

// TestProviderDownAtPayment cuts the API's link to fakepay, then a fan
// starts paying. Checks the answer is 503 payment_provider_unavailable
// with Retry-After; that the hold is still active and no attempt was
// counted (the payment has no checkout page); that fakepay opened no
// session. After the restore, the fan's retry gets the same payment with
// its page (200), and paying ends in exactly one order.
func TestProviderDownAtPayment(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())
	provider := env.Link(t, e2e.LinkProvider)
	fan := env.NewFan(t)
	hold := fan.Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)

	provider.Cut()

	r := fan.Post(t, "/api/v1/payments", map[string]int64{"hold_id": hold.HoldID})
	r.ExpectError(t, 503, "payment_provider_unavailable")
	if got := r.Header.Get("Retry-After"); got == "" {
		t.Error("503 payment_provider_unavailable without Retry-After")
	}
	var h e2e.Hold
	fan.Get(t, fmt.Sprintf("/api/v1/holds/%d", hold.HoldID)).Expect(t, 200).JSON(t, &h)
	if h.Status != "active" {
		t.Errorf("hold %s after the refused payment, want active", h.Status)
	}
	if n := env.Count(t, `SELECT count(*) FROM payments WHERE hold_id = $1 AND checkout_url IS NOT NULL`, hold.HoldID); n != 0 {
		t.Errorf("%d payments with a page, want none: no attempt counted", n)
	}
	if n := providerSessions(t, env, hold.HoldID); n != 0 {
		t.Errorf("fakepay opened %d sessions through a cut link", n)
	}

	provider.Restore()

	payment := retryPayment(t, fan, hold.HoldID)
	payAndCheckOneOrder(t, env, fan, payment)
}

// TestProviderSlowerThanTimeout stalls the API's link to fakepay (fakepay
// receives nothing and answers nothing, as a hung provider), then a fan
// starts paying. Checks that the API gives up after its 5 s provider
// timeout with 503 payment_provider_unavailable, well within
// REQUEST_TIMEOUT. After the restore, the stalled request reaches fakepay
// late (it may open a session for our reference, or not); the fan's retry
// calls again with the same reference, so fakepay has exactly one session
// for the payment, the fan pays once, and there is exactly one order:
// payment idempotency when a call times out.
func TestProviderSlowerThanTimeout(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())
	provider := env.Link(t, e2e.LinkProvider)
	fan := env.NewFan(t)
	hold := fan.Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)

	provider.Stall()

	start := time.Now()
	fan.Post(t, "/api/v1/payments", map[string]int64{"hold_id": hold.HoldID}).ExpectError(t, 503, "payment_provider_unavailable")
	if took := time.Since(start); took < 4*time.Second || took > 12*time.Second {
		t.Errorf("the refused payment took %s; want the 5 s provider timeout, well under REQUEST_TIMEOUT (14 s here)", took)
	}

	provider.Restore()

	// The held request flows on now: give fakepay a moment to answer it,
	// so the retry below doesn't race it (fakepay copes with that too).
	time.Sleep(time.Second)
	t.Logf("fakepay sessions opened by the stalled request: %d", providerSessions(t, env, hold.HoldID))
	payment := retryPayment(t, fan, hold.HoldID)
	if n := providerSessions(t, env, hold.HoldID); n != 1 {
		t.Fatalf("fakepay has %d sessions for the payment, want 1", n)
	}
	payAndCheckOneOrder(t, env, fan, payment)
}

// TestWebhooksCantReachAPI cuts fakepay's link to the API's webhook, then
// the fan pays. Checks that fakepay retries (the success event's attempts
// rise, still pending) while the payment stays pending at the API. After
// the restore, within fakepay's retry window, the event is delivered and
// the payment ends in exactly one order.
func TestWebhooksCantReachAPI(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())
	webhook := env.Link(t, e2e.LinkWebhook)
	p := startPaying(t, env)

	webhook.Cut()

	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{})
	e2e.Eventually(t, 20*time.Second, func() bool {
		ev, ok := successEvent(t, env)
		return ok && ev.Status == "pending" && ev.Attempts >= 3
	}, "fakepay to retry the success event")
	if got := p.fan.Payment(t, p.payment.PaymentID); got.Status != "pending" {
		t.Fatalf("payment %s while no webhook can arrive, want pending", got.Status)
	}

	webhook.Restore()

	payAndCheckDelivered(t, env, p)
}

// TestWebhookEndpointDisabled cuts fakepay's link to the API's webhook
// long enough for fakepay to disable the endpoint (FAKEPAY_DISABLE_AFTER
// 500 ms here; 5 min by default). Checks that after the restore nothing
// is delivered while the endpoint is disabled (the payment still pending);
// that enabling it delivers the waiting success, which ends in exactly one
// order, within the payment's grace (after it, the late payment would be
// refunded: group 5's TestLatePaymentRefunded); and that resending the
// delivered event changes nothing (still one order, the event counted as a
// duplicate).
func TestWebhookEndpointDisabled(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks(), e2e.Settings{"FAKEPAY_DISABLE_AFTER": "500ms"})
	webhook := env.Link(t, e2e.LinkWebhook)
	p := startPaying(t, env)

	webhook.Cut()

	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{})
	e2e.Eventually(t, 20*time.Second, func() bool {
		return env.Count(t, `SELECT count(*) FROM fakepay.endpoints WHERE disabled`) == 1
	}, "fakepay to disable its webhook endpoint")
	if !logged(env, "level=WARN", "webhook endpoint disabled") {
		t.Error("no WARN when fakepay disabled the endpoint")
	}

	webhook.Restore()

	time.Sleep(2 * time.Second) // many delivery polls (every 50 ms here): none may send
	if got := p.fan.Payment(t, p.payment.PaymentID); got.Status != "pending" {
		t.Fatalf("payment %s while the endpoint is disabled, want pending", got.Status)
	}
	if ev, ok := successEvent(t, env); !ok || ev.Status != "pending" {
		t.Fatalf("success event %+v while the endpoint is disabled, want pending", ev)
	}

	env.Fakepay.EnableEndpoint(t)

	payAndCheckDelivered(t, env, p)
	ev, _ := successEvent(t, env)
	duplicates := env.Metric(t, "api", "payment_webhook_events_total", "result", "duplicate")
	env.Fakepay.Resend(t, ev.ID)                    // pending again once fakepay answers, its attempts back to 0
	waitForDelivered(t, env, p.payment.SessionID()) // sent again
	if n := env.Count(t, `SELECT count(*) FROM orders WHERE user_id = $1`, p.fan.UserID); n != 1 {
		t.Errorf("%d orders after the resend, want 1", n)
	}
	// The resent event was recognised as one already applied (the
	// payment_events dedup), not merely refused by the payment's status:
	// without the dedup the count would stay the same.
	if got := env.Metric(t, "api", "payment_webhook_events_total", "result", "duplicate"); got != duplicates+1 {
		t.Errorf("payment_webhook_events_total{result=duplicate} went from %v to %v after the resend; want one more", duplicates, got)
	}
}

// TestProviderAnswerLost holds fakepay's answers on the API's link
// (StallReplies): fakepay gets the API's request and opens the checkout
// session, but the answer never arrives, as when it is lost on the way
// back. Checks that the API gives up after its 5 s provider timeout (503
// payment_provider_unavailable) while fakepay already has the session;
// after the restore, the fan's retry sends the same reference and gets
// that same session (still one at fakepay, the same checkout page), so
// the fan pays once and there is exactly one order: payment idempotency
// when a call times out after the provider did the work.
func TestProviderAnswerLost(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())
	provider := env.Link(t, e2e.LinkProvider)
	fan := env.NewFan(t)
	hold := fan.Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)

	provider.StallReplies()

	fan.Post(t, "/api/v1/payments", map[string]int64{"hold_id": hold.HoldID}).ExpectError(t, 503, "payment_provider_unavailable")
	if n := providerSessions(t, env, hold.HoldID); n != 1 {
		t.Fatalf("fakepay has %d sessions after the lost answer, want 1 (it did the work)", n)
	}
	var opened string
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := env.DB.QueryRow(ctx, `SELECT s.id FROM fakepay.sessions s JOIN payments p ON p.provider_payment_id = s.reference
		WHERE p.hold_id = $1`, hold.HoldID).Scan(&opened); err != nil {
		t.Fatalf("fakepay's session: %v", err)
	}

	provider.Restore()

	payment := retryPayment(t, fan, hold.HoldID)
	if payment.SessionID() != opened {
		t.Fatalf("the retry got session %s, want the one fakepay opened, %s", payment.SessionID(), opened)
	}
	if n := providerSessions(t, env, hold.HoldID); n != 1 {
		t.Fatalf("fakepay has %d sessions after the retry, want 1", n)
	}
	payAndCheckOneOrder(t, env, fan, payment)
}

// successEvent returns fakepay's payment.succeeded event (each test has
// one payment), if there is one yet.
func successEvent(t *testing.T, env *e2e.Env) (e2e.FakepayEvent, bool) {
	t.Helper()
	for _, ev := range env.FakepayEvents(t) {
		if ev.Type == "payment.succeeded" {
			return ev, true
		}
	}
	return e2e.FakepayEvent{}, false
}

// payAndCheckDelivered waits for a payment already completed on fakepay
// to succeed with exactly one order once fakepay has delivered everything.
func payAndCheckDelivered(t *testing.T, env *e2e.Env, p paidHold) {
	t.Helper()
	if paid := p.fan.WaitForPayment(t, p.payment.PaymentID, "succeeded"); paid.OrderID == nil {
		t.Fatalf("succeeded payment has no order: %+v", paid)
	}
	waitForDelivered(t, env, p.payment.SessionID())
	if n := env.Count(t, `SELECT count(*) FROM orders WHERE user_id = $1`, p.fan.UserID); n != 1 {
		t.Errorf("%d orders for the fan, want 1", n)
	}
}
