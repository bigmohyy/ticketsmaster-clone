package checkout

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// holdUnpublished is the stopReason of a payment failed because its
// event was unpublished (6.8 P3/P4).
const holdUnpublished stopReason = "released: its event was unpublished"

// EventHoldsReleased is what ReleaseEventHolds did, for after the caller's
// commit: the freed tickets' sections (for the seat cache) and the
// payments it failed (to log).
type EventHoldsReleased struct {
	// Holds is how many active holds ended.
	Holds   int
	freed   []ticketInSection
	stopped []stoppedHoldPayment
}

type stoppedHoldPayment struct {
	holdID  int64
	payment stoppedPayment
	reason  stopReason
}

// Sections returns the distinct sections of the freed tickets, sorted.
func (r EventHoldsReleased) Sections() []int64 {
	var out []int64
	for _, t := range r.freed {
		out = append(out, t.SectionID)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// LogStoppedPayments logs the payments ReleaseEventHolds failed, as every
// other hold change does after its commit (logStoppedPayment). Call it
// only once the caller's transaction has committed.
func (r EventHoldsReleased) LogStoppedPayments(ctx context.Context) {
	for _, s := range r.stopped {
		logStoppedPayment(ctx, s.payment, s.holdID, s.reason)
	}
}

// PaymentsInProgressError is ReleaseEventHolds refusing: fans are paying
// (their checkout pages are open) on some of the event's holds. Nothing
// was changed; the caller rolls back.
type PaymentsInProgressError struct {
	// Count is how many payments are in progress.
	Count int
	// RetryAfter is when the last of them stops counting as in progress
	// if no word comes from the provider: its session's end plus
	// PAYMENT_EXPIRY_GRACE, from now (at least 1 s). A webhook may end
	// them sooner.
	RetryAfter time.Duration
}

// Error says how many payments are in progress; the organizer's answer
// (409 sales_in_progress) is built from the fields, not from this text.
func (e *PaymentsInProgressError) Error() string {
	return fmt.Sprintf("%d payments in progress on the event's holds", e.Count)
}

// ReleaseEventHolds ends every active hold of an event and frees its
// tickets, in the caller's transaction (conn: a pgx.Tx), for an
// unpublish (6.8 P3/P4). The caller must already hold the event FOR
// UPDATE: then no claim (which reads the event FOR KEY SHARE first) can
// start or change a hold meanwhile, and the lock order event → hold →
// payment → tickets is the one PATCH /holds uses.
//
// The holds are locked by hold ID in one statement, then each one's live
// payment. Any payment in progress (pending with a checkout page, its
// session not ended over grace ago) refuses the whole unpublish with a
// *PaymentsInProgressError counting them all (5b review, item 1), before
// anything changes. Otherwise each hold's payment not in progress is
// failed (refuseWhilePaying, as DELETE /holds does), the hold ends
// released, or expired when past its expiry, and its held tickets go back
// to available, locked by ticket ID. A succeeded payment on an active
// hold (a broken state) fails it with a plain error (a 500, logged at
// ERROR), before anything changes.
func ReleaseEventHolds(ctx context.Context, conn Conn, eventID int64, grace time.Duration) (EventHoldsReleased, error) {
	tx := NewRepository(conn)
	rows, err := tx.q.LockActiveEventHolds(ctx, eventID)
	if err != nil {
		return EventHoldsReleased{}, fmt.Errorf("lock event holds: %w", err)
	}
	// Every live payment locked first: none can become in progress
	// (its page stored) between this count and the changes below.
	paying, lastEnd := 0, time.Time{}
	for _, h := range rows {
		live, ok, err := tx.lockLivePayment(ctx, h.HoldID, grace)
		if err != nil {
			return EventHoldsReleased{}, err
		}
		if ok && live.Status != paymentPending {
			// A succeeded payment on a hold still active: a broken state
			// (the webhook ends the hold in the transaction that settles
			// the payment). Not the fan's 409 payment_in_progress: a plain
			// error, so the organizer gets a 500 and it is logged at ERROR
			// (5b final nits, item 1). %s, not %w: settledOnActiveHoldError
			// unwraps to that 409.
			return EventHoldsReleased{}, fmt.Errorf("release event %d's holds: %s",
				eventID, (&settledOnActiveHoldError{HoldID: h.HoldID, PaymentID: live.ID, Status: live.Status}).Error())
		}
		if !ok || live.Abandoned || live.CheckoutURL == nil {
			continue // not in progress: refuseWhilePaying below fails it
		}
		paying++
		if live.SessionExpiresAt != nil && live.SessionExpiresAt.After(lastEnd) {
			lastEnd = *live.SessionExpiresAt
		}
	}
	if paying > 0 {
		wait := grace
		if !lastEnd.IsZero() {
			wait = time.Until(lastEnd.Add(grace))
		}
		return EventHoldsReleased{}, &PaymentsInProgressError{Count: paying, RetryAfter: max(wait, time.Second)}
	}
	var out EventHoldsReleased
	for _, h := range rows {
		failed, err := refuseWhilePaying(ctx, tx, h.HoldID, grace)
		if err != nil {
			return EventHoldsReleased{}, err
		}
		status, reason := statusReleased, holdUnpublished
		if h.PastExpiry {
			status, reason = statusExpired, holdExpired
		}
		if err := tx.endHold(ctx, h.HoldID, status); err != nil {
			return EventHoldsReleased{}, err
		}
		freed, err := tx.freeAllHoldTickets(ctx, h.HoldID)
		if err != nil {
			return EventHoldsReleased{}, err
		}
		out.freed = append(out.freed, freed...)
		if failed.ID != 0 {
			out.stopped = append(out.stopped, stoppedHoldPayment{holdID: h.HoldID, payment: failed, reason: reason})
		}
		out.Holds++
	}
	return out, nil
}
