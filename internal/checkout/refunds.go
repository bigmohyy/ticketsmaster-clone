package checkout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// refundCallMargin is how much time a refunds run must have left, beyond
// one provider call, to claim another refund: a claim pushes the refund's
// next try back, so one claimed and then cut by the run's deadline would
// wait its backoff for nothing.
const refundCallMargin = 2 * time.Second

// refundAlertEvery is how often the overdue refunds are logged at ERROR
// while there are any (Claude's call: once an hour, not every run).
const refundAlertEvery = time.Hour

// overdueListed is how many overdue refunds the alert names.
const overdueListed = 20

// RefundPolicy holds the refunds job's settings (config.WorkerConfig).
type RefundPolicy struct {
	// RetryMin is the wait after the first try, doubling per try
	// (REFUND_RETRY_MIN, default 1m)...
	RetryMin time.Duration
	// RetryMax ...up to this (REFUND_RETRY_MAX, default 1h).
	RetryMax time.Duration
	// AlertAfter: a refund still owed this long after it fell due, or
	// given up on, is logged at ERROR (REFUND_ALERT_AFTER, default 24h).
	AlertAfter time.Duration
	// CallTimeout bounds one provider call (config.PaymentProviderTimeout):
	// a run stops claiming when less than this (and a margin) is left.
	CallTimeout time.Duration
}

// Refunder gives back the money that couldn't become an order: the
// worker's refunds job (Step 5 design, build step 5, decisions 3 to 5).
// For each refund due, in turn, oldest first:
//   - claim it in a short transaction of its own (SKIP LOCKED: a webhook
//     or another worker holding it is left alone), counting the attempt
//     and pushing its next try back (RetryMin doubling, at most
//     RetryMax), and commit;
//   - call the provider with no lock held (RefundSession, the session
//     saved on the payment, decision 1);
//   - save what it answered in a new short transaction: "refunded" closes
//     the payment through the webhook's own refundTookMoney (hold →
//     payment locks; succeeded → refunded, nothing owed), and the
//     webhook's payment.refunded, arriving second, is an ignored
//     duplicate (or the other way round); any other status waits for the
//     webhook and the next try; a refusal (a 4xx but 401, 403, 408, 425
//     and 429), or no session to refund, gives up (refund_failed_at,
//     ERROR once); the provider unavailable waits for the next try (WARN,
//     throttled); a 401 or 403 means our key is wrong, not the refund
//     impossible (build step 5 fixes, item 2): the refund stays queued
//     with its normal backoff (at most REFUND_RETRY_MAX), never given up,
//     with an ERROR (throttled) until the key is fixed (follow-up 2,
//     item 2).
//
// No idempotency key is sent with a refund (build step 5 fixes, item 1,
// option b): fakepay refunds by session and answers a repeat with
// "refunded". A real provider needs one that stays the same on every try
// for a payment (open-items, Production hardening).
type Refunder struct {
	repo     *Repository
	provider PaymentProvider
	policy   RefundPolicy
	now      func() time.Time

	unavailable  *logging.Throttled // provider down: one line per 10 s
	unauthorized *logging.Throttled // 401/403, our key: one ERROR per 10 s

	mu        sync.Mutex
	lastAlert time.Time // the last overdue alert (zero: none yet)
}

// NewRefunder returns the refunds job working on repo (the pool).
func NewRefunder(repo *Repository, provider PaymentProvider, policy RefundPolicy) (*Refunder, error) {
	if repo == nil || provider == nil {
		return nil, errors.New("checkout: refunds need a repository and a provider")
	}
	if policy.RetryMin <= 0 || policy.RetryMax < policy.RetryMin || policy.AlertAfter <= 0 || policy.CallTimeout <= 0 {
		return nil, errors.New("checkout: the refund waits, alert time and call timeout must be more than 0, the longest wait at least the shortest")
	}
	return &Refunder{repo: repo, provider: provider, policy: policy, now: time.Now,
		unavailable:  logging.NewThrottled(logging.ThrottleEvery, time.Now),
		unauthorized: logging.NewThrottled(logging.ThrottleEvery, time.Now)}, nil
}

