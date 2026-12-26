package e2e_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/webhooksig"
)

// Group 4: a fan buys a ticket, through the real API, fakepay and its
// signed webhooks.

// paidHold is a fan with a hold on one on-sale ticket of the concert and a
// payment started for it (pending, with fakepay's checkout page).
type paidHold struct {
	fan     *e2e.Fan
	ticket  int64
	hold    e2e.Hold
	payment e2e.Payment
}

// startPaying signs a fan up, holds the first on-sale ticket of the
// concert, and starts paying for it.
func startPaying(t *testing.T, env *e2e.Env) paidHold {
	t.Helper()
	fan := env.NewFan(t)
	ticket := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]
	hold := fan.Hold(t, e2e.EventConcert, ticket)
	payment := fan.StartPayment(t, hold.HoldID)
	if payment.Status != "pending" || payment.Amount != hold.Total || payment.Amount <= 0 {
		t.Fatalf("new payment %+v for hold %+v", payment, hold)
	}
	return paidHold{fan: fan, ticket: ticket, hold: hold, payment: payment}
}

// waitForDelivered waits until fakepay has finished sending every webhook
// of the session (each outbox row delivered, every copy sent), so a test
// can check that a repeated or retried event changed nothing more.
func waitForDelivered(t *testing.T, env *e2e.Env, sessionID string) {
	t.Helper()
	e2e.Eventually(t, 20*time.Second, func() bool {
		return env.Count(t, `SELECT count(*) FROM fakepay.outbox
			WHERE session_id = $1 AND (status <> 'delivered' OR sent_copies < copies)`, sessionID) == 0 &&
			env.Count(t, `SELECT count(*) FROM fakepay.outbox WHERE session_id = $1`, sessionID) > 0
	}, "fakepay to deliver every event of session %s", sessionID)
}

// TestPurchase: a fan holds an on-sale ticket, starts paying (201) and
// pays on fakepay's page. Checks that the webhook turns the payment
// succeeded with an order; that the order, its receipt and the ticket
// (with its code) are the fan's; that the seat is gone from the seat map;
// and that the hold now answers 410 hold_converted.
func TestPurchase(t *testing.T) {
	env := e2e.Start(t)
	p := startPaying(t, env)
	if got := env.SeatStatus(t, p.ticket); got != "unavailable" {
		t.Fatalf("held seat shows %q, want unavailable", got)
	}

	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{})
	paid := p.fan.WaitForPayment(t, p.payment.PaymentID, "succeeded")
	if paid.OrderID == nil {
		t.Fatalf("succeeded payment has no order: %+v", paid)
	}
	orderID := *paid.OrderID

	// My orders: one, paid, for the hold's total.
	var orders struct {
		Orders []struct {
			OrderID     int64  `json:"order_id"`
			Status      string `json:"status"`
			Total       int64  `json:"total"`
			TicketCount int64  `json:"ticket_count"`
			Event       struct {
				EventID int64 `json:"event_id"`
			} `json:"event"`
		} `json:"orders"`
	}
	p.fan.Get(t, "/api/v1/orders").Expect(t, 200).JSON(t, &orders)
	if len(orders.Orders) != 1 {
		t.Fatalf("fan has %d orders, want 1: %+v", len(orders.Orders), orders)
	}
	o := orders.Orders[0]
	if o.OrderID != orderID || o.Status != "paid" || o.Total != p.hold.Total || o.TicketCount != 1 || o.Event.EventID != e2e.EventConcert {
		t.Errorf("order %+v, want order %d, paid, total %d, 1 ticket, event %d", o, orderID, p.hold.Total, e2e.EventConcert)
	}

	// The order's detail names the payment; the receipt lists the ticket
	// at the price held.
	var detail struct {
		Payment struct {
			PaymentID int64  `json:"payment_id"`
			Status    string `json:"status"`
		} `json:"payment"`
	}
	p.fan.Get(t, fmt.Sprintf("/api/v1/orders/%d", orderID)).Expect(t, 200).JSON(t, &detail)
	if detail.Payment.PaymentID != p.payment.PaymentID || detail.Payment.Status != "succeeded" {
		t.Errorf("order's payment %+v, want %d succeeded", detail.Payment, p.payment.PaymentID)
	}
	var receipt struct {
		Tickets []struct {
			TicketID int64 `json:"ticket_id"`
			Price    int64 `json:"price"`
		} `json:"tickets"`
	}
	p.fan.Get(t, fmt.Sprintf("/api/v1/orders/%d/tickets", orderID)).Expect(t, 200).JSON(t, &receipt)
	if len(receipt.Tickets) != 1 || receipt.Tickets[0].TicketID != p.ticket || receipt.Tickets[0].Price != p.hold.Tickets[0].Price {
		t.Errorf("receipt %+v, want ticket %d at %d", receipt.Tickets, p.ticket, p.hold.Tickets[0].Price)
	}

	// The ticket: valid, with its code (shown only here).
	var ticket struct {
		TicketID int64  `json:"ticket_id"`
		Status   string `json:"status"`
		OrderID  int64  `json:"order_id"`
		Code     string `json:"code"`
	}
	p.fan.Get(t, fmt.Sprintf("/api/v1/tickets/%d", p.ticket)).Expect(t, 200).JSON(t, &ticket)
	if ticket.Status != "valid" || ticket.OrderID != orderID || len(ticket.Code) != 26 {
		t.Errorf("ticket %+v, want valid, order %d, a 26-character code", ticket, orderID)
	}

	// Another fan sees none of it.
	other := env.NewFan(t)
	other.Get(t, fmt.Sprintf("/api/v1/orders/%d", orderID)).Expect(t, 404)
	other.Get(t, fmt.Sprintf("/api/v1/tickets/%d", p.ticket)).Expect(t, 404)

	if got := env.SeatStatus(t, p.ticket); got != "unavailable" {
		t.Errorf("sold seat shows %q, want unavailable", got)
	}
	p.fan.Get(t, fmt.Sprintf("/api/v1/holds/%d", p.hold.HoldID)).ExpectError(t, 410, "hold_converted")
}

