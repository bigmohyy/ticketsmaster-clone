package checkout

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// The errors of the payments endpoints (Step 5 design; their codes are
// part of the API).
var (
	errPaymentNotFound = apperr.NotFound("payment_not_found", "Payment not found.")
	// errEventCancelled: the hold's event was cancelled; it can't be paid
	// for (5.1). Not not_on_sale: payment doesn't re-check the sale window.
	errEventCancelled = apperr.Conflict("event_cancelled", "This event was cancelled.")
	// errPaymentAttemptsExhausted: PAYMENT_MAX_ATTEMPTS_PER_HOLD payments
	// were already started for this hold (D7).
	errPaymentAttemptsExhausted = apperr.Conflict("payment_attempts_exhausted",
		"Too many payment attempts for this hold. Release it and hold the tickets again to retry.")
	// errPaymentInProgress: PATCH or DELETE on a hold whose payment is in
	// progress, pending with a checkout page (D8): the amount being paid
	// can't change under it.
	errPaymentInProgress = apperr.Conflict("payment_in_progress",
		"A payment for this hold is in progress. Wait until it finishes.")
	// errFreeOrderNotSupported: the hold's tickets are all free; the
	// provider can't charge $0 (third review, call 1b). Refused before any
	// payment is stored.
	errFreeOrderNotSupported = apperr.Conflict("free_order_not_supported",
		"These tickets are free, and free orders aren't supported yet.")
	// errPaymentRefused: the provider refused the session (call 1a); the
	// payment failed without a page, so it isn't counted as an attempt.
	// The hold stays the fan's, its extension (D6) kept.
	errPaymentRefused = apperr.Conflict("payment_not_started",
		"The payment provider refused to start this payment. Your hold is still yours; it may have been extended. Try again or release it.")
	// errPaymentStopped: the hold was changed, released or expired while the
	// provider opened the session, which failed the payment; its page is
	// never handed out.
	errPaymentStopped = apperr.Conflict("payment_not_started",
		"The payment was stopped: its hold was changed, released or expired while it was starting.")
	// errPaymentEndedByProvider: the provider ended the payment (declined
	// or expired: its payment.failed or payment.expired event; or refunded
	// early, which also ended the hold: follow-up 3, item 3) before its
	// page was stored; the page is never handed out.
	errPaymentEndedByProvider = apperr.Conflict("payment_not_started",
		"The payment provider ended this payment before its page could be shown. If your hold is still active, try again or release it.")
)

// providerRetryAfter is the Retry-After of 503 payment_provider_unavailable.
const providerRetryAfter = 5 * time.Second

// errProviderUnavailable is D14's answer: the payment stays pending with
// its reference, so the fan's retry calls the provider again with it.
func errProviderUnavailable(cause error) error {
	e := apperr.Unavailable("payment_provider_unavailable",
		"The payment provider can't be reached right now. Please try again in a few seconds.", providerRetryAfter)
	e.Cause = cause
	e.ExpectedOutage = true
	return e
}

// PaymentPolicy holds the settings of payments (config.PaymentsConfig).
type PaymentPolicy struct {
	// HoldExtension: starting a payment extends the hold to now + this
	// (HOLD_PAYMENT_EXTENSION, D6)...
	HoldExtension time.Duration
	// HoldMaxLifetime: ...never past its created_at + this
	// (HOLD_MAX_LIFETIME).
	HoldMaxLifetime time.Duration
	// MaxAttemptsPerHold bounds the hold's payments that got a checkout
	// page (PAYMENT_MAX_ATTEMPTS_PER_HOLD, D7).
	MaxAttemptsPerHold int
	// MaxRowsPerHold bounds all of the hold's payment rows, pages or not
	// (PAYMENT_MAX_ROWS_PER_HOLD); at least MaxAttemptsPerHold.
	MaxRowsPerHold int
	// ExpiryGrace: a payment in progress whose session ended longer ago
	// than this, with no word from the provider, is abandoned (D15,
	// PAYMENT_EXPIRY_GRACE): failed by whoever finds it.
	ExpiryGrace time.Duration
}