// RefundResult is what one refunds run did.
type RefundResult struct {
	Refunded    int // closed by the provider's answer (or already by its webhook)
	Waiting     int // the provider answered, not refunded yet: the webhook or the next try
	Unavailable int // the provider couldn't be reached: the next try
	// Unauthorized: the provider answered 401 or 403 (our key): queued,
	// tried again on its backoff.
	Unauthorized int
	GivenUp      int // refused, or no session: refund_failed_at
	Failed       int // anything else (an unreadable answer, our database): the next try
}

// Any says whether the run claimed anything.
func (r RefundResult) Any() bool {
	return r.Refunded+r.Waiting+r.Unavailable+r.Unauthorized+r.GivenUp+r.Failed > 0
}

// RefundDue tries every refund due, one at a time, until none is (nil) or
// ctx is done. It stops claiming when ctx's deadline leaves less than one
// provider call and a margin (nil: the next run goes on). A refund whose
// call or save fails is counted and left for its next try; the run goes on
// with the others. An error means the claim itself failed (the database),
// or ctx ended (the shutdown).
func (r *Refunder) RefundDue(ctx context.Context) (RefundResult, error) {
	var result RefundResult
	for {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < r.policy.CallTimeout+refundCallMargin {
			return result, nil
		}
		if err := ctx.Err(); err != nil {
			return result, fmt.Errorf("refunds (stopped after %d refunded): %w", result.Refunded, err)
		}
		claim, ok, err := r.repo.claimDueRefund(ctx, r.policy.RetryMin, r.policy.RetryMax)
		if err != nil {
			return result, err
		}
		if !ok {
			return result, nil
		}
		r.refund(ctx, claim, &result)
	}
}

// refund calls the provider for one claimed refund and saves its answer.
func (r *Refunder) refund(ctx context.Context, c refundClaim, result *RefundResult) {
	attrs := []any{"job", "refunds", "payment_id", c.PaymentID, "hold_id", c.HoldID, "attempt", c.Attempts}
	if c.SessionID == nil {
		r.giveUp(ctx, c, result, append(attrs, "reason", "no_provider_session"),
			"refund owed but the payment has no provider session to refund; given up, a person must refund it")
		return
	}
	answer, err := r.provider.RefundSession(ctx, *c.SessionID)
	var refused *ProviderRefusedError
	switch {
	case err == nil && answer.Status == ProviderRefunded:
		closed, err := r.close(ctx, c)
		if err != nil {
			result.Failed++
			if ctx.Err() != nil {
				// The run's deadline or the shutdown cut the save: no
				// ERROR, the webhook or the next try closes it.
				return
			}
			slog.ErrorContext(ctx, "refunds: the provider refunded the payment, but saving it failed; the webhook or the next try closes it",
				append(attrs, "error", err)...)
			return
		}
		result.Refunded++
		if closed {
			slog.InfoContext(ctx, "refunds: payment refunded", attrs...)
		} else {
			slog.InfoContext(ctx, "refunds: payment refunded; its webhook had already closed it", attrs...)
		}
	case err == nil:
		result.Waiting++
		slog.InfoContext(ctx, "refunds: the provider hasn't refunded the payment yet; waiting for its webhook or the next try",
			append(attrs, "provider_status", answer.Status)...)
	case errors.As(err, &refused) && (refused.Status == http.StatusUnauthorized || refused.Status == http.StatusForbidden):
		r.keepUnauthorized(ctx, c, result, append(attrs, "status", refused.Status, "code", refused.Code))
	case errors.As(err, &refused):
		r.giveUp(ctx, c, result, append(attrs, "reason", "provider_refused", "status", refused.Status, "code", refused.Code),
			"refund refused by the provider; given up, a person must look")
	case errors.Is(err, ErrProviderUnavailable):
		result.Unavailable++
		r.unavailable.Warn(ctx, "refunds: the payment provider is unavailable; the refund is tried again later", append(attrs, "error", err)...)
	case ctx.Err() != nil:
		// The run's deadline or the shutdown cut the call: its next try
		// was already pushed back by the claim.
		result.Failed++
	default:
		result.Failed++
		slog.ErrorContext(ctx, "refunds: the refund call failed; tried again later", append(attrs, "error", err)...)
	}
}

