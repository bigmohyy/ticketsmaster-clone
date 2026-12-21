package checkout

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// The webhook and the conversion (Step 5 design D4, D9, D10, D16, build
// step 4; the decisions of 2026-12-15).

// paying starts a payment with a checkout page for a new fan holding the
// tickets, and returns the fan, the hold, the payment and its reference.
func paying(t *testing.T, conn Conn, p *Payments, f fixture, name string, tickets ...int64) (int64, Hold, Payment, string) {
	t.Helper()
	userID, hold := heldFor(t, conn, f, name, tickets...)
	payment, _, err := p.StartPayment(context.Background(), userID, hold.ID)
	if err != nil || payment.CheckoutURL == nil {
		t.Fatalf("StartPayment: %+v, %v; want a payment with a page", payment, err)
	}
	return userID, hold, payment, paymentReference(t, conn, payment.ID)
}

// paymentReference is a payment's reference (provider_payment_id).
func paymentReference(t *testing.T, conn db.DBTX, paymentID int64) string {
	t.Helper()
	var ref string
	if err := conn.QueryRow(context.Background(), `SELECT provider_payment_id FROM payments WHERE payment_id = $1`, paymentID).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	return ref
}

// eventSeq makes event IDs no other test uses.
var eventSeq = newFixtureTag()

func eventID(name string) string { return "evt_" + eventSeq + "_" + name }

// succeeded is a payment.succeeded event for the payment, paid now.
func succeeded(id, ref string, cents int64) ProviderEvent {
	paid := time.Now()
	return ProviderEvent{ID: eventID(id), Type: EventPaymentSucceeded, Reference: ref, AmountCents: cents, Currency: "USD", PaidAt: &paid}
}

// otherEvent is an event of another type, without paid_at.
func otherEvent(id, typ, ref string, cents int64) ProviderEvent {
	return ProviderEvent{ID: eventID(id), Type: typ, Reference: ref, AmountCents: cents, Currency: "USD"}
}

// storedPayment is a payment as stored, for the tests.
type storedPayment struct {
	Status         string
	CheckoutURL    *string
	PaidAt         *time.Time
	RefundDue      bool
	Orders, Events int
}

func readPayment(t *testing.T, conn db.DBTX, paymentID int64) storedPayment {
	t.Helper()
	var p storedPayment
	var refundDue *time.Time
	err := conn.QueryRow(context.Background(), `
SELECT payment_status, checkout_url, paid_at, refund_due_at,
  (SELECT count(*) FROM orders o WHERE o.payment_id = p.payment_id),
  (SELECT count(*) FROM payment_events e WHERE e.payment_id = p.payment_id)
FROM payments p WHERE payment_id = $1`, paymentID).Scan(&p.Status, &p.CheckoutURL, &p.PaidAt, &refundDue, &p.Orders, &p.Events)
	if err != nil {
		t.Fatal(err)
	}
	p.RefundDue = refundDue != nil
	return p
}