// Payments runs the payments' business rules (Step 5 design): starting a
// payment for a hold, reading one, and applying the provider's events
// (the webhook and the conversion, build step 4: webhook.go).
type Payments struct {
	repo         *Repository
	provider     PaymentProvider
	seats        seatForgetter // a hold POST /payments expires (past its expiry)
	policy       PaymentPolicy
	newReference func() string
	recorder     Recorder     // noRecorder unless WithRecorder sets one
	hooks        paymentHooks // unset in production
}

// paymentHooks are points in StartPayment where a test makes something
// happen at an exact moment.
type paymentHooks struct {
	// afterCommit runs after the payment's transaction committed, before
	// the provider call (proves no lock is held during the call).
	afterCommit func()
	// webhookAfterLookup runs in HandleEvent after the unlocked reference
	// lookup, before the transaction (proves the re-checks under the
	// locks).
	webhookAfterLookup func()
	// webhookBetweenLocks runs in HandleEvent's transaction after the
	// hold's lock, before the payment's (proves the lock order hold →
	// payment, and that the hold is locked).
	webhookBetweenLocks func()
	// webhookBeforeCommit runs at the end of HandleEvent's transaction,
	// before its commit (proves what is logged only after it).
	webhookBeforeCommit func()
	// webhookFailBeforeCommit, when set, ends HandleEvent's transaction
	// with its error just before the commit, after the event was applied,
	// so the transaction rolls back (proves a rolled-back event records no
	// order and no refund owed).
	webhookFailBeforeCommit func() error
}

// run calls hook when a test set it.
func (paymentHooks) run(hook func()) {
	if hook != nil {
		hook()
	}
}

// NewPayments returns the payments service.
func NewPayments(repo *Repository, provider PaymentProvider, seats SeatCache, policy PaymentPolicy) (*Payments, error) {
	if repo == nil || provider == nil {
		return nil, errors.New("checkout: payments need a repository and a provider")
	}
	if policy.HoldExtension <= 0 || policy.HoldMaxLifetime < policy.HoldExtension {
		return nil, errors.New("checkout: the payment's hold extension must be more than 0, the hold's maximum lifetime at least that")
	}
	if policy.MaxAttemptsPerHold < 1 {
		return nil, errors.New("checkout: at least one payment attempt per hold")
	}
	if policy.MaxRowsPerHold < policy.MaxAttemptsPerHold {
		return nil, errors.New("checkout: the payment rows per hold must be at least the attempts per hold")
	}
	if policy.ExpiryGrace <= 0 {
		return nil, errors.New("checkout: the payment expiry grace must be more than 0")
	}
	return &Payments{repo: repo, provider: provider, seats: newSeatForgetter(seats), policy: policy, newReference: newPaymentReference, recorder: noRecorder{}}, nil
}

// Payment is a payment as the API shows it.
type Payment struct {
	ID          int64
	HoldID      int64
	Status      string
	AmountCents int64
	Currency    string
	// CheckoutURL is the provider's page the fan pays on; nil until the
	// provider answered (a retry of POST /payments gets it).
	CheckoutURL *string
	// ExpiresAt is when the provider session ends, the extended hold's
	// expiry (D6).
	ExpiresAt *time.Time
	CreatedAt time.Time
	// OrderID is the order the payment became; nil when none. A succeeded
	// payment without one is money the provider took that can't become an
	// order: it is owed back (build step 4).
	OrderID *int64
}

func newPaymentFromRow(p paymentRow) Payment {
	return Payment{
		ID: p.ID, HoldID: p.HoldID, Status: p.Status, AmountCents: p.AmountCents, Currency: p.Currency,
		CheckoutURL: p.CheckoutURL, ExpiresAt: p.SessionExpiresAt, CreatedAt: p.CreatedAt, OrderID: p.OrderID,
	}
}