// TestStartPaymentAgainWhilePending: a fan starts paying, then sends POST
// /payments again for the same hold (a double tap, or the app coming
// back). Checks that the second answer is 200 with the same payment and
// checkout page, not a second payment.
func TestStartPaymentAgainWhilePending(t *testing.T) {
	env := e2e.Start(t)
	p := startPaying(t, env)

	var again e2e.Payment
	p.fan.Post(t, "/api/v1/payments", map[string]int64{"hold_id": p.hold.HoldID}).Expect(t, 200).JSON(t, &again)
	if again.PaymentID != p.payment.PaymentID || again.SessionID() != p.payment.SessionID() || again.Status != "pending" {
		t.Errorf("second POST /payments gave %+v, want payment %d with session %s", again, p.payment.PaymentID, p.payment.SessionID())
	}
	if n := env.Count(t, `SELECT count(*) FROM payments WHERE hold_id = $1`, p.hold.HoldID); n != 1 {
		t.Errorf("%d payments for the hold, want 1", n)
	}
}

// TestHoldLockedWhilePaying: a fan starts paying for a hold of one ticket.
// Checks that adding a ticket to the hold, and releasing it, both answer
// 409 payment_in_progress while the checkout page is open, and that the
// hold is unchanged.
func TestHoldLockedWhilePaying(t *testing.T) {
	env := e2e.Start(t)
	p := startPaying(t, env)
	extra := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]

	holdPath := fmt.Sprintf("/api/v1/holds/%d", p.hold.HoldID)
	p.fan.Patch(t, holdPath, map[string]any{"add_ticket_ids": []int64{extra}}).ExpectError(t, 409, "payment_in_progress")
	p.fan.Delete(t, holdPath).ExpectError(t, 409, "payment_in_progress")

	var h e2e.Hold
	p.fan.Get(t, holdPath).Expect(t, 200).JSON(t, &h)
	if h.Status != "active" || len(h.Tickets) != 1 || h.Tickets[0].TicketID != p.ticket {
		t.Errorf("hold after the refusals: %+v, want active with ticket %d only", h, p.ticket)
	}
	if got := env.SeatStatus(t, extra); got != "available" {
		t.Errorf("the ticket the refused PATCH named shows %q, want available", got)
	}
}

