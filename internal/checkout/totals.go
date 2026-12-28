package checkout

import (
	"context"
	"fmt"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// Totals is what exists right now in checkout, for the worker's metrics
// (Phase 2 step 3b): read at each scrape, so they show the real numbers
// even after a restart.
type Totals struct {
	ActiveHolds     int64 // active and not yet past their expiry
	HoldsPastExpiry int64 // still active past it and due (not within a payment's grace): the expiry job is behind or stuck
	// OldestPastExpiry is how long the oldest of those has been due: since
	// its expiry, or since its payment's grace ended when a payment was in
	// progress (0 when there is none; 3d fixes, item 1).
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

// Totals counts them.
func (r *Repository) Totals(ctx context.Context, policy TotalsPolicy) (Totals, error) {
	row, err := r.q.CheckoutTotals(ctx, db.CheckoutTotalsParams{
		AlertAfterMs: policy.RefundAlertAfter.Milliseconds(),
		GraceMs:      policy.PaymentExpiryGrace.Milliseconds(),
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
