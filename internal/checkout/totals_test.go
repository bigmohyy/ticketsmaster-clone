package checkout

import (
	"context"
	"testing"
	"time"
)

// Totals counts what exists now: active holds (not past their expiry),
// holds past it (but not within their payment's grace), payments in progress (pending with a page whose session
// hasn't ended), refunds owed, overdue and given up. Compared as
// differences from before, since the database holds other rows.
func TestTotals(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	repo := NewRepository(tx)
	f := newFixture(t, tx, 5)
	p := newTestPayments(t, tx, &fakeProvider{})
	policy := TotalsPolicy{RefundAlertAfter: time.Hour, PaymentExpiryGrace: 2 * time.Minute}
	before, err := repo.Totals(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}

	paying(t, tx, p, f, "paying", f.tickets[0])
	_, _, owed, _ := paying(t, tx, p, f, "owed", f.tickets[1])
	_, _, overdue, _ := paying(t, tx, p, f, "overdue", f.tickets[2])
	exec(t, tx, `UPDATE payments SET payment_status = 'succeeded', paid_at = now(), refund_due_at = now() WHERE payment_id = $1`, owed.ID)
	exec(t, tx, `UPDATE payments SET payment_status = 'failed', refund_due_at = now() - interval '2 hours' WHERE payment_id = $1`, overdue.ID)

	after, err := repo.Totals(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	diff := Totals{
		ActiveHolds:        after.ActiveHolds - before.ActiveHolds,
		HoldsPastExpiry:    after.HoldsPastExpiry - before.HoldsPastExpiry,
		PaymentsInProgress: after.PaymentsInProgress - before.PaymentsInProgress,
		RefundsOwed:        after.RefundsOwed - before.RefundsOwed,
		RefundsOverdue:     after.RefundsOverdue - before.RefundsOverdue,
		RefundsGivenUp:     after.RefundsGivenUp - before.RefundsGivenUp,
	}
	if want := (Totals{ActiveHolds: 3, PaymentsInProgress: 1, RefundsOwed: 2, RefundsOverdue: 1}); diff != want {
		t.Errorf("Totals changed by %+v; want %+v", diff, want)
	}

	// A hold past its expiry, still active (the worker hasn't run), and a
	// page whose session ended longer ago than the grace: neither counts as
	// active any more, and the hold is due.
	_, late, latePayment, _ := paying(t, tx, p, f, "late", f.tickets[3])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, late.ID)
	exec(t, tx, `UPDATE payments SET session_expires_at = now() - interval '3 minutes' WHERE payment_id = $1`, latePayment.ID)
	past, err := repo.Totals(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	if past.ActiveHolds != after.ActiveHolds || past.HoldsPastExpiry != after.HoldsPastExpiry+1 || past.PaymentsInProgress != after.PaymentsInProgress {
		t.Errorf("with a hold and a session past their ends: %+v (was %+v); want one more hold past its expiry, the rest unchanged", past, after)
	}

	// A hold past its expiry whose payment is in progress isn't due until
	// its session ended the grace ago (3c fixes, as ListExpiredHolds): not
	// past its expiry for the metric until then.
	_, graced, gracedPayment, _ := paying(t, tx, p, f, "graced", f.tickets[4])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, graced.ID)
	exec(t, tx, `UPDATE payments SET session_expires_at = now() - interval '1 minute' WHERE payment_id = $1`, gracedPayment.ID)
	inGrace, err := repo.Totals(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	if inGrace.HoldsPastExpiry != past.HoldsPastExpiry {
		t.Errorf("a hold within its payment's grace counted past its expiry: %d, want %d", inGrace.HoldsPastExpiry, past.HoldsPastExpiry)
	}
	exec(t, tx, `UPDATE payments SET session_expires_at = now() - interval '3 minutes' WHERE payment_id = $1`, gracedPayment.ID)
	if graceOver, err := repo.Totals(ctx, policy); err != nil || graceOver.HoldsPastExpiry != past.HoldsPastExpiry+1 {
		t.Errorf("once the grace is over: %+v, %v; want %d past their expiry", graceOver, err, past.HoldsPastExpiry+1)
	}

	// Given up: no longer owed or overdue, counted apart.
	exec(t, tx, `UPDATE payments SET refund_failed_at = now() WHERE payment_id = $1`, overdue.ID)
	last, err := repo.Totals(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	if last.RefundsOwed != after.RefundsOwed-1 || last.RefundsOverdue != after.RefundsOverdue-1 || last.RefundsGivenUp != after.RefundsGivenUp+1 {
		t.Errorf("after giving up: %+v (was %+v); want one fewer owed and overdue, one more given up", last, after)
	}
}
