package checkout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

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

// expiryLockTimeout is how long one expiry transaction waits for a lock
// (SET LOCAL lock_timeout; decided 2026-12-08, after review, 500 ms after
// the second review). The hold row is never waited for (NOWAIT: a locked
// one fails at once with the same lock_not_available); its tickets can be,
// behind another transaction touching them. Every hold transaction is
// short, so a wait this long means one is stuck: the hold is skipped until
// the next run, not counted as a failure, and the run goes on. It must be
// at least 1 ms (lockTimeoutSetting).
const expiryLockTimeout = 500 * time.Millisecond

// ExpirySkipWarnAfter is how many runs in a row may skip the same hold
// (its row locked by another transaction, or its tickets locked past the
// lock timeout) before it is reported, once, in ExpiryResult.Stuck
// (decided 2026-12-08, after review): one skip is a busy moment, the same
// hold skipped run after run is a stuck transaction someone must look at.
// A run that stops before reaching the hold (the shutdown, its deadline)
// neither counts nor breaks the series: "in a row" counts the runs that
// tried it. One that tried it and didn't skip it ends the series, even if
// that run then stopped.
const ExpirySkipWarnAfter = 5

// Expirer expires holds past their expiry: the worker's hold-expiry job
// (Step 4 design 4.8; Postgres only, the cache Redis only to clear seat
// statuses). Each hold is expired in its own transaction, as the API does
// it (expirePastHold): lock the hold without waiting (one another
// transaction has locked is skipped until the next run), re-check that it is still active and
// past its expiry by Postgres's clock (a PATCH, DELETE or payment may have
// ended or extended it since the listing), end it as expired, free its
// tickets in ID order, commit; then its sections' cached seat statuses are
// cleared (4.7). The lock order is every hold transaction's: the hold row,
// then its tickets by ID. A lock not granted within expiryLockTimeout
// skips the hold until the next run.
type Expirer struct {
	repo        *Repository
	seats       seatForgetter
	batchSize   int32         // expiryBatchSize; smaller in tests
	lockTimeout time.Duration // expiryLockTimeout; shorter in tests

	mu    sync.Mutex    // one run at a time (RunScheduled never overlaps them anyway)
	skips map[int64]int // holds skipped by the latest runs: how many runs in a row

	beforeExpire func(holdID int64) // a test hook, run before each hold is tried; nil in production
}

// NewExpirer returns an expirer working on repo (the pool). seats clears
// the cached seat statuses, or is nil without Redis.
func NewExpirer(repo *Repository, seats SeatCache) *Expirer {
	return &Expirer{repo: repo, seats: newSeatForgetter(seats), batchSize: expiryBatchSize, lockTimeout: expiryLockTimeout}
}

// ExpiryResult is what one expiry run did.
type ExpiryResult struct {
	Expired int // holds expired, those of an unfinished run too
	Tickets int // tickets they freed
	Failed  int // holds whose transaction failed (left active for the next run)
	Skipped int // holds left for the next run: the hold's row locked (NOWAIT), or a ticket's lock not granted within the lock timeout
	// Stuck lists the holds this run skipped for the ExpirySkipWarnAfter-th
	// run in a row: each is listed once, when it reaches that count.
	Stuck []int64
}

