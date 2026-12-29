package checkout

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// Totals is what exists right now in checkout, for the worker's metrics
// (Phase 2 step 3b): read at each scrape, so they show the real numbers
// even after a restart.
type Totals struct {
	ActiveHolds     int64 // active and not yet past their expiry
	HoldsPastExpiry int64 // still active past it and due (not within a payment's grace): the expiry job is behind or stuck
	// OldestPastExpiry is how long the oldest of those has been due: since
	// its expiry, or since what its payments held it for ended (a pending
	// one's grace, a failed one's failure, if later; 0 when there is none;
	// 3d fixes, item 1, and their review's call 2).
	OldestPastExpiry   time.Duration
	PaymentsInProgress int64 // pending with a checkout page whose session hasn't ended: a fan may be paying
	RefundsOwed        int64 // money to give back, not given up on
	RefundsOverdue     int64 // of those, owed for longer than alertAfter
	RefundsGivenUp     int64 // a person must look (refund_failed_at)
}

// TotalsPolicy is what the totals are judged by.
type TotalsPolicy struct {
	// RefundAlertAfter is REFUND_ALERT_AFTER: the age from which an owed
	// refund is overdue.
	RefundAlertAfter time.Duration
	// PaymentExpiryGrace is PAYMENT_EXPIRY_GRACE: a hold past its expiry
	// whose payment is in progress isn't due until its session ended this
	// long ago, so it isn't counted past its expiry until then, as the
	// expiry job wouldn't expire it (3c fixes).
	PaymentExpiryGrace time.Duration
}

// Totals counts them, in one read-only snapshot with Postgres's JIT off
// (review of 3d's fixes, call 1: compiling the query cost seconds in a large
// backlog, the moment these numbers matter most).
func (r *Repository) Totals(ctx context.Context, policy TotalsPolicy) (Totals, error) {
	var row db.CheckoutTotalsRow
	err := database.WithSnapshot(ctx, r.conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.TurnOffJIT(ctx); err != nil {
			return fmt.Errorf("turn off jit: %w", err)
		}
		var err error
		row, err = q.CheckoutTotals(ctx, db.CheckoutTotalsParams{
			AlertAfterMs: policy.RefundAlertAfter.Milliseconds(),
			GraceMs:      policy.PaymentExpiryGrace.Milliseconds(),
		})
		return err
	})
	if err != nil {
		return Totals{}, fmt.Errorf("checkout totals: %w", err)
	}
	return Totals{
		ActiveHolds:        row.ActiveHolds,
		HoldsPastExpiry:    row.HoldsPastExpiry,
		OldestPastExpiry:   time.Duration(row.OldestPastExpirySeconds * float64(time.Second)),
		PaymentsInProgress: row.PaymentsInProgress,
		RefundsOwed:        row.RefundsOwed,
		RefundsOverdue:     row.RefundsOverdue,
		RefundsGivenUp:     row.RefundsGivenUp,
	}, nil
}
