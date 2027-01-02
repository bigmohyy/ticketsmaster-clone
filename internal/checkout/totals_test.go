package checkout

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// snapshotTestTx is testTx at REPEATABLE READ: every statement sees the
// snapshot taken at the first one, plus the test's own changes. The totals
// tests compare counts over the whole database, so under READ COMMITTED a
// row another package's test commits between two counts (CI runs four
// packages at once on one database) changed the difference (CI, 4e5b36f).
func snapshotTestTx(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := testPool(t).BeginTx(context.Background(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// Totals counts what exists now: active holds (not past their expiry),
// holds past it (but not within their payment's grace), payments in progress (pending with a page whose session
// hasn't ended), refunds owed, overdue and given up. Compared as
// differences from before, since the database holds other rows.
func TestTotals(t *testing.T) {
	tx := snapshotTestTx(t)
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

// The oldest due hold's age (3d fixes, item 1, and their review's calls
// 1 and 2): how long it has been due, from its expiry, or from when what
// its payments held it for ended (a pending payment's grace, a failed
// one's failure, at most that grace). Ages of about 300 days, so no other
// row in the database is older; a second, younger hold checks that the
// oldest is the one reported, to the millisecond. In a transaction now()
// stays the same, so the ages are exact.
func TestTotalsOldestHoldPastExpiry(t *testing.T) {
	tx := snapshotTestTx(t)
	ctx := context.Background()
	repo := NewRepository(tx)
	f := newFixture(t, tx, 2)
	p := newTestPayments(t, tx, &fakeProvider{})
	policy := TotalsPolicy{RefundAlertAfter: time.Hour, PaymentExpiryGrace: 2 * time.Minute}
	const days300 = 300 * 24 * time.Hour
	oldest := func(what string, want time.Duration) {
		t.Helper()
		got, err := repo.Totals(ctx, policy)
		if err != nil {
			t.Fatal(err)
		}
		if got.OldestPastExpiry != want {
			t.Errorf("%s: oldest %v, want %v", what, got.OldestPastExpiry, want)
		}
	}

	// A younger due hold without a payment, due 299 days and 1.5 s ago.
	_, younger := heldFor(t, tx, f, "younger", f.tickets[1])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '299 days 1.5 seconds' WHERE hold_id = $1`, younger.ID)
	youngerAge := days300 - 24*time.Hour + 1500*time.Millisecond
	oldest("only the younger hold", youngerAge)

	_, hold, payment, _ := paying(t, tx, p, f, "oldest", f.tickets[0])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '300 days' WHERE hold_id = $1`, hold.ID)
	exec(t, tx, `UPDATE payments SET session_expires_at = now() - interval '300 days' WHERE payment_id = $1`, payment.ID)
	oldest("a hold whose payment's session ended with it (due since its grace ended)", days300-2*time.Minute)

	// The payment failed long after its grace ended: the hold was due from
	// the grace's end anyway.
	exec(t, tx, `UPDATE payments SET payment_status = 'failed', updated_at = now() WHERE payment_id = $1`, payment.ID)
	oldest("a payment failed after its grace", days300-2*time.Minute)

	// A failure webhook 90 s after the session ended, within the grace:
	// due from the failure (call 2), not from the hold's expiry.
	exec(t, tx, `UPDATE payments SET updated_at = session_expires_at + interval '90 seconds' WHERE payment_id = $1`, payment.ID)
	oldest("a late failure webhook", days300-90*time.Second)

	// Failed before the hold expired: due since its expiry.
	exec(t, tx, `UPDATE payments SET updated_at = now() - interval '301 days' WHERE payment_id = $1`, payment.ID)
	oldest("a payment failed before the expiry", days300)

	// Refunded later (money that arrived after the failure): still judged
	// by the failure's time, capped at the grace's end.
	exec(t, tx, `UPDATE payments SET payment_status = 'refunded', updated_at = now() WHERE payment_id = $1`, payment.ID)
	oldest("a failed payment refunded since", days300-2*time.Minute)

	// A payment without a page never held the hold: due since its expiry.
	exec(t, tx, `UPDATE payments SET checkout_url = NULL WHERE payment_id = $1`, payment.ID)
	oldest("a payment without a page", days300)

	// A payment in progress within its grace: the hold isn't due, the
	// younger one is the oldest.
	exec(t, tx, `UPDATE payments SET payment_status = 'pending', checkout_url = 'https://pay.test/x', session_expires_at = now() - interval '1 minute' WHERE payment_id = $1`, payment.ID)
	oldest("the oldest within its payment's grace", youngerAge)

	// Expired by the worker: no longer counted.
	exec(t, tx, `UPDATE payments SET payment_status = 'failed' WHERE payment_id = $1`, payment.ID)
	exec(t, tx, `UPDATE holds SET hold_status = 'expired', ended_at = now() WHERE hold_id = $1`, hold.ID)
	oldest("after it expired", youngerAge)
}

// totalsBudget is the worker's totalsReadTimeout (app/worker): the totals
// must read well within it.
const totalsBudget = time.Second

// A backlog of 60,000 due holds, 20,000 of them with a payment that had a
// page (review of 3d's fixes, call 1: the age query had a subquery per due
// hold, and JIT compiled it for seconds past the worker's 1 s): the totals
// still read in well under the budget, with JIT off, and right. In the
// test's transaction, ANALYZEd so the planner sees the rows as a real
// backlog would; all of it is rolled back.
func TestTotalsInALargeBacklog(t *testing.T) {
	if testing.Short() {
		t.Skip("inserts 60,000 holds")
	}
	// A load test: under -race the inserts take minutes and the timing
	// says nothing (owner's decision, 2026-12-29). Run it on its own:
	// go test ./internal/checkout -run TestTotalsInALargeBacklog -count=1
	if raceEnabled {
		t.Skip("load test: run it without -race (see the comment)")
	}
	tx := testTx(t)
	ctx := context.Background()
	repo := NewRepository(tx)
	f := newFixture(t, tx, 1)
	policy := TotalsPolicy{RefundAlertAfter: time.Hour, PaymentExpiryGrace: 2 * time.Minute}
	before, err := repo.Totals(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	const holds, paid = 60000, 20000
	exec(t, tx, `INSERT INTO users (email, password_hash, first_name, last_name)
		SELECT $1 || '-backlog-' || n || '@test.invalid', 'x', 'Test', 'Backlog' FROM generate_series(1, $2::int) n`, f.tag, holds)
	// Due from 300 days ago, one second apart: the oldest is 300 days.
	exec(t, tx, `INSERT INTO holds (user_id, event_id, expires_at)
		SELECT user_id, $2, now() - interval '300 days' + (row_number() OVER (ORDER BY user_id) - 1) * interval '1 second'
		FROM users WHERE email LIKE $1 || '-backlog-%'`, f.tag, f.eventID)
	// The oldest holds' payments failed 90 s after their sessions ended
	// with them (late webhooks), so the oldest is due 300 days - 90 s ago.
	exec(t, tx, `INSERT INTO payments (user_id, hold_id, provider_id, provider_payment_id, amount, currency,
			payment_status, checkout_url, session_expires_at, updated_at)
		SELECT h.user_id, h.hold_id, (SELECT provider_id FROM payment_providers ORDER BY provider_id LIMIT 1),
			$1 || '-backlog-' || h.hold_id, 50, 'USD', 'failed', 'https://pay.test/x', h.expires_at, h.expires_at + interval '90 seconds'
		FROM holds h WHERE h.event_id = $2 ORDER BY h.expires_at LIMIT $3`, f.tag, f.eventID, paid)
	exec(t, tx, `ANALYZE holds`)
	exec(t, tx, `ANALYZE payments`)

	start := time.Now()
	got, err := repo.Totals(ctx, policy)
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if took > totalsBudget/2 {
		t.Errorf("the totals took %v in a backlog of %d due holds; want under %v (the worker gives them %v)", took, holds, totalsBudget/2, totalsBudget)
	}
	if n := got.HoldsPastExpiry - before.HoldsPastExpiry; n != holds {
		t.Errorf("%d more holds past their expiry, want %d", n, holds)
	}
	if want := 300*24*time.Hour - 90*time.Second; got.OldestPastExpiry != want {
		t.Errorf("oldest %v, want %v (the oldest hold, due from its late failure)", got.OldestPastExpiry, want)
	}
	var jit string
	if err := tx.QueryRow(ctx, `SHOW jit`).Scan(&jit); err != nil || jit != "off" {
		t.Errorf("jit after the read: %q, %v; want off (TurnOffJIT)", jit, err)
	}
	t.Logf("the totals took %v with %d due holds", took, holds)
}