// TestWebhookSentTwice: a fan pays and fakepay delivers the success event
// twice (send_twice). Checks that, once both copies are delivered, there
// is exactly one order, one sale row for the ticket, and one stored event.
func TestWebhookSentTwice(t *testing.T) {
	env := e2e.Start(t)
	p := startPaying(t, env)

	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{SendTwice: true})
	p.fan.WaitForPayment(t, p.payment.PaymentID, "succeeded")
	waitForDelivered(t, env, p.payment.SessionID())

	if n := env.Count(t, `SELECT count(*) FROM orders WHERE payment_id = $1`, p.payment.PaymentID); n != 1 {
		t.Errorf("%d orders for the payment, want 1", n)
	}
	if n := env.Count(t, `SELECT count(*) FROM ticket_orders WHERE ticket_id = $1`, p.ticket); n != 1 {
		t.Errorf("%d sale rows for ticket %d, want 1", n, p.ticket)
	}
	if n := env.Count(t, `SELECT count(*) FROM payment_events WHERE payment_id = $1`, p.payment.PaymentID); n != 1 {
		t.Errorf("%d stored events for the payment, want 1 (the copy is recognized by its event ID)", n)
	}
	if n := env.Count(t, `SELECT coalesce(max(sent_copies), 0) FROM fakepay.outbox WHERE session_id = $1`, p.payment.SessionID()); n != 2 {
		t.Errorf("fakepay sent %d copies, want 2", n)
	}
}

// TestWebhookRetried: a fan pays and fakepay acts as if its first three
// deliveries failed (fail_first_deliveries: 3), so it retries. Checks that
// the fourth attempt is delivered, the order arrives, and there is still
// one order.
func TestWebhookRetried(t *testing.T) {
	env := e2e.Start(t)
	p := startPaying(t, env)

	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{FailFirstDeliveries: 3})
	paid := p.fan.WaitForPayment(t, p.payment.PaymentID, "succeeded")
	if paid.OrderID == nil {
		t.Fatalf("succeeded payment has no order: %+v", paid)
	}
	waitForDelivered(t, env, p.payment.SessionID())

	const attempts = `SELECT count(*) FROM fakepay.deliveries d JOIN fakepay.outbox o ON o.id = d.outbox_id
		WHERE o.session_id = $1`
	if n := env.Count(t, attempts+` AND d.error LIKE 'simulated failure%'`, p.payment.SessionID()); n != 3 {
		t.Errorf("%d simulated failures, want 3", n)
	}
	if n := env.Count(t, attempts+` AND d.status_code BETWEEN 200 AND 299`, p.payment.SessionID()); n != 1 {
		t.Errorf("%d delivered attempts, want 1", n)
	}
	if n := env.Count(t, `SELECT count(*) FROM orders WHERE payment_id = $1`, p.payment.PaymentID); n != 1 {
		t.Errorf("%d orders for the payment, want 1", n)
	}
}

// TestPaymentDeclined: a fan's card is declined on fakepay's page. Checks
// that the payment becomes failed with no order, the hold stays active
// with its ticket, and the fan can start a new payment (201, a new one).
func TestPaymentDeclined(t *testing.T) {
	env := e2e.Start(t)
	p := startPaying(t, env)

	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{Outcome: "declined"})
	failed := p.fan.WaitForPayment(t, p.payment.PaymentID, "failed")
	if failed.OrderID != nil {
		t.Errorf("declined payment has order %d", *failed.OrderID)
	}

	var h e2e.Hold
	p.fan.Get(t, fmt.Sprintf("/api/v1/holds/%d", p.hold.HoldID)).Expect(t, 200).JSON(t, &h)
	if h.Status != "active" || len(h.Tickets) != 1 || h.Tickets[0].TicketID != p.ticket {
		t.Errorf("hold after the decline: %+v, want active with ticket %d", h, p.ticket)
	}

	retry := p.fan.StartPayment(t, p.hold.HoldID)
	if retry.PaymentID == p.payment.PaymentID || retry.SessionID() == p.payment.SessionID() {
		t.Errorf("new payment %+v reuses the declined one", retry)
	}
}

