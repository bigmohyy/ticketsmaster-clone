package checkout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The expiry worker's waits (Step 4 design 4.8): it sleeps until the next
// active hold expires, at least ExpiryMinWait (a hold already due, or one
// due within it, waits that long) and at most ExpiryMaxWait, which covers
// holds created during the sleep that expire sooner than the one it waited
// for: a hold is expired at most ExpiryMaxWait after its expiry.
const (
	ExpiryMinWait = time.Second
	ExpiryMaxWait = 30 * time.Second
)

// expiryBatchSize is how many due holds one listing returns. Each is
// expired in its own transaction; the listing repeats until a short one.
const expiryBatchSize = 1000

// Expirer expires holds past their expiry: the worker's hold-expiry job
// (Step 4 design 4.8; Postgres only, the cache Redis only to clear seat
// statuses). Each hold is expired in its own transaction, as the API does
// it (expirePastHold): lock the hold, re-check that it is still active and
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

// ExpireDue expires every active hold past its expiry, in batches, until a
// listing comes back short. A hold that fails is counted and skipped, so
// one bad hold doesn't keep the others waiting; the run then ends with an
// error naming the first failure (the job logs it at ERROR, decided
// 2026-11-30 for every job), and the next run tries it again. It stops
// between holds when ctx is done (the shutdown, or the run's deadline):
// each hold is one transaction, so a stopped one rolls back whole.
func (e *Expirer) ExpireDue(ctx context.Context) (ExpiryResult, error) {
	var result ExpiryResult
	for {
		ids, err := e.repo.listExpiredHolds(ctx, e.batchSize)
		if err != nil {
			return result, fmt.Errorf("hold expiry (after expiring %d): %w", result.Expired, err)
		}
		var firstErr error
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return result, fmt.Errorf("hold expiry (stopped after expiring %d): %w", result.Expired, err)
			}
			freed, expired, err := e.expire(ctx, id)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
					return result, fmt.Errorf("hold expiry (stopped after expiring %d): %w", result.Expired, err)
				}
				result.Failed++
				if firstErr == nil {
					firstErr = fmt.Errorf("expire hold %d: %w", id, err)
				}
				continue
			}
			if expired {
				result.Expired++
				result.Tickets += freed
			}
		}
		if firstErr != nil {
			// Not listed again in this run: the failed holds would come back
			// first, and a hold failing every time would loop.
			return result, fmt.Errorf("hold expiry (%d failed, %d expired): %w", result.Failed, result.Expired, firstErr)
		}
		if len(ids) < int(e.batchSize) {
			return result, nil
		}
	}
}

// expire expires one hold if it is still active and past its expiry once
// locked, and says how many tickets it freed. A hold that ended or was
// extended since the listing is left alone (expired false).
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

// listExpiredHolds returns up to batchSize active holds past their expiry
// (Postgres's clock), oldest first. It locks nothing.
func (r *Repository) listExpiredHolds(ctx context.Context, batchSize int32) ([]int64, error) {
	ids, err := r.q.ListExpiredHolds(ctx, batchSize)
	if err != nil {
		return nil, fmt.Errorf("list expired holds: %w", err)
	}
	return ids, nil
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