// eventOutcomes lists a payment's stored events as "type:outcome", oldest
// first (payment_events.outcome, follow-up of build step 4, item 2).
func eventOutcomes(t *testing.T, conn db.DBTX, paymentID int64) string {
	t.Helper()
	var got string
	err := conn.QueryRow(context.Background(), `
SELECT coalesce(string_agg(replace(event_type, 'payment.', '') || ':' || outcome, ',' ORDER BY payment_event_id), '')
FROM payment_events WHERE payment_id = $1`, paymentID).Scan(&got)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// refundOwed says whether the refunds job would still give the payment's
// money back (payments_refund_due_idx's condition).
func refundOwed(t *testing.T, conn db.DBTX, paymentID int64) bool {
	t.Helper()
	var owed bool
	err := conn.QueryRow(context.Background(), `
SELECT refund_due_at IS NOT NULL AND payment_status <> 'refunded' FROM payments WHERE payment_id = $1`, paymentID).Scan(&owed)
	if err != nil {
		t.Fatal(err)
	}
	return owed
}

// soldTicket is a ticket as the sale left it.
type soldTicket struct {
	Status         string
	Owner, HoldID  *int64
	HeldPrice      *string
	Barcode        *string
	SalePrice      *string // its ticket_orders row's
	FromOrg, Order *int64
}

func readTicket(t *testing.T, conn db.DBTX, ticketID int64) soldTicket {
	t.Helper()
	var s soldTicket
	err := conn.QueryRow(context.Background(), `
SELECT t.ticket_status, t.owner_id, t.hold_id, t.held_price::text, t.barcode,
  o.sale_price::text, o.from_org_id, o.order_id
FROM tickets t LEFT JOIN ticket_orders o ON o.ticket_id = t.ticket_id
WHERE t.ticket_id = $1`, ticketID).Scan(&s.Status, &s.Owner, &s.HoldID, &s.HeldPrice, &s.Barcode, &s.SalePrice, &s.FromOrg, &s.Order)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var ticketCodeFormat = regexp.MustCompile(`^[A-Z2-7]{26}$`)

// A success converts the hold, all in one transaction (5.0): the payment
// succeeded with the signed paid_at (its page kept, no refund owed); one
// paid order for the payment's total; each ticket sold to the fan with
// its own 26-character code, its hold and held price cleared, and a
// ticket_orders row at its held price sold by the event's organization;
// the hold converted; the event recorded once; the seat cache cleared.
// The same event again is a duplicate that changes nothing, and POST
// /payments on the converted hold answers 200 with the payment (D7).
func TestWebhookConvertsAPaidHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	seats := &fakeSeatCache{}
	p, err := NewPayments(NewRepository(tx), &fakeProvider{}, seats, testPaymentPolicy)
	if err != nil {
		t.Fatal(err)
	}
	userID, hold, payment, ref := paying(t, tx, p, f, "buyer", f.tickets...)
	ev := succeeded("convert", ref, payment.AmountCents)

	result, err := p.HandleEvent(ctx, ev)
	if err != nil || result != EventProcessed {
		t.Fatalf("HandleEvent: %v, %v; want processed", result, err)
	}
	got := readPayment(t, tx, payment.ID)
	if got.Status != paymentSucceeded || got.PaidAt == nil || got.PaidAt.Sub(*ev.PaidAt).Abs() > time.Microsecond ||
		got.RefundDue || got.CheckoutURL == nil || got.Orders != 1 || got.Events != 1 {
		t.Fatalf("the payment: %+v; want succeeded at the event's paid_at, its page kept, no refund, one order, one event", got)
	}
	var orderUser int64
	var orderStatus, total string
	if err := tx.QueryRow(ctx, `SELECT user_id, order_status, total_amount::text FROM orders WHERE payment_id = $1`, payment.ID).
		Scan(&orderUser, &orderStatus, &total); err != nil || orderUser != userID || orderStatus != "paid" || total != "100.00" {
		t.Errorf("the order: user %d, %s, %s, %v; want the fan's, paid, 100.00", orderUser, orderStatus, total, err)
	}
	var org int64
	if err := tx.QueryRow(ctx, `SELECT org_id FROM events WHERE event_id = $1`, f.eventID).Scan(&org); err != nil {
		t.Fatal(err)
	}
	codes := map[string]bool{}
	for _, id := range f.tickets {
		s := readTicket(t, tx, id)
		if s.Status != "sold" || s.Owner == nil || *s.Owner != userID || s.HoldID != nil || s.HeldPrice != nil ||
			s.Barcode == nil || !ticketCodeFormat.MatchString(*s.Barcode) || s.SalePrice == nil || *s.SalePrice != "50.00" ||
			s.FromOrg == nil || *s.FromOrg != org || s.Order == nil {
			t.Errorf("ticket %d: %+v; want sold to the fan, no hold or held price, a code, sold at 50.00 by the organization", id, s)
			continue
		}
		codes[*s.Barcode] = true
	}
	if len(codes) != len(f.tickets) {
		t.Errorf("ticket codes %v; want one each, all different", codes)
	}
	// Every sold ticket has a sale row (build step 6 fixes, item 3):
	// GET /tickets reads its price through ticket_orders, an inner join,
	// so a sold ticket without one would vanish from the fan's list.
	var unsold int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM tickets t WHERE t.ticket_status = 'sold'
		AND NOT EXISTS (SELECT 1 FROM ticket_orders tor WHERE tor.ticket_id = t.ticket_id)`).Scan(&unsold); err != nil || unsold != 0 {
		t.Errorf("sold tickets without a ticket_orders row: %d, %v; want none", unsold, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusConverted {
		t.Errorf("the hold: %s; want converted", st)
	}
	if clears := seats.take(); len(clears) != 1 || clears[0].eventID != f.eventID {
		t.Errorf("seat cache clears %+v; want one for the event", clears)
	}

	again, err := p.HandleEvent(ctx, ev)
	if err != nil || again != EventDuplicate {
		t.Errorf("the same event again: %v, %v; want duplicate", again, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Orders != 1 || got.Events != 1 {
		t.Errorf("after the duplicate: %+v; want still one order, one event", got)
	}

	var orderID int64
	if err := tx.QueryRow(ctx, `SELECT order_id FROM orders WHERE payment_id = $1`, payment.ID).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	paid, created, err := p.StartPayment(ctx, userID, hold.ID)
	if err != nil || created || paid.ID != payment.ID || paid.Status != paymentSucceeded || paid.CheckoutURL == nil ||
		paid.OrderID == nil || *paid.OrderID != orderID {
		t.Errorf("POST /payments on the converted hold: %+v, created %v, %v; want 200 with the succeeded payment and order %d (D7)", paid, created, err, orderID)
	}
	if got, err := p.GetPayment(ctx, userID, payment.ID); err != nil || got.OrderID == nil || *got.OrderID != orderID {
		t.Errorf("GET /payments: %+v, %v; want order_id %d", got, err, orderID)
	}
}

// payment.failed (declined) and payment.expired fail a pending payment,
// its page kept (it was an attempt); the hold stays active with its
// tickets, so the fan can start another payment. An event that doesn't
// apply to the payment's state (a decline of a failed payment, under
// another ID) is recorded and ignored.
func TestWebhookFailsAPayment(t *testing.T) {
	for _, typ := range []string{EventPaymentFailed, EventPaymentExpired} {
		t.Run(typ, func(t *testing.T) {
			tx := testTx(t)
			ctx := context.Background()
			f := newFixture(t, tx, 1)
			p := newTestPayments(t, tx, &fakeProvider{})
			userID, hold, payment, ref := paying(t, tx, p, f, "declined", f.tickets[0])

			if result, err := p.HandleEvent(ctx, otherEvent("fail-"+typ, typ, ref, payment.AmountCents)); err != nil || result != EventProcessed {
				t.Fatalf("HandleEvent: %v, %v; want processed", result, err)
			}
			if got := readPayment(t, tx, payment.ID); got.Status != paymentFailed || got.CheckoutURL == nil || got.RefundDue || got.Events != 1 {
				t.Fatalf("the payment: %+v; want failed, its page kept", got)
			}
			if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
				t.Errorf("the hold: %s; want still active", st)
			}
			if state, _ := ticketState(t, tx, f.tickets[0]); state != "held" {
				t.Errorf("the ticket: %s; want still held", state)
			}
			logs := captureLogs(t)
			if result, err := p.HandleEvent(ctx, otherEvent("again-"+typ, typ, ref, payment.AmountCents)); err != nil || result != EventIgnored {
				t.Errorf("another such event: %v, %v; want ignored", result, err)
			}
			if got := readPayment(t, tx, payment.ID); got.Status != paymentFailed || got.Events != 2 {
				t.Errorf("after it: %+v; want still failed, the event recorded", got)
			}
			if !strings.Contains(logs.String(), "doesn't apply to the payment's state") {
				t.Errorf("logs %q; want the ignored event logged", logs)
			}
			next, created, err := p.StartPayment(ctx, userID, hold.ID)
			if err != nil || !created || next.ID == payment.ID {
				t.Errorf("a new payment after the failure: %+v, created %v, %v; want a new one", next, created, err)
			}
		})
	}
}

// payment.refunded of a payment that became an order (decision 3 of
// 2026-12-15, option A): the payment is refunded but the order and its
// tickets stay as they are, logged at WARN; POST /payments on the hold
// then answers 200 with the refunded payment.
func TestWebhookRefund(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	userID, hold, payment, ref := paying(t, tx, p, f, "refunded", f.tickets[0])
	if _, err := p.HandleEvent(ctx, succeeded("refund-success", ref, payment.AmountCents)); err != nil {
		t.Fatal(err)
	}
	logs := captureLogs(t)
	if result, err := p.HandleEvent(ctx, otherEvent("refund", EventPaymentRefunded, ref, payment.AmountCents)); err != nil || result != EventProcessed {
		t.Fatalf("the refund: %v, %v; want processed", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentRefunded || got.Orders != 1 || got.Events != 2 {
		t.Errorf("the payment: %+v; want refunded, its order kept", got)
	}
	if s := readTicket(t, tx, f.tickets[0]); s.Status != "sold" || *s.Owner != userID {
		t.Errorf("the ticket: %+v; want still sold to the fan", s)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "after its order was created") {
		t.Errorf("logs %q; want a WARN that the order kept its tickets", logs)
	}
	if result, err := p.HandleEvent(ctx, otherEvent("refund-again", EventPaymentRefunded, ref, payment.AmountCents)); err != nil || result != EventIgnored {
		t.Errorf("a second refund: %v, %v; want ignored", result, err)
	}
	if got := eventOutcomes(t, tx, payment.ID); got != "succeeded:applied,refunded:applied,refunded:ignored" {
		t.Errorf("the events: %s; want the success and the refund applied, the second refund ignored", got)
	}
	// POST /payments on the converted hold still answers 200 with the
	// payment that paid for it, read through its order: refunded now
	// (review of build step 4, call 1).
	paid, created, err := p.StartPayment(ctx, userID, hold.ID)
	if err != nil || created || paid.ID != payment.ID || paid.Status != paymentRefunded || paid.OrderID == nil {
		t.Errorf("POST /payments after the refund: %+v, created %v, %v; want 200, the refunded payment with its order_id", paid, created, err)
	}
}

// A success that can't become an order still succeeds the payment, with
// a refund owed (refund_due_at, decision 1 of 2026-12-15); a hold still
// active ends and frees its tickets (released, or expired when past its
// expiry); no order. Paid in time but delivered after the hold's expiry,
// before the worker ran, it converts (D9: paid_at <= expires_at).
func TestWebhookSuccessThatCantBecomeAnOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T, tx Conn, f fixture, hold Hold, ev *ProviderEvent)
		convert bool
		hold    string // the hold's status after
		logs    string // ERROR or WARN
		reason  string // logged
	}{
		{name: "the hold ended under its pending payment", setup: func(t *testing.T, tx Conn, f fixture, hold Hold, ev *ProviderEvent) {
			// Nothing ends a hold under a pending payment any more (the
			// worker fails an abandoned one with it, build step 5); the
			// check stays, for rows from before.
			exec(t, tx, `UPDATE holds SET hold_status = 'expired', ended_at = now(), expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
			exec(t, tx, `UPDATE tickets SET ticket_status = 'available', hold_id = NULL, held_price = NULL WHERE hold_id = $1`, hold.ID)
		}, hold: statusExpired, logs: "level=WARN", reason: refundHoldEnded},
		{name: "paid after the hold's expiry", setup: func(t *testing.T, tx Conn, f fixture, hold Hold, ev *ProviderEvent) {
			exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1`, hold.ID)
		}, hold: statusExpired, logs: "level=WARN", reason: refundPaidLate},
		{name: "paid in time, delivered late", setup: func(t *testing.T, tx Conn, f fixture, hold Hold, ev *ProviderEvent) {
			exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1`, hold.ID)
			paid := time.Now().Add(-2 * time.Minute)
			ev.PaidAt = &paid
		}, convert: true, hold: statusConverted},
		{name: "paid exactly at the hold's expiry", setup: func(t *testing.T, tx Conn, f fixture, hold Hold, ev *ProviderEvent) {
			var expiresAt time.Time
			if err := tx.QueryRow(context.Background(),
				`UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1 RETURNING expires_at`, hold.ID).Scan(&expiresAt); err != nil {
				t.Fatal(err)
			}
			ev.PaidAt = &expiresAt // D9: paid_at <= expires_at
		}, convert: true, hold: statusConverted},
		{name: "the event was cancelled", setup: func(t *testing.T, tx Conn, f fixture, hold Hold, ev *ProviderEvent) {
			exec(t, tx, `UPDATE events SET event_status = 'cancelled' WHERE event_id = $1`, f.eventID)
		}, hold: statusReleased, logs: "level=WARN", reason: refundEventCancelled},
		{name: "another amount", setup: func(t *testing.T, tx Conn, f fixture, hold Hold, ev *ProviderEvent) {
			ev.AmountCents++
		}, hold: statusReleased, logs: "level=ERROR", reason: refundAmountMismatch},
		{name: "another currency", setup: func(t *testing.T, tx Conn, f fixture, hold Hold, ev *ProviderEvent) {
			ev.Currency = "EUR"
		}, hold: statusReleased, logs: "level=ERROR", reason: refundAmountMismatch},
		{name: "the hold's tickets changed", setup: func(t *testing.T, tx Conn, f fixture, hold Hold, ev *ProviderEvent) {
			exec(t, tx, `UPDATE tickets SET held_price = 1 WHERE hold_id = $1`, hold.ID)
		}, hold: statusReleased, logs: "level=ERROR", reason: refundTicketsChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			ctx := context.Background()
			f := newFixture(t, tx, 1)
			seats := &fakeSeatCache{}
			p, err := NewPayments(NewRepository(tx), &fakeProvider{}, seats, testPaymentPolicy)
			if err != nil {
				t.Fatal(err)
			}
			_, hold, payment, ref := paying(t, tx, p, f, "late", f.tickets[0])
			ev := succeeded("cant-"+tc.name, ref, payment.AmountCents)
			tc.setup(t, tx, f, hold, &ev)
			logs := captureLogs(t)
			// Everything is logged after the commit (the tickets-don't-add-up
			// ERROR included: follow-up of build step 4, item 8): nothing yet
			// when the transaction is about to commit.
			beforeCommit := "unset"
			p.hooks.webhookBeforeCommit = func() { beforeCommit = logs.String() }
			if result, err := p.HandleEvent(ctx, ev); err != nil || result != EventProcessed {
				t.Fatalf("HandleEvent: %v, %v; want processed", result, err)
			}
			if beforeCommit != "" {
				t.Errorf("logged before the commit: %q; want nothing until it", beforeCommit)
			}
			got := readPayment(t, tx, payment.ID)
			if st, _ := holdStatus(t, tx, hold.ID); st != tc.hold {
				t.Errorf("the hold: %s; want %s", st, tc.hold)
			}
			ticket := readTicket(t, tx, f.tickets[0])
			if tc.convert {
				if got.Status != paymentSucceeded || got.RefundDue || got.Orders != 1 || ticket.Status != "sold" {
					t.Errorf("payment %+v, ticket %+v; want converted", got, ticket)
				}
				return
			}
			if got.Status != paymentSucceeded || !got.RefundDue || got.PaidAt == nil || got.Orders != 0 {
				t.Errorf("the payment: %+v; want succeeded, a refund owed, no order", got)
			}
			if ticket.Status != "available" || ticket.Order != nil {
				t.Errorf("the ticket: %+v; want available, never sold", ticket)
			}
			if !strings.Contains(logs.String(), tc.logs) || !strings.Contains(logs.String(), "a refund is owed") ||
				!strings.Contains(logs.String(), "reason="+tc.reason) || strings.Count(logs.String(), "a refund is owed") != 1 {
				t.Errorf("logs %q; want one %s line, a refund owed, reason=%s", logs, tc.logs, tc.reason)
			}
			if tc.reason == refundTicketsChanged && !strings.Contains(logs.String(), "tickets_cents=100 payment_cents=5000") {
				t.Errorf("logs %q; want the tickets' and the payment's cents", logs)
			}
			if tc.hold != statusExpired || tc.name == "paid after the hold's expiry" {
				if clears := seats.take(); len(clears) != 1 {
					t.Errorf("seat cache clears %+v; want one (the freed ticket)", clears)
				}
			}
		})
	}
}