// ExpireDue expires every active hold past its expiry, in batches, once
// each: the listing goes on after the last hold listed until it comes back
// short, so a hold skipped or failed in this run isn't listed again in it.
// A hold another transaction has locked is skipped (NOWAIT, decided
// 2026-12-10), never waited for, and tried again by the next run; so is
// one whose tickets stay locked past the lock timeout. Both are counted in
// Skipped, not as failures. A hold that fails is counted and skipped, so one bad hold doesn't keep the
// others waiting; the run then ends, after that batch, with an error
// naming the first failure (the job logs it at ERROR, decided 2026-11-30
// for every job), and the next run tries it again. It stops between holds
// when ctx is done (the shutdown, or the run's deadline): each hold is one
// transaction, so a stopped one rolls back whole; that error says how many
// expired and failed, and the first failure.
//
// Skips are counted per hold across runs (ExpirySkipWarnAfter, Stuck). A
// hold the run tried and didn't skip (expired, found extended or ended,
// failed) loses its count, whether the run finished or not (decided
// 2026-12-10, after review). A run that listed every due hold also forgets
// the holds it never saw (no longer due); one that stopped early keeps the
// counts of the holds it didn't reach. A run that listed every due hold
// is complete even if a hold failed (its last batch came back short).
func (e *Expirer) ExpireDue(ctx context.Context) (result ExpiryResult, err error) {
	var (
		after    expiryCursor
		firstErr error
		complete bool
	)
	e.mu.Lock()
	defer e.mu.Unlock()
	skipped := map[int64]int{}    // the holds this run skipped: their new counts
	tried := map[int64]struct{}{} // every hold this run tried (skipped ones too)
	defer func() {
		if !complete {
			for id, n := range e.skips {
				if _, seen := tried[id]; !seen {
					skipped[id] = n
				}
			}
		}
		e.skips = skipped
	}()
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
			if e.beforeExpire != nil {
				e.beforeExpire(h.ID)
			}
			freed, expired, err := e.expire(ctx, h.ID)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
					return result, stopped(err) // not tried: the stop decided nothing about it
				}
			}
			tried[h.ID] = struct{}{}
			if err != nil {
				if isLockTimeout(err) {
					result.Skipped++
					skipped[h.ID] = e.skips[h.ID] + 1
					if skipped[h.ID] == ExpirySkipWarnAfter {
						result.Stuck = append(result.Stuck, h.ID)
					}
					continue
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
		// Only a short batch means every due hold was listed (the third
		// review of build step 7, 2026-12-10). A run with a failure stops
		// after this batch: complete if it was short, even with the failure,
		// so the holds no longer due are forgotten; not if it was full (the
		// due holds after it were never listed, so their counts are kept).
		complete = len(due) < int(e.batchSize)
		if firstErr != nil {
			return result, fmt.Errorf("hold expiry (%d failed, %d expired): %w", result.Failed, result.Expired, firstErr)
		}
		if complete {
			return result, nil
		}
		after = due[len(due)-1]
	}
}

// expire expires one hold if it is still active and past its expiry once
// locked, and says how many tickets it freed. A hold that ended or was
// extended since the listing is left alone (expired false). A hold another
// transaction has locked now (NOWAIT), or a lock its tickets wait for
// longer than the lock timeout, returns lock_not_available (isLockTimeout).
func (e *Expirer) expire(ctx context.Context, holdID int64) (freed int, expired bool, err error) {
	var (
		eventID   int64
		tickets   []ticketInSection
		unstarted int64 // payments failed without a page, logged after the commit
	)
	lockTimeout, err := lockTimeoutSetting(e.lockTimeout)
	if err != nil {
		return 0, false, err
	}
	err = inTxRetrying(ctx, e.repo, func(tx *Repository) error {
		tickets, expired, unstarted = nil, false, 0 // a retry starts over
		if err := tx.q.SetLocalLockTimeout(ctx, lockTimeout); err != nil {
			return fmt.Errorf("set lock timeout: %w", err)
		}
		h, ok, err := tx.lockHoldForExpiry(ctx, holdID)
		if err != nil || !ok {
			return err
		}
		if err := tx.endHold(ctx, holdID, statusExpired); err != nil {
			return err
		}
		// Payments that never got a page can't start any more: failed
		// with the hold, before its tickets (hold → payment → tickets).
		// One with a page is left for its webhook (build step 5, D9).
		if unstarted, err = tx.failUnstartedHoldPayments(ctx, holdID); err != nil {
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
		if unstarted > 0 {
			slog.InfoContext(ctx, "expired a hold whose payment never opened its checkout page; the payment failed", "hold_id", holdID, "payments", unstarted)
		}
		e.seats.forget(ctx, eventID, tickets)
	}
	return len(tickets), expired, nil
}

// lockTimeoutSetting returns d as a lock_timeout value, in whole
// milliseconds. It refuses anything under 1 ms: Postgres reads "0ms" as no
// timeout at all, so a typo would make every hold wait forever again.
func lockTimeoutSetting(d time.Duration) (string, error) {
	if d < time.Millisecond {
		return "", fmt.Errorf("expiry lock timeout %s: must be at least 1ms (0 disables it)", d)
	}
	return fmt.Sprintf("%dms", d.Milliseconds()), nil
}

// isLockTimeout reports whether err is Postgres's lock_not_available: a
// lock not granted within lock_timeout, or a row locked by another
// transaction under NOWAIT.
func isLockTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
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
// extended meanwhile: nothing to do). A hold another transaction has
// locked returns lock_not_available at once (NOWAIT).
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
