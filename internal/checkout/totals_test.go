package checkout

import (
	"context"
	"testing"
	"time"
)

// Totals counts what exists now: active holds (not past their expiry),
// holds past it, payments in progress (pending with a page whose session
// hasn't ended), refunds owed, overdue and given up. Compared as
// differences from before, since the database holds other rows.
func TestTotals(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	repo := NewRepository(tx)
	f := newFixture(t, tx, 4)
	p := newTestPayments(t, tx, &fakeProvider{})
	before, err := repo.Totals(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	paying(t, tx, p, f, "paying", f.tickets[0])
	_, _, owed, _ := paying(t, tx, p, f, "owed", f.tickets[1])
	_, _, overdue, _ := paying(t, tx, p, f, "overdue", f.tickets[2])
	exec(t, tx, `UPDATE payments SET payment_status = 'succeeded', paid_at = now(), refund_due_at = now() WHERE payment_id = $1`, owed.ID)
	exec(t, tx, `UPDATE payments SET payment_status = 'failed', refund_due_at = now() - interval '2 hours' WHERE payment_id = $1`, overdue.ID)

	after, err := repo.Totals(ctx, time.Hour)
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
	// page whose session ended: neither counts as active any more.
	_, late, latePayment, _ := paying(t, tx, p, f, "late", f.tickets[3])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, late.ID)
	exec(t, tx, `UPDATE payments SET session_expires_at = now() - interval '1 second' WHERE payment_id = $1`, latePayment.ID)
	past, err := repo.Totals(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if past.ActiveHolds != after.ActiveHolds || past.HoldsPastExpiry != after.HoldsPastExpiry+1 || past.PaymentsInProgress != after.PaymentsInProgress {
		t.Errorf("with a hold and a session past their ends: %+v (was %+v); want one more hold past its expiry, the rest unchanged", past, after)
	}

	// Given up: no longer owed or overdue, counted apart.
	exec(t, tx, `UPDATE payments SET refund_failed_at = now() WHERE payment_id = $1`, overdue.ID)
	last, err := repo.Totals(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if last.RefundsOwed != after.RefundsOwed-1 || last.RefundsOverdue != after.RefundsOverdue-1 || last.RefundsGivenUp != after.RefundsGivenUp+1 {
		t.Errorf("after giving up: %+v (was %+v); want one fewer owed and overdue, one more given up", last, after)
	}
}
