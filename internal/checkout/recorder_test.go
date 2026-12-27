package checkout

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
)

// fakeRecorder is a Recorder keeping what it was told.
type fakeRecorder struct {
	mu      sync.Mutex
	events  []string // "type result"
	orders  []int
	refunds []string
}

func (r *fakeRecorder) WebhookEvent(eventType, result string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, eventType+" "+result)
}

func (r *fakeRecorder) OrderCreated(tickets int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.orders = append(r.orders, tickets)
}

func (r *fakeRecorder) RefundOwed(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refunds = append(r.refunds, reason)
}

// The webhook reports every event it handled with its result, the order a
// conversion created, and the reason money is owed back; an unknown type
// is "unknown", and an event whose handling failed is "error".
func TestPaymentsRecorder(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	rec := &fakeRecorder{}
	p, err := NewPayments(NewRepository(tx), &fakeProvider{}, nil, testPaymentPolicy)
	if err != nil {
		t.Fatal(err)
	}
	p.WithRecorder(rec)

	_, _, payment, ref := paying(t, tx, p, f, "buyer", f.tickets[0], f.tickets[1])
	ev := succeeded("rec-convert", ref, payment.AmountCents)
	if _, err := p.HandleEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if _, err := p.HandleEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}

	_, late, latePayment, lateRef := paying(t, tx, p, f, "late", f.tickets[2])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1`, late.ID)
	if _, err := p.HandleEvent(ctx, succeeded("rec-late", lateRef, latePayment.AmountCents)); err != nil {
		t.Fatal(err)
	}

	if _, err := p.HandleEvent(ctx, ProviderEvent{ID: eventID("rec-new"), Type: "payment.disputed", Reference: ref}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.HandleEvent(cancelled, succeeded("rec-cancelled", ref, payment.AmountCents)); err == nil {
		t.Fatal("HandleEvent on a cancelled context succeeded; want an error")
	}

	wantEvents := []string{
		"payment.succeeded processed", "payment.succeeded duplicate", "payment.succeeded processed",
		"unknown ignored", "payment.succeeded error",
	}
	if !slices.Equal(rec.events, wantEvents) {
		t.Errorf("events %q; want %q", rec.events, wantEvents)
	}
	if !slices.Equal(rec.orders, []int{2}) {
		t.Errorf("orders %v; want one of 2 tickets", rec.orders)
	}
	if !slices.Equal(rec.refunds, []string{refundPaidLate}) {
		t.Errorf("refunds owed %q; want one, %s", rec.refunds, refundPaidLate)
	}
}

// A success that also applies a refund parked before it owes nothing: no
// refund owed is reported, whatever kept it from becoming an order.
func TestPaymentsRecorderParkedRefund(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	rec := &fakeRecorder{}
	p, err := NewPayments(NewRepository(tx), &fakeProvider{}, nil, testPaymentPolicy)
	if err != nil {
		t.Fatal(err)
	}
	p.WithRecorder(rec)
	_, _, payment, ref := paying(t, tx, p, f, "buyer", f.tickets...)
	if _, err := p.HandleEvent(ctx, otherEvent("rec-refund", EventPaymentRefunded, ref, payment.AmountCents)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.HandleEvent(ctx, succeeded("rec-success", ref, payment.AmountCents)); err != nil {
		t.Fatal(err)
	}
	if len(rec.refunds) != 0 || len(rec.orders) != 0 {
		t.Errorf("refunds owed %q, orders %v; want none (the parked refund settled it)", rec.refunds, rec.orders)
	}
	if want := []string{"payment.refunded parked", "payment.succeeded processed"}; !slices.Equal(rec.events, want) {
		t.Errorf("events %q; want %q", rec.events, want)
	}
}

// An event whose transaction fails after it was applied, just before its
// commit, records no order and no refund owed, only the event as "error";
// sent again, it is counted once. Both a conversion and a success owing a
// refund (a hold that ran out).
func TestPaymentsRecorderNothingForAFailedCommit(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 2)
	rec := &fakeRecorder{}
	p, err := NewPayments(NewRepository(tx), &fakeProvider{}, nil, testPaymentPolicy)
	if err != nil {
		t.Fatal(err)
	}
	p.WithRecorder(rec)

	_, _, payment, ref := paying(t, tx, p, f, "buyer", f.tickets[0])
	_, late, latePayment, lateRef := paying(t, tx, p, f, "late", f.tickets[1])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1`, late.ID)
	events := []ProviderEvent{
		succeeded("rec-commit-convert", ref, payment.AmountCents),
		succeeded("rec-commit-late", lateRef, latePayment.AmountCents),
	}

	failure := errors.New("connection lost")
	p.hooks.webhookFailBeforeCommit = func() error { return failure }
	for _, ev := range events {
		if _, err := p.HandleEvent(context.Background(), ev); !errors.Is(err, failure) {
			t.Fatalf("%s: HandleEvent returned %v; want the transaction's failure", ev.ID, err)
		}
	}
	if len(rec.orders) != 0 || len(rec.refunds) != 0 {
		t.Errorf("after the failed commits: orders %v, refunds owed %q; want none", rec.orders, rec.refunds)
	}
	if want := []string{"payment.succeeded error", "payment.succeeded error"}; !slices.Equal(rec.events, want) {
		t.Errorf("events %q; want %q", rec.events, want)
	}
	var orders int
	if err := tx.QueryRow(context.Background(), `SELECT count(*) FROM orders WHERE payment_id = $1`, payment.ID).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if orders != 0 {
		t.Fatalf("the failed commit left %d orders", orders)
	}

	// The provider sends them again: each counted once.
	p.hooks.webhookFailBeforeCommit = nil
	rec.events = nil
	for _, ev := range events {
		if _, err := p.HandleEvent(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(rec.orders, []int{1}) || !slices.Equal(rec.refunds, []string{refundPaidLate}) {
		t.Errorf("sent again: orders %v, refunds owed %q; want one order of 1 ticket and one %s", rec.orders, rec.refunds, refundPaidLate)
	}
}

// A panic while handling an event is recorded as "error" (not a result of
// its own), with no order, and still reaches the caller.
func TestPaymentsRecorderPanic(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	rec := &fakeRecorder{}
	p, err := NewPayments(NewRepository(tx), &fakeProvider{}, nil, testPaymentPolicy)
	if err != nil {
		t.Fatal(err)
	}
	p.WithRecorder(rec)
	_, _, payment, ref := paying(t, tx, p, f, "buyer", f.tickets...)
	p.hooks.webhookBeforeCommit = func() { panic("bug") }

	func() {
		defer func() {
			if r := recover(); r != "bug" {
				t.Errorf("recovered %v, want the handler's own panic", r)
			}
		}()
		_, _ = p.HandleEvent(context.Background(), succeeded("rec-panic", ref, payment.AmountCents))
	}()
	if want := []string{"payment.succeeded error"}; !slices.Equal(rec.events, want) {
		t.Errorf("events %q; want %q", rec.events, want)
	}
	if len(rec.orders) != 0 {
		t.Errorf("orders %v after a panic; want none", rec.orders)
	}
	var orders int
	if err := tx.QueryRow(context.Background(), `SELECT count(*) FROM orders WHERE payment_id = $1`, payment.ID).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if orders != 0 {
		t.Errorf("the panic left %d orders", orders)
	}
}
