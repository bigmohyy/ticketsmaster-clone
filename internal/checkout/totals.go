package checkout

import (
	"context"
	"fmt"
	"time"
)

// Totals is what exists right now in checkout, for the worker's metrics
// (Phase 2 step 3b): read at each scrape, so they show the real numbers
// even after a restart.
type Totals struct {
	ActiveHolds        int64 // active and not yet past their expiry
	HoldsPastExpiry    int64 // still active past it: the expiry job is behind or stuck
	PaymentsInProgress int64 // pending with a checkout page whose session hasn't ended: a fan may be paying
	RefundsOwed        int64 // money to give back, not given up on
	RefundsOverdue     int64 // of those, owed for longer than alertAfter
	RefundsGivenUp     int64 // a person must look (refund_failed_at)
}

// Totals counts them; alertAfter is REFUND_ALERT_AFTER, the age from which
// an owed refund is overdue.
func (r *Repository) Totals(ctx context.Context, alertAfter time.Duration) (Totals, error) {
	row, err := r.q.CheckoutTotals(ctx, alertAfter.Milliseconds())
	if err != nil {
		return Totals{}, fmt.Errorf("checkout totals: %w", err)
	}
	return Totals{
		ActiveHolds:        row.ActiveHolds,
		HoldsPastExpiry:    row.HoldsPastExpiry,
		PaymentsInProgress: row.PaymentsInProgress,
		RefundsOwed:        row.RefundsOwed,
		RefundsOverdue:     row.RefundsOverdue,
		RefundsGivenUp:     row.RefundsGivenUp,
	}, nil
}
