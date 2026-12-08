package checkout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// The expiry worker sleeps until the next active hold expires (Step 4
// design 4.8), within these bounds.
const (
	// ExpiryMinWait is the shortest sleep between two runs: a hold already
	// due, or due within it, waits that long, so a backlog or a hold that
	// keeps failing never makes the worker spin.
	ExpiryMinWait = time.Second
	// ExpiryMaxWait is the longest sleep: it covers holds created during
	// the sleep that expire sooner than the one the worker waits for, so a
	// hold is expired at most ExpiryMaxWait after its expiry.
	ExpiryMaxWait = 30 * time.Second
)

// expiryBatchSize is how many due holds one listing returns. Each is
// expired in its own transaction; the listing goes on after the last one
// listed until a short one.
const expiryBatchSize = 1000

// Expirer expires holds past their expiry: the worker's hold-expiry job
// (Step 4 design 4.8; Postgres only, the cache Redis only to clear seat
// statuses). Each hold is expired in its own transaction, as the API does
// it (expirePastHold): lock the hold (one another transaction has locked
// is skipped until the next run), re-check that it is still active and
// past its expiry by Postgres's clock (a PATCH, DELETE or payment may have
// ended or extended it since the listing), end it as expired, free its
// tickets in ID order, commit; then its sections' cached seat statuses are
// cleared (4.7). The lock order is every hold transaction's: the hold row,
// then its tickets by ID.
type Expirer struct {
	repo      *Repository
	seats     seatForgetter
	batchSize int32 // expiryBatchSize; smaller in tests
}

// NewExpirer returns an expirer working on repo (the pool). seats clears
// the cached seat statuses, or is nil without Redis.
func NewExpirer(repo *Repository, seats SeatCache) *Expirer {
	return &Expirer{repo: repo, seats: newSeatForgetter(seats), batchSize: expiryBatchSize}
}

// ExpiryResult is what one expiry run did.
type ExpiryResult struct {
	Expired int // holds expired, those of an unfinished run too
	Tickets int // tickets they freed
	Failed  int // holds whose transaction failed (left active for the next run)
}

// ExpireDue expires every active hold past its expiry, in batches, once
// each: the listing goes on after the last hold listed until it comes back
// short, so a hold skipped or failed in this run isn't listed again in it.
// A hold another transaction has locked is skipped (SKIP LOCKED, decided
// 2026-12-08), never waited for, and tried again by the next run. A hold
// that fails is counted and skipped, so one bad hold doesn't keep the
// others waiting; the run then ends, after that batch, with an error
// naming the first failure (the job logs it at ERROR, decided 2026-11-30
// for every job), and the next run tries it again. It stops between holds
// when ctx is done (the shutdown, or the run's deadline): each hold is one
// transaction, so a stopped one rolls back whole; that error says how many
// expired and failed, and the first failure.
func (e *Expirer) ExpireDue(ctx context.Context) (ExpiryResult, error) {
	var (
		result   ExpiryResult
		after    expiryCursor
		firstErr error
	)
	stopped := func(err error) error {
		if firstErr != nil {
			return fmt.Errorf("hold expiry (stopped after expiring %d, %d failed; first failure: %w): %w", result.Expired, result.Failed, firstErr, err)
		}
		return fmt.Errorf("hold expiry (stopped after expiring %d, %d failed): %w", result.Expired, result.Failed, err)
	}
	for {
		due, err := e.repo.listExpiredHolds(ctx, after, e.batchSize)
		if err != nil {
			return result, stopped(err)
		}
		for _, h := range due {
			if err := ctx.Err(); err != nil {
				return result, stopped(err)
			}
			freed, expired, err := e.expire(ctx, h.ID)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
					return result, stopped(err)
				}
				result.Failed++
				if firstErr == nil {
					firstErr = fmt.Errorf("expire hold %d: %w", h.ID, err)
				}
				continue
			}
			if expired {
				result.Expired++
				result.Tickets += freed
			}
		}
		if firstErr != nil {
			return result, fmt.Errorf("hold expiry (%d failed, %d expired): %w", result.Failed, result.Expired, firstErr)
		}
		if len(due) < int(e.batchSize) {
			return result, nil
		}
		after = due[len(due)-1]
	}
}

// expire expires one hold if it is still active and past its expiry once
// locked, and says how many tickets it freed. A hold that ended or was
// extended since the listing, or that another transaction has locked now,
// is left alone (expired false).
func (e *Expirer) expire(ctx context.Context, holdID int64) (freed int, expired bool, err error) {
	var (
		eventID int64
		tickets []ticketInSection
	)
	err = inTxRetrying(ctx, e.repo, func(tx *Repository) error {
		tickets, expired = nil, false // a retry starts over
		h, ok, err := tx.lockHoldForExpiry(ctx, holdID)
		if err != nil || !ok {
			return err
		}
		if err := tx.endHold(ctx, holdID, statusExpired); err != nil {
			return err
		}
		if tickets, err = tx.freeAllHoldTickets(ctx, holdID); err != nil {
			return err
		}
		eventID, expired = h.EventID, true
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	if expired {
		e.seats.forget(ctx, eventID, tickets)
	}
	return len(tickets), expired, nil
}

// NextExpiry returns how long until the next active hold expires
// (negative when one is already due), by Postgres's clock; ok is false
// when no hold is active.
func (e *Expirer) NextExpiry(ctx context.Context) (wait time.Duration, ok bool, err error) {
	return e.repo.nextHoldExpiry(ctx)
}

// expiryCursor is where a listing of due holds goes on from: after this
// hold, in (expires_at, hold_id) order. The zero value starts at the
// beginning.
type expiryCursor struct {
	ID        int64
	ExpiresAt time.Time
}

// listExpiredHolds returns up to batchSize active holds past their expiry
// (Postgres's clock), oldest first, after the cursor. It locks nothing.
func (r *Repository) listExpiredHolds(ctx context.Context, after expiryCursor, batchSize int32) ([]expiryCursor, error) {
	rows, err := r.q.ListExpiredHolds(ctx, db.ListExpiredHoldsParams{
		AfterExpiresAt: after.ExpiresAt, AfterHoldID: after.ID, BatchSize: batchSize,
	})
	if err != nil {
		return nil, fmt.Errorf("list expired holds: %w", err)
	}
	due := make([]expiryCursor, len(rows))
	for i, row := range rows {
		due[i] = expiryCursor{ID: row.HoldID, ExpiresAt: row.ExpiresAt}
	}
	return due, nil
}

// expiringHold is a hold the worker locked to expire.
type expiringHold struct {
	ID      int64
	EventID int64
}

// lockHoldForExpiry locks a hold only while it is still active and past
// its expiry, re-checked under the lock; ok is false otherwise (ended or
// extended meanwhile: nothing to do).
func (r *Repository) lockHoldForExpiry(ctx context.Context, holdID int64) (expiringHold, bool, error) {
	row, err := r.q.LockHoldForExpiry(ctx, holdID)
	if errors.Is(err, pgx.ErrNoRows) {
		return expiringHold{}, false, nil
	}
	if err != nil {
		return expiringHold{}, false, fmt.Errorf("lock hold for expiry: %w", err)
	}
	return expiringHold{ID: row.HoldID, EventID: row.EventID}, true, nil
}