// TestForgedWebhookRefused: a fan starts paying; someone else posts a
// payment.succeeded event for that payment to our webhook, unsigned,
// signed with another secret, or signed correctly and then altered.
// Checks that each answers 401 invalid_signature and nothing changes: the
// payment stays pending, no event is stored, no order exists.
func TestForgedWebhookRefused(t *testing.T) {
	env := e2e.Start(t)
	p := startPaying(t, env)

	var reference string
	if err := env.DB.QueryRow(context.Background(), `SELECT reference FROM fakepay.sessions WHERE id = $1`,
		p.payment.SessionID()).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	body := fmt.Appendf(nil, `{"id":"evt_forged","type":"payment.succeeded","data":{"reference":%q,"session_id":%q,`+
		`"amount_cents":%d,"currency":"USD","paid_at":%q}}`,
		reference, p.payment.SessionID(), p.payment.Amount, time.Now().UTC().Format(time.RFC3339Nano))
	otherKey := bytes.Repeat([]byte{7}, 32)
	altered := bytes.Replace(body, []byte(`"evt_forged"`), []byte(`"evt_forgee"`), 1)

	cases := []struct {
		name, signature string
		body            []byte
	}{
		{"unsigned", "", body},
		{"another secret", webhooksig.Sign(otherKey, time.Now(), body), body},
		{"altered after signing", env.WebhookSignature(body), altered},
		// The right secret, ten minutes ago: past the 5-minute tolerance.
		{"too old", env.WebhookSignatureAt(body, time.Now().Add(-10*time.Minute)), body},
	}

	webhook := env.Anonymous()
	for _, c := range cases {
		req, err := http.NewRequest(http.MethodPost, env.APIURL+e2e.WebhookPath, bytes.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if c.signature != "" {
			req.Header.Set(webhooksig.Header, c.signature)
		}
		resp, err := webhook.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if resp.Status != 401 || resp.Error(t).Code != "invalid_signature" {
			t.Errorf("%s: status %d, body %s; want 401 invalid_signature", c.name, resp.Status, resp.Body)
		}
	}

	if got := p.fan.Payment(t, p.payment.PaymentID); got.Status != "pending" || got.OrderID != nil {
		t.Errorf("payment after the forgeries: %+v, want pending with no order", got)
	}
	if n := env.Count(t, `SELECT count(*) FROM payment_events`); n != 0 {
		t.Errorf("%d events stored, want 0", n)
	}
	if n := env.Count(t, `SELECT count(*) FROM orders`); n != 0 {
		t.Errorf("%d orders, want 0", n)
	}
}

// TestRefundAfterOrder: a fan buys a ticket, then the provider refunds the
// payment from its side (a merchant dashboard). Checks that the payment
// becomes refunded while the order stays paid and the ticket stays valid
// with its code: the expected state until Phase 4 (5.5e).
func TestRefundAfterOrder(t *testing.T) {
	env := e2e.Start(t)
	p := startPaying(t, env)
	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{})
	paid := p.fan.WaitForPayment(t, p.payment.PaymentID, "succeeded")
	if paid.OrderID == nil {
		t.Fatalf("succeeded payment has no order: %+v", paid)
	}

	env.Fakepay.Refund(t, p.payment.SessionID())
	refunded := p.fan.WaitForPayment(t, p.payment.PaymentID, "refunded")
	if refunded.OrderID == nil || *refunded.OrderID != *paid.OrderID {
		t.Errorf("refunded payment's order %v, want %d", refunded.OrderID, *paid.OrderID)
	}

	var order struct {
		Status  string `json:"status"`
		Payment struct {
			Status string `json:"status"`
		} `json:"payment"`
	}
	p.fan.Get(t, fmt.Sprintf("/api/v1/orders/%d", *paid.OrderID)).Expect(t, 200).JSON(t, &order)
	if order.Status != "paid" || order.Payment.Status != "refunded" {
		t.Errorf("order %+v, want paid with a refunded payment", order)
	}
	var ticket struct {
		Status string `json:"status"`
		Code   string `json:"code"`
	}
	p.fan.Get(t, fmt.Sprintf("/api/v1/tickets/%d", p.ticket)).Expect(t, 200).JSON(t, &ticket)
	if ticket.Status != "valid" || ticket.Code == "" {
		t.Errorf("ticket after the refund: %+v, want valid with its code", ticket)
	}
}