// StartPayment starts paying for one of the fan's holds (POST /payments,
// Step 5 design 5.0-5.2). In one transaction, under the hold's lock (then
// its payment's: the lock order hold → payment):
//   - the hold must be the fan's (else 404 hold_not_found); a converted
//     hold answers 200 with the payment that paid for it, read through its
//     order, whatever its status now (refunded by the provider after the
//     order, included; D7, build step 4); else it must be active (else its 410), its event not
//     cancelled (409 event_cancelled). The sale window and ticket_limit
//     are not checked again (5.1);
//   - a payment in progress (pending with a checkout page) is returned as
//     it is, even past the hold's expiry: its outcome decides (D8, D9; as
//     POST /holds answers hold_exists for such a hold). Unless it is
//     abandoned (its session ended over PAYMENT_EXPIRY_GRACE ago with no
//     word from the provider, build step 5): it is failed, as the expiry
//     worker would, and the call goes on as for a hold without one. A pending payment
//     without a page is returned too while the hold isn't past its expiry
//     (created false: a repeated POST, a 503's retry, or the loser of two
//     at once);
//   - past its expiry by Postgres's clock (an extension racing an expiry
//     loses), the hold is expired here, as PATCH does (expirePastHold): a
//     pending payment without a page failed, the hold ended, its tickets
//     freed, committed, then 410 hold_expired;
//   - else a hold whose tickets are all free is 409
//     free_order_not_supported (nothing stored); under
//     PAYMENT_MAX_ATTEMPTS_PER_HOLD payments that got a page and
//     PAYMENT_MAX_ROWS_PER_HOLD payment rows in all (409
//     payment_attempts_exhausted either way), the hold is extended (D6)
//     and a pending payment inserted with a new reference (D5), its amount
//     the hold's held prices.
//
// Then, after the commit and never under a lock, the provider is called
// with the reference (the idempotency key) when the payment has no
// checkout URL yet, and the URL is stored. Until then the payment is
// pending but not in progress: PATCH, DELETE and POST /holds' stale-hold
// path may still fail it and go on (refuseWhilePaying). So:
//   - a provider that can't be reached is 503 payment_provider_unavailable
//     (D14): the payment stays pending, and the retry calls again with the
//     same reference;
//   - a provider refusing the session (a 4xx: a bad key, a session ending
//     too soon) fails the payment, not counted as an attempt: 409
//     payment_not_started, the hold usable and its extension kept (third
//     review, call 1a);
//   - a page that arrives after the payment was failed is never stored or
//     returned: 409 payment_not_started.
//
// created is true when this call inserted the payment row (201), even if
// the webhook settled the payment before its page was stored; false when
// it returned one it found (200).
func (p *Payments) StartPayment(ctx context.Context, userID, holdID int64) (payment Payment, created bool, err error) {
	var (
		row          paymentRow
		expiredEvent int64             // set when the hold was found past its expiry and expired
		freed        []ticketInSection // its tickets, for the seat cache
		failed       stoppedPayment    // a payment this call failed, logged after the commit
		refusal      error             // a refusal answered after the commit (the failure above kept)
	)
	err = inTxRetrying(ctx, p.repo, func(tx *Repository) error {
		row, created, expiredEvent, freed, failed, refusal = paymentRow{}, false, 0, nil, stoppedPayment{}, nil // a retry starts over
		h, ok, err := tx.lockHold(ctx, holdID, userID)
		if err != nil {
			return err
		}
		if !ok {
			return errHoldNotFound
		}
		if h.Status == statusConverted {
			// Paid: 200 with the payment that paid for it, through its
			// order, whatever its status now (D7, build step 4).
			paid, ok, err := tx.holdOrderPayment(ctx, h.ID)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("hold %d is converted without an order", h.ID)
			}
			row = paid
			return nil
		}
		if h.Status != statusActive {
			return endedError(h)
		}
		event, ok, err := tx.eventForHold(ctx, h.EventID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("hold %d: its event %d is gone", h.ID, h.EventID)
		}
		if event.Status == eventCancelled {
			return errEventCancelled
		}
		live, ok, err := tx.lockLivePayment(ctx, h.ID, p.policy.ExpiryGrace)
		if err != nil {
			return err
		}
		if ok && live.Status != paymentPending {
			// Succeeded, the hold still active: the webhook ends the hold
			// in the same transaction (converted, or ended when the money
			// is owed back), so this is a bug.
			return fmt.Errorf("hold %d is active with a %s payment %d", h.ID, live.Status, live.ID)
		}
		if ok && live.Abandoned {
			// Its session ended over the grace ago, with no word from the
			// provider: failed (its page kept: an attempt), as the expiry
			// worker would; the hold goes on without it.
			if ok, err := tx.failPayment(ctx, live.ID); err != nil || !ok {
				return orBug(err, "payment %d stopped being pending under its lock", live.ID)
			}
			failed, ok = stoppedPayment{ID: live.ID, Abandoned: true}, false
		}
		if ok && (live.CheckoutURL != nil || !h.PastExpiry) {
			row = live
			return nil
		}
		if h.PastExpiry {
			if ok {
				if _, err := tx.failUnstartedPayment(ctx, live.ID); err != nil {
					return err
				}
				failed = stoppedPayment{ID: live.ID}
			}
			if err := tx.endHold(ctx, h.ID, statusExpired); err != nil {
				return err
			}
			expiredEvent = h.EventID
			freed, err = tx.freeAllHoldTickets(ctx, h.ID)
			return err
		}
		amount, err := tx.holdAmountCents(ctx, h.ID)
		if err != nil {
			return err
		}
		// The refusals below commit (follow-up, item 2): an abandoned
		// payment failed above stays failed even when no new one can be
		// opened; nothing else has changed yet.
		if amount <= 0 {
			refusal = errFreeOrderNotSupported
			return nil
		}
		attempts, rows, err := tx.holdPaymentCounts(ctx, h.ID)
		if err != nil {
			return err
		}
		if attempts >= p.policy.MaxAttemptsPerHold || rows >= p.policy.MaxRowsPerHold {
			refusal = errPaymentAttemptsExhausted
			return nil
		}
		expiresAt, err := tx.extendHoldForPayment(ctx, h.ID, p.policy.HoldExtension, p.policy.HoldMaxLifetime)
		if err != nil {
			return err
		}
		row, err = tx.createPayment(ctx, newPayment{
			UserID: userID, HoldID: h.ID, Reference: p.newReference(), Currency: Currency,
			SessionExpiresAt: expiresAt, ProviderName: p.provider.Name(),
		})
		created = err == nil
		return err
	})
	if err != nil {
		return Payment{}, false, err
	}
	if expiredEvent != 0 {
		logStoppedPayment(ctx, failed, holdID, holdExpired)
		p.seats.forget(ctx, expiredEvent, freed)
		return Payment{}, false, errHoldExpired
	}
	if refusal != nil {
		logStoppedPayment(ctx, failed, holdID, paymentAbandoned)
		return Payment{}, false, refusal
	}
	logStoppedPayment(ctx, failed, holdID, holdPaidAgain)
	if p.hooks.afterCommit != nil {
		p.hooks.afterCommit()
	}
	if row.Status == paymentPending && row.CheckoutURL == nil {
		row, err = p.openSession(ctx, userID, row)
		if err != nil {
			return Payment{}, false, err
		}
	}
	return newPaymentFromRow(row), created, nil
}

