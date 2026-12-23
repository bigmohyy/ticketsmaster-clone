package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// deleteExpiredSessions deletes up to batchSize sessions expired at now,
// and returns how many it deleted (DeleteExpiredSessions: a session being
// extended meanwhile is skipped, not deleted).
func (r *Repository) deleteExpiredSessions(ctx context.Context, now time.Time, batchSize int32) (int64, error) {
	n, err := r.q.DeleteExpiredSessions(ctx, db.DeleteExpiredSessionsParams{Now: now, BatchSize: batchSize})
	if err != nil {
		return 0, fmt.Errorf("delete expired sessions: %w", err)
	}
	return n, nil
}

// cleanupBatchSize is how many expired sessions one DELETE removes (decided
// 2026-11-30, option 1A): each batch is its own short statement, so its row
// locks never hold up a login or a sliding session for long.
const cleanupBatchSize = 1000

// SessionCleaner deletes expired sessions (build step 8; the worker's
// session-cleanup job). A session past its expires_at is useless, since a
// lookup already refuses it, but nothing else deletes its row, so without
// this the sessions table would grow with every login. Expired sessions are
// deleted as soon as they have expired, with no grace period (decided
// 2026-11-30, option 3A): they answer the same 401 as no session at all.
// Their Redis entries need nothing: they expire on their own.
//
// "Expired" is judged by the worker's clock, while the API judges by its
// own: every server must keep its clock synced (NTP; cloud servers are, to
// milliseconds). A worker clock running ahead would delete sessions the
// API still considers valid, and their fans would get 401 early.
type SessionCleaner struct {
	now       func() time.Time
	batchSize int32 // cleanupBatchSize; smaller in tests
	// deleteBatch runs one batch: repo.deleteExpiredSessions, replaced in
	// tests to script what each batch returns.
	deleteBatch func(ctx context.Context, now time.Time, batchSize int32) (int64, error)
}

// NewSessionCleaner returns a cleaner deleting from repo's sessions. now is
// the clock (time.Now, or a fake in tests).
func NewSessionCleaner(repo *Repository, now func() time.Time) *SessionCleaner {
	return &SessionCleaner{now: now, batchSize: cleanupBatchSize, deleteBatch: repo.deleteExpiredSessions}
}

// CleanupResult is what one cleanup run did.
type CleanupResult struct {
	// Deleted counts the sessions deleted, those of an unfinished run too.
	Deleted int64
	// Batches counts the DELETE statements that ran.
	Batches int
}

// DeleteExpired deletes every session expired at the start of the run (the
// cutoff is read once, so the clock moving during the run changes
// nothing), in batches, until a batch deletes none (no pause between
// batches, decided 2026-11-30, option 2A; no cap per run, option 6A: the
// job's deadline of one interval bounds it). A short batch doesn't end the
// run (found in review, 2026-11-30): a batch skips the rows a sliding
// session holds locked, so it can come back short with a backlog behind
// it. Sessions expiring during the run wait for the next one, and every
// batch but the last deletes at least one row, so a run always ends.
//
// It stops between batches when ctx is done (the worker's shutdown, or the
// run's deadline). On an error, the result still says what was deleted
// before it, and the error repeats that count, so the job's ERROR line
// shows it (errors are always logged, decided 2026-11-30). A batch whose
// error is the cancellation itself (errors.Is(err, ctx.Err())) says
// "stopped", like a stop between batches; any other error says "failed",
// even near the deadline (found in review, 2026-12-01: a dropped connection
// just before it must not look like a normal stop).
//
// The count can run low: a batch cut off by the deadline may still have
// been committed by the server, so the logged count can be up to one batch
// (1,000) short. Harmless: those rows are gone either way.
func (c *SessionCleaner) DeleteExpired(ctx context.Context) (CleanupResult, error) {
	var result CleanupResult
	now := c.now()
	for {
		if err := ctx.Err(); err != nil {
			return result, fmt.Errorf("session cleanup (stopped after deleting %d): %w", result.Deleted, err)
		}
		n, err := c.deleteBatch(ctx, now, c.batchSize)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
				return result, fmt.Errorf("session cleanup (stopped after deleting %d): %w", result.Deleted, err)
			}
			return result, fmt.Errorf("session cleanup (failed after deleting %d): %w", result.Deleted, err)
		}
		result.Batches++
		if n == 0 {
			return result, nil
		}
		result.Deleted += n
	}
}

// NewOrgSessionCleaner returns a cleaner deleting expired organizer
// sessions (step 6), with the same batches and rules as the fan sessions'.
// The worker's session-cleanup job runs both.
func NewOrgSessionCleaner(repo *Repository, now func() time.Time) *SessionCleaner {
	return &SessionCleaner{now: now, batchSize: cleanupBatchSize, deleteBatch: repo.deleteExpiredOrgSessions}
}