// giveUp marks the refund failed (decision 4) and logs it at ERROR once:
// only the run that marks it logs it. A refund the webhook closed during
// the call isn't marked: it counts as refunded, at INFO.
func (r *Refunder) giveUp(ctx context.Context, c refundClaim, result *RefundResult, attrs []any, msg string) {
	marked, err := r.repo.markRefundFailed(ctx, c.PaymentID)
	if err != nil {
		result.Failed++
		slog.ErrorContext(ctx, "refunds: giving up on a refund failed; tried again later", append(attrs, "error", err)...)
		return
	}
	if marked {
		result.GivenUp++
		slog.ErrorContext(ctx, "refunds: "+msg, attrs...)
		return
	}
	// Not marked: the money is no longer owed (its webhook refunded it
	// during the call), so there is nothing to give up on.
	result.Refunded++
	slog.InfoContext(ctx, "refunds: payment refunded; its webhook had already closed it", attrs...)
}

// keepUnauthorized leaves a refund the provider answered 401 or 403
// queued (item 2 of the fixes; follow-up 2, item 2): its backoff was
// already pushed by the claim, so it is tried again on the normal
// schedule. An ERROR, throttled: the key needs fixing. A refund the
// webhook closed during the call counts as refunded, at INFO (follow-up,
// item 4).
func (r *Refunder) keepUnauthorized(ctx context.Context, c refundClaim, result *RefundResult, attrs []any) {
	owed, err := r.repo.refundStillOwed(ctx, c.PaymentID)
	if err != nil {
		result.Failed++
		if ctx.Err() == nil {
			slog.ErrorContext(ctx, "refunds: checking a refund the provider answered 401/403 failed; tried again later", append(attrs, "error", err)...)
		}
		return
	}
	if !owed {
		result.Refunded++
		slog.InfoContext(ctx, "refunds: payment refunded; its webhook had already closed it", attrs...)
		return
	}
	result.Unauthorized++
	r.unauthorized.Error(ctx, "refunds: the payment provider refused our API key (401/403); check PAYMENT_PROVIDER_API_KEY. The refund stays queued and is tried again on its backoff", attrs...)
}

// close records the provider's "refunded" (decision 3) with the webhook's
// own refundTookMoney, under the same locks (hold → payment): a payment
// that owes money back (succeeded or failed, refund_due_at set) becomes
// refunded, nothing owed. closed is false when its webhook did it first. A
// payment in any other state (a succeeded one owing nothing: it paid for
// an order) is never refunded here: an error (follow-up, item 5). A
// refund that finds an order behind the payment anyway is logged at ERROR,
// like the webhook's.
func (r *Refunder) close(ctx context.Context, c refundClaim) (closed bool, err error) {
	var refundedSold bool
	err = inTxRetrying(ctx, r.repo, func(tx *Repository) error {
		closed, refundedSold = false, false // a retry starts over
		if _, err := tx.lockHoldForWebhook(ctx, c.HoldID); err != nil {
			return err
		}
		pay, err := tx.lockPayment(ctx, c.PaymentID)
		if err != nil {
			return err
		}
		if pay.Status == paymentRefunded {
			return nil // refunded already
		}
		if (pay.Status != paymentSucceeded && pay.Status != paymentFailed) || pay.RefundDueAt == nil {
			return fmt.Errorf("payment %d is %s owing nothing; not refunded", pay.ID, pay.Status)
		}
		var out eventOutcome
		if err := refundTookMoney(ctx, tx, pay.ID, &out); err != nil {
			return err
		}
		closed, refundedSold = true, out.refundedSold
		return nil
	})
	if err == nil && refundedSold {
		slog.ErrorContext(ctx, "refunds: the provider refunded a payment that has an order; the order and its tickets are unchanged, a person must look",
			"job", "refunds", "payment_id", c.PaymentID, "hold_id", c.HoldID)
	}
	return closed, err
}