// openSession calls the provider for the payment's session, stores its
// checkout URL, and returns the payment as it now is. The provider answers
// a repeated reference with the same session, so calling again after a
// lost answer is safe.
func (p *Payments) openSession(ctx context.Context, userID int64, row paymentRow) (paymentRow, error) {
	if row.SessionExpiresAt == nil {
		return paymentRow{}, fmt.Errorf("payment %d has no session expiry", row.ID)
	}
	session, err := p.provider.CreateSession(ctx, ProviderSessionInput{
		Reference: row.Reference, AmountCents: row.AmountCents, Currency: row.Currency, ExpiresAt: *row.SessionExpiresAt,
	})
	if errors.Is(err, ErrProviderUnavailable) {
		return paymentRow{}, errProviderUnavailable(fmt.Errorf("payment %d: %w", row.ID, err))
	}
	var refused *ProviderRefusedError
	if errors.As(err, &refused) {
		return p.refused(ctx, userID, row, refused)
	}
	if err != nil {
		return paymentRow{}, fmt.Errorf("payment %d: %w", row.ID, err)
	}
	// The session's ID first, whatever happens to the page (decision 1):
	// a payment failed meanwhile may still be paid, and its refund needs it.
	if err := p.repo.setProviderSession(ctx, row.ID, session.ID); err != nil {
		return paymentRow{}, err
	}
	stored, err := p.repo.setCheckoutURL(ctx, row.ID, session.URL)
	if err != nil {
		return paymentRow{}, err
	}
	if stored {
		row.CheckoutURL = &session.URL
		return row, nil
	}
	return p.pageAlreadySettled(ctx, userID, row.ID)
}