// Money arriving on a payment we had already failed is owed back
// (refund_due_at, paid_at); the status stays failed. The provider's
// refund then refunds it.
func TestWebhookSuccessOnAFailedPayment(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, hold, payment, ref := paying(t, tx, p, f, "gave_up", f.tickets[0])
	if _, err := p.HandleEvent(ctx, otherEvent("gave-up-expired", EventPaymentExpired, ref, payment.AmountCents)); err != nil {
		t.Fatal(err)
	}
	if result, err := p.HandleEvent(ctx, succeeded("gave-up-paid", ref, payment.AmountCents)); err != nil || result != EventProcessed {
		t.Fatalf("HandleEvent: %v, %v; want processed", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentFailed || !got.RefundDue || got.PaidAt == nil || got.Orders != 0 {
		t.Errorf("the payment: %+v; want failed, paid, a refund owed, no order", got)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
		t.Errorf("the hold: %s; want untouched (active)", st)
	}
	// A second success on it, under another event ID (follow-up 2, item
	// 6): ignored, owed once, no second "a refund is owed" line.
	logs := captureLogs(t)
	if result, err := p.HandleEvent(ctx, succeeded("gave-up-paid-again", ref, payment.AmountCents)); err != nil || result != EventIgnored {
		t.Errorf("a second success: %v, %v; want ignored", result, err)
	}
	if strings.Contains(logs.String(), "a refund is owed") || !strings.Contains(logs.String(), "doesn't apply to the payment's state") {
		t.Errorf("logs %q; want the second success logged as ignored, no refund owed again", logs)
	}
	if got := eventOutcomes(t, tx, payment.ID); got != "expired:applied,succeeded:applied,succeeded:ignored" {
		t.Errorf("the events: %s; want the second success ignored", got)
	}
	if result, err := p.HandleEvent(ctx, otherEvent("gave-up-refund", EventPaymentRefunded, ref, payment.AmountCents)); err != nil || result != EventProcessed {
		t.Errorf("its refund: %v, %v; want processed", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentRefunded {
		t.Errorf("after the refund: %+v; want refunded", got)
	}
	// A refund of a failed payment that owed nothing is parked: stored,
	// 2xx, the payment unchanged.
	f2 := newFixture(t, tx, 1)
	_, _, payment2, ref2 := paying(t, tx, p, f2, "nothing_owed", f2.tickets[0])
	if _, err := p.HandleEvent(ctx, otherEvent("nothing-declined", EventPaymentFailed, ref2, payment2.AmountCents)); err != nil {
		t.Fatal(err)
	}
	if result, err := p.HandleEvent(ctx, otherEvent("nothing-refund", EventPaymentRefunded, ref2, payment2.AmountCents)); err != nil || result != EventParked {
		t.Errorf("a refund of a failed payment owing nothing: %v, %v; want parked", result, err)
	}
	if got := readPayment(t, tx, payment2.ID); got.Status != paymentFailed || got.RefundDue || got.Events != 2 {
		t.Errorf("after the refund owing nothing: %+v; want still failed, nothing owed, the refund stored", got)
	}
}

// The state machine (review of build step 4, call 2; follow-up, item 2):
// payment.refunded arriving before a late payment.succeeded, on a payment
// we had failed, is parked (stored, 2xx); the success owes the money back
// (refund_due_at) and, in the same transaction, applies the parked refund:
// the payment is refunded and nothing is owed any more (one refund, the
// provider's, not a second one by the refunds job). The refund's
// redelivery is a duplicate.
func TestWebhookRefundBeforeALateSuccess(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, _, payment, ref := paying(t, tx, p, f, "refund_first", f.tickets[0])
	if _, err := p.HandleEvent(ctx, otherEvent("rf-expired", EventPaymentExpired, ref, payment.AmountCents)); err != nil {
		t.Fatal(err)
	}
	refund := otherEvent("rf-refund", EventPaymentRefunded, ref, payment.AmountCents)
	if result, err := p.HandleEvent(ctx, refund); err != nil || result != EventParked {
		t.Fatalf("the early refund: %v, %v; want parked", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentFailed || got.RefundDue || got.Events != 2 {
		t.Fatalf("after the early refund: %+v; want still failed, nothing owed, the refund stored", got)
	}
	logs := captureLogs(t)
	if result, err := p.HandleEvent(ctx, succeeded("rf-paid", ref, payment.AmountCents)); err != nil || result != EventProcessed {
		t.Fatalf("the late success: %v, %v; want processed", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentRefunded || got.PaidAt == nil || got.Orders != 0 || got.Events != 3 {
		t.Errorf("after the late success: %+v; want refunded by the parked refund, paid, no order", got)
	}
	if refundOwed(t, tx, payment.ID) {
		t.Error("a refund is still owed; want nothing left for the refunds job")
	}
	if got := eventOutcomes(t, tx, payment.ID); got != "expired:applied,refunded:applied,succeeded:applied" {
		t.Errorf("the events: %s; want all three applied", got)
	}
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "already refunded by the provider") ||
		!strings.Contains(got, "nothing is owed") || !strings.Contains(got, "reason="+refundAlreadyFailed) || strings.Contains(got, "a refund is owed") {
		t.Errorf("logs %q; want one line: already refunded, nothing owed, with the reason (follow-up 2, item 2)", got)
	}
	if result, err := p.HandleEvent(ctx, refund); err != nil || result != EventDuplicate {
		t.Errorf("the refund redelivered: %v, %v; want a duplicate", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentRefunded || got.Events != 3 {
		t.Errorf("after the redelivery: %+v; want still refunded, three events", got)
	}
}

// A refund that overtakes the success of the hold's pending payment (the
// owner's rule, follow-up 2 of build step 4, item 1): parked, 2xx, and in
// the same transaction the payment fails and the hold is released, its
// ticket free again; the redelivery is a duplicate. The success then finds
// a failed payment and the parked refund: refunded, nothing owed, no
// order, logged in one line that never says a refund is owed (item 2).
func TestWebhookRefundParkedBeforeTheSuccess(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, hold, payment, ref := paying(t, tx, p, f, "parked", f.tickets[0])
	refund := otherEvent("parked-refund", EventPaymentRefunded, ref, payment.AmountCents)
	logs := captureLogs(t)
	if result, err := p.HandleEvent(ctx, refund); err != nil || result != EventParked {
		t.Fatalf("the early refund: %v, %v; want parked", result, err)
	}
	if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "hold_status="+statusReleased) {
		t.Errorf("logs %q; want a WARN that the payment failed and its hold was released", got)
	}
	if result, err := p.HandleEvent(ctx, refund); err != nil || result != EventDuplicate {
		t.Fatalf("its redelivery: %v, %v; want a duplicate", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentFailed || got.RefundDue || got.Events != 1 {
		t.Fatalf("after the early refund: %+v; want failed, nothing owed, the refund stored once", got)
	}
	if got := eventOutcomes(t, tx, payment.ID); got != "refunded:parked" {
		t.Fatalf("the events: %s; want the refund parked", got)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusReleased {
		t.Errorf("the hold: %s; want released", st)
	}
	if s := readTicket(t, tx, f.tickets[0]); s.Status != "available" || s.Owner != nil {
		t.Errorf("the ticket: %+v; want available again", s)
	}
	logs = captureLogs(t)
	if result, err := p.HandleEvent(ctx, succeeded("parked-success", ref, payment.AmountCents)); err != nil || result != EventProcessed {
		t.Fatalf("the success: %v, %v; want processed", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentRefunded || got.Orders != 0 || got.PaidAt == nil || got.Events != 2 {
		t.Errorf("the payment: %+v; want refunded, paid, no order", got)
	}
	if refundOwed(t, tx, payment.ID) {
		t.Error("a refund is still owed; want one refund only")
	}
	if got := eventOutcomes(t, tx, payment.ID); got != "refunded:applied,succeeded:applied" {
		t.Errorf("the events: %s; want both applied", got)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusReleased {
		t.Errorf("the hold: %s; want still released", st)
	}
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "already refunded by the provider") ||
		!strings.Contains(got, "nothing is owed") || strings.Contains(got, "a refund is owed") {
		t.Errorf("logs %q; want one line: already refunded, nothing owed", got)
	}
}

// An early refund on a hold already past its expiry (the worker not yet
// run) ends it as expired, not released (follow-up 2, item 1).
func TestWebhookEarlyRefundPastTheExpiry(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, hold, payment, ref := paying(t, tx, p, f, "refund_late_hold", f.tickets[0])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
	if result, err := p.HandleEvent(ctx, otherEvent("late-hold-refund", EventPaymentRefunded, ref, payment.AmountCents)); err != nil || result != EventParked {
		t.Fatalf("the early refund: %v, %v; want parked", result, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusExpired {
		t.Errorf("the hold: %s; want expired", st)
	}
	if s := readTicket(t, tx, f.tickets[0]); s.Status != "available" {
		t.Errorf("the ticket: %+v; want available again", s)
	}
}

// A refund parked on a still-pending payment by the code before
// follow-up 2 (which only parked it), met by a success with another
// amount: the payment is refunded, nothing owed, and the one line stays at
// ERROR for the wrong amount, never saying a refund is owed (item 2).
func TestWebhookParkedRefundAndAWrongAmount(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, _, payment, ref := paying(t, tx, p, f, "parked_wrong", f.tickets[0])
	exec(t, tx, `INSERT INTO payment_events (provider_id, provider_event_id, payment_id, event_type, outcome)
SELECT provider_id, $2, payment_id, 'payment.refunded', 'parked' FROM payments WHERE payment_id = $1`, payment.ID, eventID("old-parked"))
	logs := captureLogs(t)
	if result, err := p.HandleEvent(ctx, succeeded("parked-wrong-paid", ref, payment.AmountCents+1)); err != nil || result != EventProcessed {
		t.Fatalf("the success: %v, %v; want processed", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentRefunded || got.Orders != 0 || refundOwed(t, tx, payment.ID) {
		t.Errorf("the payment: %+v; want refunded, no order, nothing owed", got)
	}
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=ERROR") ||
		!strings.Contains(got, "reason="+refundAmountMismatch) || strings.Contains(got, "a refund is owed") {
		t.Errorf("logs %q; want one ERROR line with the reason, nothing owed", got)
	}
}

// A refund of an earlier payment while another pays (follow-up 2, item 1):
// payment A declined, payment B pending on the same hold. A's refund is
// only parked: A is failed already, and the hold is B's now, so it stays
// active with its ticket held and B untouched.
func TestWebhookRefundOfAFailedPaymentWhileAnotherPays(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	userID, hold, a, refA := paying(t, tx, p, f, "a_then_b", f.tickets[0])
	if _, err := p.HandleEvent(ctx, otherEvent("ab-declined", EventPaymentFailed, refA, a.AmountCents)); err != nil {
		t.Fatal(err)
	}
	b, _, err := p.StartPayment(ctx, userID, hold.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := p.HandleEvent(ctx, otherEvent("ab-a-refund", EventPaymentRefunded, refA, a.AmountCents)); err != nil || result != EventParked {
		t.Fatalf("A's refund: %v, %v; want parked", result, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
		t.Errorf("the hold: %s; want still active (B's)", st)
	}
	if s := readTicket(t, tx, f.tickets[0]); s.Status != "held" {
		t.Errorf("the ticket: %+v; want still held", s)
	}
	if got := readPayment(t, tx, b.ID); got.Status != paymentPending {
		t.Errorf("payment B: %+v; want still pending", got)
	}
	if got := readPayment(t, tx, a.ID); got.Status != paymentFailed || got.RefundDue {
		t.Errorf("payment A: %+v; want still failed, nothing owed", got)
	}
	// B can still pay for the hold.
	if result, err := p.HandleEvent(ctx, succeeded("ab-b-paid", paymentReference(t, tx, b.ID), b.AmountCents)); err != nil || result != EventProcessed {
		t.Fatalf("B's success: %v, %v; want processed", result, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusConverted {
		t.Errorf("the hold: %s; want converted by B", st)
	}
}

// Two refunds parked before the success (under two event IDs): the
// success applies the oldest and ignores the other, since the provider
// refunds a payment once; the payment is refunded once, nothing owed.
func TestWebhookTwoParkedRefunds(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, _, payment, ref := paying(t, tx, p, f, "two_parked", f.tickets[0])
	for _, id := range []string{"two-parked-1", "two-parked-2"} {
		if result, err := p.HandleEvent(ctx, otherEvent(id, EventPaymentRefunded, ref, payment.AmountCents)); err != nil || result != EventParked {
			t.Fatalf("refund %s: %v, %v; want parked", id, result, err)
		}
	}
	if _, err := p.HandleEvent(ctx, succeeded("two-parked-paid", ref, payment.AmountCents)); err != nil {
		t.Fatal(err)
	}
	if got := eventOutcomes(t, tx, payment.ID); got != "refunded:applied,refunded:ignored,succeeded:applied" {
		t.Errorf("the events: %s; want the first refund applied, the second ignored", got)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentRefunded || refundOwed(t, tx, payment.ID) {
		t.Errorf("the payment: %+v; want refunded, nothing owed", got)
	}
}

// A refund whose payment never succeeds (follow-up of build step 4, item
// 2): parked, failing the pending payment and releasing its hold
// (follow-up 2, item 1); the provider's expiry then finds it failed
// already (ignored). It stays failed, owes nothing, and the refund stays
// parked. Every answer is 2xx.
func TestWebhookRefundWithNoSuccessEver(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, _, payment, ref := paying(t, tx, p, f, "never_paid", f.tickets[0])
	refund := otherEvent("never-refund", EventPaymentRefunded, ref, payment.AmountCents)
	for _, step := range []struct {
		ev   ProviderEvent
		want EventResult
	}{
		{refund, EventParked},
		{otherEvent("never-expired", EventPaymentExpired, ref, payment.AmountCents), EventIgnored},
		{refund, EventDuplicate},
	} {
		if result, err := p.HandleEvent(ctx, step.ev); err != nil || result != step.want {
			t.Fatalf("%s: %v, %v; want %s", step.ev.Type, result, err, step.want)
		}
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentFailed || got.RefundDue || got.PaidAt != nil {
		t.Errorf("the payment: %+v; want failed, nothing owed, never paid", got)
	}
	if got := eventOutcomes(t, tx, payment.ID); got != "refunded:parked,expired:ignored" {
		t.Errorf("the events: %s; want the refund still parked", got)
	}
}

// A refund of a payment that didn't become the order (follow-up of build
// step 4, item 4): payment A, declined, then paid late (a refund owed),
// and payment B converting the hold. A's refund refunds A without the
// "after its order" WARN: the hold's order is B's, not A's.
func TestWebhookRefundOfAnotherPaymentOnAConvertedHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	userID, hold, a, refA := paying(t, tx, p, f, "two_payments", f.tickets[0])
	if _, err := p.HandleEvent(ctx, otherEvent("a-declined", EventPaymentFailed, refA, a.AmountCents)); err != nil {
		t.Fatal(err)
	}
	b, _, err := p.StartPayment(ctx, userID, hold.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.HandleEvent(ctx, succeeded("b-paid", paymentReference(t, tx, b.ID), b.AmountCents)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.HandleEvent(ctx, succeeded("a-paid-late", refA, a.AmountCents)); err != nil {
		t.Fatal(err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusConverted {
		t.Fatalf("the hold: %s; want converted by B", st)
	}
	logs := captureLogs(t)
	if result, err := p.HandleEvent(ctx, otherEvent("a-refund", EventPaymentRefunded, refA, a.AmountCents)); err != nil || result != EventProcessed {
		t.Fatalf("A's refund: %v, %v; want processed", result, err)
	}
	if got := readPayment(t, tx, a.ID); got.Status != paymentRefunded || got.Orders != 0 {
		t.Errorf("payment A: %+v; want refunded, no order", got)
	}
	if got := readPayment(t, tx, b.ID); got.Status != paymentSucceeded || got.Orders != 1 {
		t.Errorf("payment B: %+v; want still succeeded with its order", got)
	}
	if strings.Contains(logs.String(), "after its order was created") || !strings.Contains(logs.String(), "event applied") {
		t.Errorf("logs %q; want A's refund logged as applied, without the after-its-order WARN", logs)
	}
}

// A second success under another event ID changes nothing (ignored).
func TestWebhookSecondSuccessIsIgnored(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, _, payment, ref := paying(t, tx, p, f, "twice", f.tickets[0])
	if _, err := p.HandleEvent(ctx, succeeded("first", ref, payment.AmountCents)); err != nil {
		t.Fatal(err)
	}
	if result, err := p.HandleEvent(ctx, succeeded("second", ref, payment.AmountCents)); err != nil || result != EventIgnored {
		t.Errorf("a second success: %v, %v; want ignored", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Orders != 1 || got.RefundDue {
		t.Errorf("after it: %+v; want one order, nothing owed", got)
	}
}

// An unknown reference is recorded with no payment and ignored (2xx,
// D16), a redelivery a duplicate; an unknown type is ignored and not
// recorded; a malformed event (a success without paid_at, an over-long
// reference) whose reference isn't ours is 2xx, recorded with no payment
// as ignored, logged at ERROR (follow-up 2, item 5; for one of our
// payments: TestWebhookSuccessWithoutPaidAt).
func TestWebhookUnknownAndInvalidEvents(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	p := newTestPayments(t, tx, &fakeProvider{})
	unknown := succeeded("unknown-ref", "pay_nobody", 100)
	logs := captureLogs(t)
	if result, err := p.HandleEvent(ctx, unknown); err != nil || result != EventIgnored {
		t.Fatalf("an unknown reference: %v, %v; want ignored", result, err)
	}
	var stored int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM payment_events WHERE provider_event_id = $1 AND payment_id IS NULL AND outcome = 'ignored'`, unknown.ID).Scan(&stored); err != nil || stored != 1 {
		t.Errorf("stored %d, %v; want the event recorded with no payment, ignored", stored, err)
	}
	if !strings.Contains(logs.String(), "no payment has this reference") {
		t.Errorf("logs %q; want the unknown reference logged", logs)
	}
	if result, err := p.HandleEvent(ctx, unknown); err != nil || result != EventDuplicate {
		t.Errorf("it again: %v, %v; want duplicate", result, err)
	}
	strange := otherEvent("strange", "payment.disputed", "pay_nobody", 100)
	if result, err := p.HandleEvent(ctx, strange); err != nil || result != EventIgnored {
		t.Errorf("an unknown type: %v, %v; want ignored", result, err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM payment_events WHERE provider_event_id = $1`, strange.ID).Scan(&stored); err != nil || stored != 0 {
		t.Errorf("stored %d, %v; want an unknown type not recorded", stored, err)
	}
	// An unknown type is ignored whatever its fields (D16).
	long := strings.Repeat("x", maxEventField+1)
	if result, err := p.HandleEvent(ctx, otherEvent(long, long, long, 100)); err != nil || result != EventIgnored {
		t.Errorf("an unknown type with over-long fields: %v, %v; want ignored", result, err)
	}

	// A signed event that can never be valid (follow-up 2 of build step 4,
	// item 5): 2xx, stored as ignored with no payment, logged at ERROR; a
	// redelivery a duplicate. The handler sets Malformed
	// (webhookEvent.Validate); a success without paid_at is caught here
	// too, for any caller.
	for _, ev := range []ProviderEvent{
		func() ProviderEvent { e := succeeded("no-paid-at", "pay_x", 100); e.PaidAt = nil; return e }(),
		func() ProviderEvent {
			e := otherEvent("long-ref", EventPaymentFailed, long, 100)
			e.Malformed = "The event needs the payment's reference, of at most 255 characters."
			return e
		}(),
	} {
		logs := captureLogs(t)
		if result, err := p.HandleEvent(ctx, ev); err != nil || result != EventIgnored {
			t.Errorf("%s: %v, %v; want ignored", ev.ID, result, err)
		}
		if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "can never be valid") {
			t.Errorf("%s: logs %q; want an ERROR", ev.ID, logs)
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM payment_events WHERE provider_event_id = $1 AND payment_id IS NULL AND outcome = 'ignored'`, ev.ID).Scan(&stored); err != nil || stored != 1 {
			t.Errorf("%s: stored %d, %v; want it recorded as ignored with no payment", ev.ID, stored, err)
		}
		if result, err := p.HandleEvent(ctx, ev); err != nil || result != EventDuplicate {
			t.Errorf("%s again: %v, %v; want a duplicate", ev.ID, result, err)
		}
	}
	// Its own ID unusable: nothing to store it by; an ERROR only.
	noID := otherEvent("", EventPaymentFailed, "pay_x", 100)
	noID.ID, noID.Malformed = long, "The event needs an id of at most 255 characters."
	logs = captureLogs(t)
	if result, err := p.HandleEvent(ctx, noID); err != nil || result != EventIgnored {
		t.Errorf("an over-long id: %v, %v; want ignored", result, err)
	}
	if got := logs.String(); !strings.Contains(got, "level=ERROR") || strings.Contains(got, long) {
		t.Errorf("logs %q; want an ERROR without the id", got)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM payment_events WHERE provider_event_id = $1`, long).Scan(&stored); err != nil || stored != 0 {
		t.Errorf("stored %d, %v; want an over-long id not recorded", stored, err)
	}
}

// A payment.succeeded without paid_at for one of our payments (follow-up
// 3 of build step 4, item 1): the money moved but the event can't say
// when, so it can't become an order (reason invalid_event). The payment
// succeeds with a refund owed and no paid_at, the hold ends with its
// ticket freed, the event is stored linked to the payment, an ERROR is
// logged. Any other malformed event naming our payment is stored with no
// payment and ignored (only the handler's paid_at case is linked).
func TestWebhookSuccessWithoutPaidAt(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, hold, payment, ref := paying(t, tx, p, f, "no_paid_at", f.tickets[0])
	ev := succeeded("no-paid-at-ours", ref, payment.AmountCents)
	ev.PaidAt, ev.Malformed = nil, "A payment.succeeded event needs paid_at." // as the handler passes it
	logs := captureLogs(t)
	if result, err := p.HandleEvent(ctx, ev); err != nil || result != EventProcessed {
		t.Fatalf("HandleEvent: %v, %v; want processed", result, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentSucceeded || !got.RefundDue || got.PaidAt != nil || got.Orders != 0 || got.Events != 1 {
		t.Errorf("the payment: %+v; want succeeded, a refund owed, no paid_at, no order, the event linked", got)
	}
	if got := eventOutcomes(t, tx, payment.ID); got != "succeeded:applied" {
		t.Errorf("the events: %s; want the success applied, linked to the payment", got)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusReleased {
		t.Errorf("the hold: %s; want released", st)
	}
	if s := readTicket(t, tx, f.tickets[0]); s.Status != "available" {
		t.Errorf("the ticket: %+v; want available again", s)
	}
	if got := logs.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "reason="+refundInvalidEvent) {
		t.Errorf("logs %q; want an ERROR with reason=%s", got, refundInvalidEvent)
	}
	if result, err := p.HandleEvent(ctx, ev); err != nil || result != EventDuplicate {
		t.Errorf("its redelivery: %v, %v; want a duplicate", result, err)
	}

	// Any other malformed event naming our payment (the handler lets none
	// through with a usable id and reference; a direct caller could):
	// stored with no payment, ignored, ERROR, the payment unchanged.
	other := otherEvent("malformed-ours", EventPaymentFailed, ref, payment.AmountCents)
	other.Malformed = "something the provider can't have meant"
	logs = captureLogs(t)
	if result, err := p.HandleEvent(ctx, other); err != nil || result != EventIgnored {
		t.Errorf("another malformed event of ours: %v, %v; want ignored", result, err)
	}
	if got := eventOutcomes(t, tx, payment.ID); got != "succeeded:applied" {
		t.Errorf("the payment's events: %s; want the other malformed one not linked", got)
	}
	var unlinked int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM payment_events WHERE provider_event_id = $1 AND payment_id IS NULL AND outcome = 'ignored'`, other.ID).Scan(&unlinked); err != nil || unlinked != 1 {
		t.Errorf("stored %d, %v; want it recorded with no payment, ignored", unlinked, err)
	}
	if got := logs.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "can never be valid") {
		t.Errorf("logs %q; want an ERROR", got)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentSucceeded {
		t.Errorf("the payment: %+v; want still succeeded", got)
	}
}

// An unknown type is logged with its type and ID cut to 100 bytes
// (follow-up 3, item 4).
func TestWebhookUnknownTypeLogTruncated(t *testing.T) {
	p := newTestPayments(t, testTx(t), &fakeProvider{})
	long := strings.Repeat("é", 200) // 400 bytes, two per character
	logs := captureLogs(t)
	if result, err := p.HandleEvent(context.Background(), ProviderEvent{ID: long, Type: long}); err != nil || result != EventIgnored {
		t.Fatalf("HandleEvent: %v, %v; want ignored", result, err)
	}
	cut := strings.Repeat("é", 50) + "…"
	if got := logs.String(); strings.Contains(got, strings.Repeat("é", 51)) || !strings.Contains(got, cut) {
		t.Errorf("logs %q; want the type and ID cut to 100 bytes", got)
	}
	if got := truncated("abc", 3); got != "abc" {
		t.Errorf("truncated(abc, 3) = %q; want it whole", got)
	}
	if got := truncated("aé", 2); got != "a…" {
		t.Errorf("truncated(aé, 2) = %q; want the cut on a character boundary", got)
	}
}

// The webhook beating our own page storing (D7, final fixes item 8): the
// success arrives while POST /payments is still waiting for the provider;
// the page then can't be stored (no longer pending), and POST /payments
// answers with the succeeded payment, not 409: 201 (created), since this
// request inserted the row (follow-up of build step 4, item 6).
func TestStartPaymentAfterTheWebhookConverted(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "quick", f.tickets[0])
	var hookErr error
	provider.onCall = func() {
		provider.onCall = nil
		var id int64
		if err := tx.QueryRow(ctx, `SELECT payment_id FROM payments WHERE hold_id = $1`, hold.ID).Scan(&id); err != nil {
			hookErr = err
			return
		}
		var cents int64
		if err := tx.QueryRow(ctx, `SELECT (amount * 100)::bigint FROM payments WHERE payment_id = $1`, id).Scan(&cents); err != nil {
			hookErr = err
			return
		}
		_, hookErr = p.HandleEvent(ctx, succeeded("quick", paymentReference(t, tx, id), cents))
	}
	payment, created, err := p.StartPayment(ctx, userID, hold.ID)
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if err != nil || !created || payment.Status != paymentSucceeded || payment.OrderID == nil {
		t.Errorf("POST /payments: %+v, created %v, %v; want the succeeded payment with its order_id", payment, created, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusConverted {
		t.Errorf("the hold: %s; want converted", st)
	}
}

// asCode returns an apperr's code.
func asCode(err error) (string, bool) {
	e, ok := apperr.As(err)
	if !ok {
		return "", false
	}
	return e.Code, true
}

// The webhook racing the expiry worker (5.3), on committed rows: a hold
// past its expiry, paid in time, its payment in progress. Whichever wins
// the hold's lock, exactly one outcome: converted (sold, an order, nothing
// owed) or expired by the worker (freed, no order, a refund owed). Never
// both, never a seat sold and free. (D9's "the worker skips a paying hold"
// is build step 5; until then the worker can win.)
func TestWebhookRacesTheExpiryWorker(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	outcomes := map[string]int{}
	for i := range 8 {
		f := committedFixture(t, pool, 1)
		p := newTestPayments(t, pool, &fakeProvider{})
		_, hold, payment, ref := paying(t, pool, p, f, "race"+string(rune('a'+i)), f.tickets[0])
		exec(t, pool, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
		paid := time.Now().Add(-time.Minute)
		ev := succeeded("race-"+ref, ref, payment.AmountCents)
		ev.PaidAt = &paid

		var wg sync.WaitGroup
		var webhookErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, webhookErr = p.HandleEvent(ctx, ev)
		}()
		go func() {
			defer wg.Done()
			if i%2 == 1 {
				// Odd runs give the webhook a head start (its two reads
				// before the hold's lock otherwise let the worker win
				// every time), so both orders happen.
				time.Sleep(time.Duration(i) * 5 * time.Millisecond)
			}
			// NOWAIT: a hold the webhook has locked is skipped (55P03).
			_, _, _ = mustExpirer(NewRepository(pool), nil).expire(ctx, hold.ID)
		}()
		wg.Wait()
		if webhookErr != nil {
			t.Fatalf("run %d: the webhook: %v", i, webhookErr)
		}
		got := readPayment(t, pool, payment.ID)
		st, _ := holdStatus(t, pool, hold.ID)
		ticket := readTicket(t, pool, f.tickets[0])
		converted := st == statusConverted && ticket.Status == "sold" && got.Orders == 1 && !got.RefundDue
		expired := st == statusExpired && ticket.Status == "available" && got.Orders == 0 && got.RefundDue && got.Status == paymentSucceeded
		if converted == expired {
			t.Fatalf("run %d: hold %s, ticket %+v, payment %+v; want exactly one of converted or expired with a refund owed", i, st, ticket, got)
		}
		outcomes[st]++
	}
	t.Logf("outcomes: %v", outcomes) // which side won, run by run
}

// The same event delivered twice at once (5.3; fakepay's send_twice sends
// one after the other, so this is in process): one is processed, the
// other a duplicate; one order, one recorded event.
func TestWebhookSameEventTwiceAtOnce(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	for i := range 5 {
		f := committedFixture(t, pool, 1)
		p := newTestPayments(t, pool, &fakeProvider{})
		_, _, payment, ref := paying(t, pool, p, f, "twice"+string(rune('a'+i)), f.tickets[0])
		ev := succeeded("twice-"+ref, ref, payment.AmountCents)
		results := make([]EventResult, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for j := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[j], errs[j] = p.HandleEvent(ctx, ev)
			}()
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("run %d: %v, %v", i, errs[0], errs[1])
		}
		if !(results[0] == EventProcessed && results[1] == EventDuplicate || results[0] == EventDuplicate && results[1] == EventProcessed) {
			t.Errorf("run %d: results %v; want one processed, one duplicate", i, results)
		}
		if got := readPayment(t, pool, payment.ID); got.Orders != 1 || got.Events != 1 || got.Status != paymentSucceeded {
			t.Errorf("run %d: the payment %+v; want succeeded, one order, one event", i, got)
		}
	}
}

// A success with another amount arriving while POST /payments still waits
// for the provider (review of build step 4, item 3): the payment succeeds
// with the money owed back, so its page can't be stored; POST /payments
// answers 200 with the succeeded payment and a null order_id, and so does
// GET /payments: succeeded with no order means the money will be refunded.
func TestPaymentOrderIDNullWhenTheMoneyIsOwed(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "wrong_amount", f.tickets[0])
	var hookErr error
	provider.onCall = func() {
		provider.onCall = nil
		var id, cents int64
		if err := tx.QueryRow(ctx, `SELECT payment_id, (amount * 100)::bigint FROM payments WHERE hold_id = $1`, hold.ID).Scan(&id, &cents); err != nil {
			hookErr = err
			return
		}
		_, hookErr = p.HandleEvent(ctx, succeeded("wrong-amount", paymentReference(t, tx, id), cents+1))
	}
	payment, _, err := p.StartPayment(ctx, userID, hold.ID)
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if err != nil || payment.Status != paymentSucceeded || payment.OrderID != nil || payment.CheckoutURL != nil {
		t.Fatalf("POST /payments: %+v, %v; want 200, succeeded, no order_id, no page", payment, err)
	}
	if got := readPayment(t, tx, payment.ID); !got.RefundDue || got.Orders != 0 {
		t.Errorf("the payment: %+v; want a refund owed, no order", got)
	}
	got, err := p.GetPayment(ctx, userID, payment.ID)
	if err != nil || got.Status != paymentSucceeded || got.OrderID != nil {
		t.Errorf("GET /payments: %+v, %v; want succeeded with a null order_id", got, err)
	}
}

// The provider ending the payment (payment.failed) while POST /payments
// still waits for its page (review of build step 4, item 7): the page is
// never stored or handed out, and the 409 says the provider ended it, not
// that the hold changed. The hold is untouched. The same when the provider
// then refuses the session: the log says the provider had ended it.
func TestStartPaymentWhenTheProviderEndedItFirst(t *testing.T) {
	// The provider's ending: a decline (the hold untouched), or an early
	// refund, parked (follow-up 3 of build step 4, item 3: it counts as
	// the provider ending the payment; it also released the hold).
	for _, ending := range []struct {
		event, hold string
	}{
		{EventPaymentFailed, statusActive},
		{EventPaymentRefunded, statusReleased},
	} {
		for _, refuse := range []bool{false, true} {
			name := ending.event + ", its page arrives"
			if refuse {
				name = ending.event + ", the session is refused"
			}
			t.Run(name, func(t *testing.T) {
				tx := testTx(t)
				ctx := context.Background()
				f := newFixture(t, tx, 1)
				provider := &fakeProvider{}
				if refuse {
					provider.setErr(&ProviderRefusedError{Status: 400, Code: "session_too_short"})
				}
				p := newTestPayments(t, tx, provider)
				userID, hold := heldFor(t, tx, f, "ended_first", f.tickets[0])
				var hookErr error
				provider.onCall = func() {
					provider.onCall = nil
					var id, cents int64
					if err := tx.QueryRow(ctx, `SELECT payment_id, (amount * 100)::bigint FROM payments WHERE hold_id = $1`, hold.ID).Scan(&id, &cents); err != nil {
						hookErr = err
						return
					}
					_, hookErr = p.HandleEvent(ctx, otherEvent("ended-first", ending.event, paymentReference(t, tx, id), cents))
				}
				logs := captureLogs(t)
				_, _, err := p.StartPayment(ctx, userID, hold.ID)
				if hookErr != nil {
					t.Fatal(hookErr)
				}
				e := wantCode(t, err, "payment_not_started")
				if e != nil && e.Message != errPaymentEndedByProvider.Message {
					t.Errorf("message %q; want the provider's ending (%q)", e.Message, errPaymentEndedByProvider.Message)
				}
				if st, _ := holdStatus(t, tx, hold.ID); st != ending.hold {
					t.Errorf("the hold: %s; want %s", st, ending.hold)
				}
				if refuse && !strings.Contains(logs.String(), "the provider had already ended the payment") {
					t.Errorf("logs %q; want the refusal logged as after the provider's ending", logs)
				}
			})
		}
	}
}

// A provider refusing the session after the webhook already settled the
// payment (review of build step 4, item 7): the succeeded payment is
// returned, and the log says it had succeeded, not that another call
// stored its page.
func TestRefusedAfterTheWebhookSucceeded(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "refused_paid", f.tickets[0])
	provider.setErr(&ProviderRefusedError{Status: 400, Code: "session_too_short"})
	var hookErr error
	provider.onCall = func() {
		provider.onCall = nil
		var id, cents int64
		if err := tx.QueryRow(ctx, `SELECT payment_id, (amount * 100)::bigint FROM payments WHERE hold_id = $1`, hold.ID).Scan(&id, &cents); err != nil {
			hookErr = err
			return
		}
		_, hookErr = p.HandleEvent(ctx, succeeded("refused-paid", paymentReference(t, tx, id), cents))
	}
	logs := captureLogs(t)
	payment, _, err := p.StartPayment(ctx, userID, hold.ID)
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if err != nil || payment.Status != paymentSucceeded || payment.OrderID == nil {
		t.Fatalf("POST /payments: %+v, %v; want the succeeded payment with its order", payment, err)
	}
	if !strings.Contains(logs.String(), "the payment had already succeeded") || strings.Contains(logs.String(), "stored the payment's page") {
		t.Errorf("logs %q; want the success logged, not another call's page", logs)
	}
}

// The same with the payment refunded too (follow-up 2, item 8): the
// refunded payment is returned, logged as already settled (refunded).
func TestRefusedAfterTheWebhookRefunded(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "refused_refunded", f.tickets[0])
	provider.setErr(&ProviderRefusedError{Status: 400, Code: "session_too_short"})
	var hookErr error
	provider.onCall = func() {
		provider.onCall = nil
		var id, cents int64
		if err := tx.QueryRow(ctx, `SELECT payment_id, (amount * 100)::bigint FROM payments WHERE hold_id = $1`, hold.ID).Scan(&id, &cents); err != nil {
			hookErr = err
			return
		}
		ref := paymentReference(t, tx, id)
		if _, hookErr = p.HandleEvent(ctx, succeeded("refused-refunded-paid", ref, cents)); hookErr == nil {
			_, hookErr = p.HandleEvent(ctx, otherEvent("refused-refunded-refund", EventPaymentRefunded, ref, cents))
		}
	}
	logs := captureLogs(t)
	payment, _, err := p.StartPayment(ctx, userID, hold.ID)
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if err != nil || payment.Status != paymentRefunded {
		t.Fatalf("POST /payments: %+v, %v; want the refunded payment", payment, err)
	}
	if !strings.Contains(logs.String(), "already settled (refunded)") || strings.Contains(logs.String(), "stored the payment's page") {
		t.Errorf("logs %q; want it logged as already settled (refunded)", logs)
	}
}

// The webhook beating our page storing with a success and its refund
// (follow-up of build step 4, items 5 and 6): the page can't be stored,
// and POST /payments answers 201 (it created the row) with the refunded
// payment and its order_id, not 409.
func TestStartPaymentAfterTheWebhookRefunded(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "paid_and_refunded", f.tickets[0])
	var hookErr error
	provider.onCall = func() {
		provider.onCall = nil
		var id, cents int64
		if err := tx.QueryRow(ctx, `SELECT payment_id, (amount * 100)::bigint FROM payments WHERE hold_id = $1`, hold.ID).Scan(&id, &cents); err != nil {
			hookErr = err
			return
		}
		ref := paymentReference(t, tx, id)
		if _, hookErr = p.HandleEvent(ctx, succeeded("pr-paid", ref, cents)); hookErr == nil {
			_, hookErr = p.HandleEvent(ctx, otherEvent("pr-refund", EventPaymentRefunded, ref, cents))
		}
	}
	payment, created, err := p.StartPayment(ctx, userID, hold.ID)
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if err != nil || !created || payment.Status != paymentRefunded || payment.OrderID == nil {
		t.Errorf("POST /payments: %+v, created %v, %v; want 201 with the refunded payment and its order_id", payment, created, err)
	}
}

// A provider's payment.failed that arrived after a change to the hold had
// already failed the payment is stored as ignored (follow-up of build
// step 4, item 3), so it doesn't count as the provider ending it: the
// page that can't be stored then answers 409 with the hold change's
// message, not the provider's.
func TestStartPaymentIgnoredProviderEndingDoesntCount(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "changed_then_ended", f.tickets[0])
	var hookErr error
	provider.onCall = func() {
		provider.onCall = nil
		if _, hookErr = newTestService(t, tx).UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}}); hookErr != nil {
			return
		}
		var id, cents int64
		if hookErr = tx.QueryRow(ctx, `SELECT payment_id, (amount * 100)::bigint FROM payments WHERE hold_id = $1`, hold.ID).Scan(&id, &cents); hookErr != nil {
			return
		}
		var result EventResult
		result, hookErr = p.HandleEvent(ctx, otherEvent("changed-then-ended", EventPaymentFailed, paymentReference(t, tx, id), cents))
		if hookErr == nil && result != EventIgnored {
			hookErr = fmt.Errorf("the provider's failure: %s; want ignored (the payment already failed)", result)
		}
	}
	_, _, err := p.StartPayment(ctx, userID, hold.ID)
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	e := wantCode(t, err, "payment_not_started")
	if e != nil && e.Message != errPaymentStopped.Message {
		t.Errorf("message %q; want the hold change's (%q)", e.Message, errPaymentStopped.Message)
	}
}

// The webhook and the expiry worker in each order, made exact with the
// webhook's hooks (5.3; review of build step 4, item 5), on committed
// rows: a hold whose payment's session ended just over the grace ago
// (build step 5: the worker may now take it), paid in time. The success
// against the worker at the end of the grace, both orders:
//   - The webhook holds the hold's lock: the worker can't take it
//     (NOWAIT) and expires nothing; the webhook converts. Without the
//     hold's FOR UPDATE, the worker would expire it under the webhook.
//   - The worker ran between the webhook's unlocked lookup and its lock:
//     it failed the abandoned payment and expired the hold; the webhook,
//     re-checking under the lock, finds the payment failed and owes the
//     money back (payment_already_failed, WARN), selling nothing.
func TestWebhookAndTheExpiryWorkerInEitherOrder(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	setup := func(t *testing.T, name string) (*Payments, fixture, Hold, Payment, ProviderEvent) {
		f := committedFixture(t, pool, 1)
		p := newTestPayments(t, pool, &fakeProvider{})
		_, hold, payment, ref := paying(t, pool, p, f, name, f.tickets[0])
		// The end of the grace: the session ended just over it ago, so the
		// worker may now fail the payment and expire the hold (build step
		// 5); the fan paid in time.
		sessionEnded(t, pool, hold.ID, testPaymentGrace+time.Second)
		paid := time.Now().Add(-testPaymentGrace - time.Minute)
		ev := succeeded("order-"+ref, ref, payment.AmountCents)
		ev.PaidAt = &paid
		return p, f, hold, payment, ev
	}
	t.Run("the webhook first", func(t *testing.T) {
		p, f, hold, payment, ev := setup(t, "webhook_first")
		workerExpired := false
		var workerErr error
		p.hooks.webhookBetweenLocks = func() {
			p.hooks.webhookBetweenLocks = nil
			_, workerExpired, workerErr = mustExpirer(NewRepository(pool), nil).expire(ctx, hold.ID)
		}
		if result, err := p.HandleEvent(ctx, ev); err != nil || result != EventProcessed {
			t.Fatalf("HandleEvent: %v, %v; want processed", result, err)
		}
		if workerExpired {
			t.Errorf("the worker expired the hold the webhook had locked (%v); want it to wait and give up", workerErr)
		}
		got := readPayment(t, pool, payment.ID)
		st, _ := holdStatus(t, pool, hold.ID)
		if st != statusConverted || got.Orders != 1 || got.RefundDue || readTicket(t, pool, f.tickets[0]).Status != "sold" {
			t.Errorf("hold %s, payment %+v; want converted, sold, nothing owed", st, got)
		}
	})
	t.Run("the worker first", func(t *testing.T) {
		p, f, hold, payment, ev := setup(t, "worker_first")
		workerExpired := false
		var workerErr error
		p.hooks.webhookAfterLookup = func() {
			p.hooks.webhookAfterLookup = nil
			_, workerExpired, workerErr = mustExpirer(NewRepository(pool), nil).expire(ctx, hold.ID)
		}
		logs := captureLogs(t)
		if result, err := p.HandleEvent(ctx, ev); err != nil || result != EventProcessed {
			t.Fatalf("HandleEvent: %v, %v; want processed", result, err)
		}
		if !workerExpired || workerErr != nil {
			t.Fatalf("the worker: expired %v, %v; want it to expire the hold", workerExpired, workerErr)
		}
		// The worker failed the abandoned payment with the hold: the
		// success then finds it failed, and the money is owed back.
		got := readPayment(t, pool, payment.ID)
		st, _ := holdStatus(t, pool, hold.ID)
		if st != statusExpired || got.Status != paymentFailed || !got.RefundDue || got.Orders != 0 ||
			readTicket(t, pool, f.tickets[0]).Status != "available" {
			t.Errorf("hold %s, payment %+v; want expired, failed with a refund owed, nothing sold", st, got)
		}
		if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "reason="+refundAlreadyFailed) {
			t.Errorf("logs %q; want a WARN with reason=%s", logs, refundAlreadyFailed)
		}
	})
}

// A success and a refund of the same pending payment at once (follow-up 2
// of build step 4, item 8), each order made certain: the first event
// holds the hold's lock until the second is waiting for it.
//   - The refund first: it parks, fails the payment and releases the hold;
//     the success then refunds the payment with the parked refund.
//     Refunded, no order, nothing owed, the ticket free.
//   - The success first: it converts the hold; the refund then refunds a
//     succeeded payment, its order kept (decision 3).
//
// Either way the payment ends refunded, owing nothing, each event applied
// once.
func TestWebhookSuccessAndRefundAtOnce(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name        string
		refundFirst bool
		hold        string
		orders      int
		ticket      string
		outcomes    string
	}{
		{"the refund first", true, statusReleased, 0, "available", "refunded:applied,succeeded:applied"},
		{"the success first", false, statusConverted, 1, "sold", "succeeded:applied,refunded:applied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := committedFixture(t, pool, 1)
			p := newTestPayments(t, pool, &fakeProvider{})
			_, hold, payment, ref := paying(t, pool, p, f, "at_once", f.tickets[0])
			success := succeeded("at-once-paid-"+ref, ref, payment.AmountCents)
			refund := otherEvent("at-once-refund-"+ref, EventPaymentRefunded, ref, payment.AmountCents)
			first, second := success, refund
			if tc.refundFirst {
				first, second = refund, success
			}
			var (
				once      sync.Once
				waited    string
				secondErr error
			)
			done := make(chan struct{})
			// Set once, never reassigned: both events read it. The second
			// event's call (after the first commits) finds once done.
			p.hooks.webhookBetweenLocks = func() {
				once.Do(func() {
					go func() {
						defer close(done)
						_, secondErr = p.HandleEvent(ctx, second)
					}()
					waited = waitingOn(t, pool, done)
				})
			}
			if _, err := p.HandleEvent(ctx, first); err != nil {
				t.Fatalf("the first event: %v", err)
			}
			<-done
			if secondErr != nil {
				t.Fatalf("the second event: %v", secondErr)
			}
			if waited != "LockHoldForWebhook" {
				t.Errorf("the second event waited on %q; want the hold's lock (LockHoldForWebhook)", waited)
			}
			got := readPayment(t, pool, payment.ID)
			if got.Status != paymentRefunded || got.Orders != tc.orders || got.PaidAt == nil || refundOwed(t, pool, payment.ID) {
				t.Errorf("the payment: %+v; want refunded, %d order(s), paid, nothing owed", got, tc.orders)
			}
			if st, _ := holdStatus(t, pool, hold.ID); st != tc.hold {
				t.Errorf("the hold: %s; want %s", st, tc.hold)
			}
			if s := readTicket(t, pool, f.tickets[0]); s.Status != tc.ticket {
				t.Errorf("the ticket: %+v; want %s", s, tc.ticket)
			}
			if got := eventOutcomes(t, pool, payment.ID); got != tc.outcomes {
				t.Errorf("the events: %s; want %s", got, tc.outcomes)
			}
		})
	}
}

// waitingOn returns the sqlc query name ("LockHold", "LockLivePayment",
// "LockHoldForWebhook": another event) a
// connection is blocked on, waiting for a lock the webhook's transaction
// holds (pg_blocking_pids), or ""
// once done reports the other side finished without ever waiting (or after
// 5 s).
func waitingOn(t *testing.T, pool db.DBTX, done <-chan struct{}) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var name string
		// Only a backend blocked by the webhook's own transaction (its
		// last statement the hold's lock, LockHoldForWebhook): a lock wait
		// elsewhere in the database (another package's tests) doesn't
		// count (follow-up of build step 4, item 8).
		err := pool.QueryRow(context.Background(), `
SELECT substring(w.query FROM '^-- name: (\w+) ')
FROM pg_stat_activity w
WHERE w.datname = current_database() AND w.wait_event_type = 'Lock'
  AND (w.query LIKE '-- name: LockHold :%' OR w.query LIKE '-- name: LockLivePayment :%'
       OR w.query LIKE '-- name: LockHoldForWebhook :%')
  AND EXISTS (
    SELECT 1 FROM pg_stat_activity b
    WHERE b.pid = ANY (pg_blocking_pids(w.pid))
      AND b.query LIKE '-- name: LockHoldForWebhook :%')
LIMIT 1`).Scan(&name)
		if err == nil {
			return name
		}
		select {
		case <-done:
			return ""
		case <-time.After(5 * time.Millisecond):
		}
	}
	return ""
}

// The lock order hold → payment (5.3; review of build step 4, item 5):
// while the webhook holds the hold's lock and hasn't taken the payment's,
// a PATCH, a DELETE or a POST /payments on the hold must be waiting for
// the hold's lock (LockHold), never for the payment's (LockLivePayment).
// With the webhook's two locks reversed, or the hold's FOR UPDATE removed,
// the other side would take the hold and wait on the payment instead (a
// deadlock, in the reversed case). Once the webhook commits, the other
// side finds the hold converted: PATCH is refused, DELETE leaves it as it
// is (as for any ended hold), POST /payments answers 200 with the payment
// and its order; the tickets stay sold.
func TestWebhookLockOrderAgainstHoldChanges(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		other func(s *Service, p *Payments, userID int64, hold Hold, f fixture) (Payment, error)
	}{
		{"PATCH", func(s *Service, _ *Payments, userID int64, hold Hold, f fixture) (Payment, error) {
			_, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Remove: []int64{f.tickets[1]}})
			return Payment{}, err
		}},
		{"DELETE", func(s *Service, _ *Payments, userID int64, hold Hold, _ fixture) (Payment, error) {
			return Payment{}, s.ReleaseHold(ctx, userID, hold.ID)
		}},
		{"POST /payments", func(_ *Service, p *Payments, userID int64, hold Hold, _ fixture) (Payment, error) {
			payment, _, err := p.StartPayment(ctx, userID, hold.ID)
			return payment, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := committedFixture(t, pool, 2)
			p := newTestPayments(t, pool, &fakeProvider{})
			s := newTestService(t, pool)
			userID, hold, payment, ref := paying(t, pool, p, f, "lock_order", f.tickets...)
			var (
				waited   string
				otherPay Payment
				otherErr error
			)
			done := make(chan struct{})
			p.hooks.webhookBetweenLocks = func() {
				p.hooks.webhookBetweenLocks = nil
				go func() {
					defer close(done)
					otherPay, otherErr = tc.other(s, p, userID, hold, f)
				}()
				waited = waitingOn(t, pool, done)
			}
			if result, err := p.HandleEvent(ctx, succeeded("lock-"+ref, ref, payment.AmountCents)); err != nil || result != EventProcessed {
				t.Fatalf("HandleEvent: %v, %v; want processed", result, err)
			}
			<-done
			if waited != "LockHold" {
				t.Errorf("the %s waited on %q; want the hold's lock (LockHold)", tc.name, waited)
			}
			if st, _ := holdStatus(t, pool, hold.ID); st != statusConverted {
				t.Errorf("the hold: %s; want converted", st)
			}
			for _, id := range f.tickets {
				if s := readTicket(t, pool, id); s.Status != "sold" || s.Owner == nil || *s.Owner != userID {
					t.Errorf("ticket %d: %+v; want sold to the fan", id, s)
				}
			}
			if tc.name == "POST /payments" {
				if otherErr != nil || otherPay.ID != payment.ID || otherPay.Status != paymentSucceeded || otherPay.OrderID == nil {
					t.Errorf("POST /payments: %+v, %v; want 200, the succeeded payment and its order", otherPay, otherErr)
				}
			} else if tc.name == "PATCH" && otherErr == nil {
				t.Errorf("the PATCH succeeded on a converted hold; want it refused")
			} else if tc.name == "DELETE" && otherErr != nil {
				// DELETE on an ended hold leaves it as it is, answered
				// like a release (repeating is safe): the tickets above
				// stay sold.
				t.Errorf("the DELETE: %v; want the converted hold left as it is (204)", otherErr)
			}
		})
	}
}