// CheckOverdue logs, at ERROR, the refunds a person must look at: owed for
// longer than AlertAfter, or given up on (decision 4 and
// REFUND_ALERT_AFTER). At most once per refundAlertEvery while there are
// any, naming the oldest overdueListed; nothing when there are none.
func (r *Refunder) CheckOverdue(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.lastAlert.IsZero() && r.now().Sub(r.lastAlert) < refundAlertEvery {
		return nil
	}
	overdue, err := r.repo.overdueRefunds(ctx, r.policy.AlertAfter, overdueListed)
	if err != nil {
		return err
	}
	if len(overdue) == 0 {
		return nil
	}
	r.lastAlert = r.now()
	ids := make([]int64, len(overdue))
	var givenUp []int64
	for i, o := range overdue {
		ids[i] = o.PaymentID
		if o.FailedAt != nil {
			givenUp = append(givenUp, o.PaymentID)
		}
	}
	slog.ErrorContext(ctx, "refunds owed for too long or given up on; a person must look",
		"job", "refunds", "total", overdue[0].Total, "payment_ids", ids, "given_up_ids", givenUp,
		"alert_after", r.policy.AlertAfter.String())
	return nil
}

// NextRefund returns how long until the next refund is due (negative when
// one already is), by Postgres's clock; ok is false when none is owed.
func (r *Refunder) NextRefund(ctx context.Context) (wait time.Duration, ok bool, err error) {
	return r.repo.nextRefundDue(ctx)
}

// refundClaim is a refund the job claimed.
type refundClaim struct {
	PaymentID int64
	HoldID    int64
	SessionID *string // the provider's session; nil: none to refund
	Attempts  int     // this one included
}

// claimDueRefund claims the refund due longest, ok false when none is.
func (r *Repository) claimDueRefund(ctx context.Context, retryMin, retryMax time.Duration) (refundClaim, bool, error) {
	row, err := r.q.ClaimDueRefund(ctx, db.ClaimDueRefundParams{RetryMinMs: retryMin.Milliseconds(), RetryMaxMs: retryMax.Milliseconds()})
	if errors.Is(err, pgx.ErrNoRows) {
		return refundClaim{}, false, nil
	}
	if err != nil {
		return refundClaim{}, false, fmt.Errorf("claim due refund: %w", err)
	}
	return refundClaim{PaymentID: row.PaymentID, HoldID: row.HoldID, SessionID: row.ProviderSessionID, Attempts: int(row.RefundAttempts)}, true, nil
}

// markRefundFailed gives up on a refund still owed; marked false when it
// wasn't (refunded meanwhile, or already given up on).
func (r *Repository) markRefundFailed(ctx context.Context, paymentID int64) (bool, error) {
	n, err := r.q.MarkRefundFailed(ctx, paymentID)
	if err != nil {
		return false, fmt.Errorf("mark refund failed: %w", err)
	}
	return n == 1, nil
}

// refundStillOwed says whether a payment still owes a refund the job
// may try (not refunded, not given up).
func (r *Repository) refundStillOwed(ctx context.Context, paymentID int64) (bool, error) {
	owed, err := r.q.RefundStillOwed(ctx, paymentID)
	if err != nil {
		return false, fmt.Errorf("refund still owed: %w", err)
	}
	return owed, nil
}

// nextRefundDue returns how long until the next refund is due, by
// Postgres's clock; ok false when none is owed (or every one is given up).
func (r *Repository) nextRefundDue(ctx context.Context) (wait time.Duration, ok bool, err error) {
	ms, err := r.q.NextRefundDue(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("next refund due: %w", err)
	}
	return time.Duration(ms) * time.Millisecond, true, nil
}

// overdueRefund is a refund a person must look at.
type overdueRefund struct {
	PaymentID int64
	FailedAt  *time.Time // given up on
	Total     int        // every overdue refund, not just those listed
}

// overdueRefunds lists up to limit overdue refunds, the oldest first.
func (r *Repository) overdueRefunds(ctx context.Context, alertAfter time.Duration, limit int32) ([]overdueRefund, error) {
	rows, err := r.q.OverdueRefunds(ctx, db.OverdueRefundsParams{AlertAfterMs: alertAfter.Milliseconds(), MaxRows: limit})
	if err != nil {
		return nil, fmt.Errorf("overdue refunds: %w", err)
	}
	out := make([]overdueRefund, len(rows))
	for i, row := range rows {
		out[i] = overdueRefund{PaymentID: row.PaymentID, FailedAt: row.RefundFailedAt, Total: int(row.Total)}
	}
	return out, nil
}