// refused fails a payment whose session the provider refused (call 1a):
// only while it is pending without a page, in its own short statement
// (the payment's row only, no hold lock). Having no page, it isn't counted
// as an attempt. Logged at WARN: a session ending too soon is the fan's bad
// luck, but a bad API key refuses every payment. The log says what really
// happened: failed, or another call's page returned, or already failed.
func (p *Payments) refused(ctx context.Context, userID int64, row paymentRow, refused *ProviderRefusedError) (paymentRow, error) {
	failed, err := p.repo.failUnstartedPayment(ctx, row.ID)
	if err != nil {
		return paymentRow{}, err
	}
	attrs := []any{"payment_id", row.ID, "hold_id", row.HoldID, "status", refused.Status, "code", refused.Code}
	if failed {
		slog.WarnContext(ctx, "payment provider refused a checkout session; the payment failed", attrs...)
		return paymentRow{}, errPaymentRefused.WithCause(refused)
	}
	now, err := p.pageAlreadySettled(ctx, userID, row.ID)
	switch {
	case err == nil && now.Status == paymentSucceeded:
		slog.WarnContext(ctx, "payment provider refused a checkout session; the payment had already succeeded, which was returned", attrs...)
	case err == nil && now.Status == paymentRefunded:
		slog.WarnContext(ctx, "payment provider refused a checkout session; the payment was already settled (refunded), which was returned", attrs...)
	case err == nil:
		slog.WarnContext(ctx, "payment provider refused a checkout session; another call had already stored the payment's page, which was returned", attrs...)
	case err == errPaymentStopped: //nolint:errorlint // our own sentinel, never wrapped here
		slog.WarnContext(ctx, "payment provider refused a checkout session; the payment had already been failed by a change to its hold", attrs...)
	case err == errPaymentEndedByProvider: //nolint:errorlint // our own sentinel, never wrapped here
		slog.WarnContext(ctx, "payment provider refused a checkout session; the provider had already ended the payment", attrs...)
	}
	return now, err
}

// pageAlreadySettled answers a payment whose page couldn't be stored or
// whose failure couldn't be recorded, with the payment as it now is:
//   - another call for it stored its page first: the first page stands,
//     returned;
//   - it already succeeded, or succeeded and was refunded (the webhook
//     beat us): returned with its order_id, or null when the money was
//     owed back (D7, build step 4; follow-up, item 5);
//   - the provider ended it (its payment.failed or payment.expired
//     arrived first): 409 payment_not_started, errPaymentEndedByProvider;
//   - it was failed by a change to its hold (changed, released or
//     expired): 409 payment_not_started, errPaymentStopped.
//
// Either way, a page that wasn't stored is never handed out.
func (p *Payments) pageAlreadySettled(ctx context.Context, userID, paymentID int64) (paymentRow, error) {
	now, ok, err := p.repo.payment(ctx, paymentID, userID)
	if err != nil {
		return paymentRow{}, err
	}
	if ok && (now.Status == paymentPending && now.CheckoutURL != nil || now.Status == paymentSucceeded || now.Status == paymentRefunded) {
		return now, nil
	}
	if ok && now.Status == paymentFailed {
		ended, err := p.repo.paymentEndedByProvider(ctx, paymentID)
		if err != nil {
			return paymentRow{}, err
		}
		if ended {
			return paymentRow{}, errPaymentEndedByProvider
		}
	}
	return paymentRow{}, errPaymentStopped
}

// GetPayment returns one of the fan's payments (GET
// /payments/{payment_id}): 404 payment_not_found when it doesn't exist or
// is another fan's. Our database only: the fan's app polls this until the
// webhook has settled the payment; we never poll the provider (5.0).
func (p *Payments) GetPayment(ctx context.Context, userID, paymentID int64) (Payment, error) {
	row, ok, err := p.repo.payment(ctx, paymentID, userID)
	if err != nil {
		return Payment{}, err
	}
	if !ok {
		return Payment{}, errPaymentNotFound
	}
	return newPaymentFromRow(row), nil
}

// referenceEncoding writes references in lower-case base32 without
// padding.
var referenceEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// newPaymentReference returns a new reference, "pay_" and 128 random bits
// (D5): unguessable, and the provider's idempotency key.
func newPaymentReference() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand, Go 1.24+)
	return "pay_" + strings.ToLower(referenceEncoding.EncodeToString(b))
}
