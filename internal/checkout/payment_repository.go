package checkout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// The event statuses checkout decides on (events.event_status): a draft
// takes no holds and looks missing (404); a cancelled or postponed event
// takes no new holds (409 not_on_sale; postponed since 6.8 P3/P4), and a
// cancelled one's payments can't become orders.
const (
	eventDraft     = "draft"
	eventCancelled = "cancelled"
	eventPostponed = "postponed"
)

// Payment statuses (the payments.payment_status column; Step 5 design D4).
const (
	paymentPending   = "pending"
	paymentSucceeded = "succeeded"
	paymentFailed    = "failed"
	paymentRefunded  = "refunded"
)

// paymentRow is a payment as stored.
type paymentRow struct {
	ID               int64
	HoldID           int64
	Reference        string // provider_payment_id: our own pay_<random>
	AmountCents      int64
	Currency         string
	Status           string
	CheckoutURL      *string
	SessionExpiresAt *time.Time
	CreatedAt        time.Time
	// OrderID is the order the payment became, nil when none. Read by
	// payment and holdOrderPayment only; nil elsewhere (a pending payment
	// has none).
	OrderID *int64
	// Abandoned: in progress (pending with a page), but its session ended
	// over PAYMENT_EXPIRY_GRACE ago without word from the provider (build
	// step 5, D15). Read by lockLivePayment only.
	Abandoned bool
}

// lockLivePayment locks the hold's pending or succeeded payment, ok false
// when it has none, saying whether it is abandoned (its session ended
// over grace ago, by Postgres's clock). Called after the hold's lock.
func (r *Repository) lockLivePayment(ctx context.Context, holdID int64, grace time.Duration) (paymentRow, bool, error) {
	row, err := r.q.LockLivePayment(ctx, db.LockLivePaymentParams{HoldID: holdID, GraceMs: grace.Milliseconds()})
	if errors.Is(err, pgx.ErrNoRows) {
		return paymentRow{}, false, nil
	}
	if err != nil {
		return paymentRow{}, false, fmt.Errorf("lock live payment: %w", err)
	}
	return paymentRow{
		ID: row.PaymentID, HoldID: row.HoldID, Reference: row.ProviderPaymentID, AmountCents: row.AmountCents,
		Currency: row.Currency, Status: row.PaymentStatus, CheckoutURL: row.CheckoutUrl,
		SessionExpiresAt: row.SessionExpiresAt, CreatedAt: row.CreatedAt, Abandoned: row.Abandoned,
	}, true, nil
}

// holdOrderPayment reads the payment that paid for a converted hold,
// through its order, whatever its status now; ok false when the hold has
// no order. Called under the hold's lock.
func (r *Repository) holdOrderPayment(ctx context.Context, holdID int64) (paymentRow, bool, error) {
	row, err := r.q.GetHoldOrderPayment(ctx, holdID)
	if errors.Is(err, pgx.ErrNoRows) {
		return paymentRow{}, false, nil
	}
	if err != nil {
		return paymentRow{}, false, fmt.Errorf("get hold order payment: %w", err)
	}
	orderID := row.OrderID
	return paymentRow{
		ID: row.PaymentID, HoldID: row.HoldID, Reference: row.ProviderPaymentID, AmountCents: row.AmountCents,
		Currency: row.Currency, Status: row.PaymentStatus, CheckoutURL: row.CheckoutUrl,
		SessionExpiresAt: row.SessionExpiresAt, CreatedAt: row.CreatedAt, OrderID: &orderID,
	}, true, nil
}

// paymentEndedByProvider says whether the provider ended the payment
// (an applied payment.failed or payment.expired event, or a parked
// payment.refunded).
func (r *Repository) paymentEndedByProvider(ctx context.Context, paymentID int64) (bool, error) {
	ended, err := r.q.PaymentEndedByProvider(ctx, &paymentID)
	if err != nil {
		return false, fmt.Errorf("payment ended by provider: %w", err)
	}
	return ended, nil
}

// holdPaymentCounts counts the hold's payments: attempts (those that got a
// checkout page) and rows (all of them).
func (r *Repository) holdPaymentCounts(ctx context.Context, holdID int64) (attempts, rows int, err error) {
	n, err := r.q.CountHoldPayments(ctx, holdID)
	if err != nil {
		return 0, 0, fmt.Errorf("count hold payments: %w", err)
	}
	return int(n.Attempts), int(n.PaymentRows), nil
}

// setProviderSession saves the provider's session ID the first time we
// learn it, whatever the payment's status (build step 5, decision 1).
func (r *Repository) setProviderSession(ctx context.Context, paymentID int64, sessionID string) error {
	if _, err := r.q.SetPaymentProviderSession(ctx, db.SetPaymentProviderSessionParams{PaymentID: paymentID, SessionID: &sessionID}); err != nil {
		return fmt.Errorf("set provider session of payment %d: %w", paymentID, err)
	}
	return nil
}

// failUnstartedPayment marks the payment failed if it is still pending
// without a checkout page; ok false when it wasn't (it has a page now, or
// was settled).
func (r *Repository) failUnstartedPayment(ctx context.Context, paymentID int64) (bool, error) {
	n, err := r.q.FailUnstartedPayment(ctx, paymentID)
	if err != nil {
		return false, fmt.Errorf("fail unstarted payment: %w", err)
	}
	return n == 1, nil
}

// holdAmountCents is what a payment for the locked hold would charge.
func (r *Repository) holdAmountCents(ctx context.Context, holdID int64) (int64, error) {
	cents, err := r.q.HoldAmountCents(ctx, &holdID)
	if err != nil {
		return 0, fmt.Errorf("hold amount: %w", err)
	}
	return cents, nil
}

// extendHoldForPayment extends a locked active hold for its payment and
// returns its new expires_at (ExtendHoldForPayment).
func (r *Repository) extendHoldForPayment(ctx context.Context, holdID int64, extension, maxLifetime time.Duration) (time.Time, error) {
	expiresAt, err := r.q.ExtendHoldForPayment(ctx, db.ExtendHoldForPaymentParams{
		HoldID: holdID, ExtensionMs: extension.Milliseconds(), MaxLifetimeMs: maxLifetime.Milliseconds(),
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("extend hold for payment: %w", err)
	}
	return expiresAt, nil
}

// newPayment is what createPayment stores.
type newPayment struct {
	UserID, HoldID   int64
	Reference        string
	Currency         string
	SessionExpiresAt time.Time
	ProviderName     string
}

// createPayment inserts a pending payment for a locked hold, its amount
// the hold's held prices.
func (r *Repository) createPayment(ctx context.Context, p newPayment) (paymentRow, error) {
	expires := p.SessionExpiresAt
	row, err := r.q.CreatePayment(ctx, db.CreatePaymentParams{
		UserID: p.UserID, HoldID: p.HoldID, Reference: p.Reference, Currency: p.Currency,
		SessionExpiresAt: &expires, ProviderName: p.ProviderName,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return paymentRow{}, fmt.Errorf("create payment: the payment provider %q isn't in payment_providers", p.ProviderName)
	}
	if err != nil {
		return paymentRow{}, fmt.Errorf("create payment: %w", err)
	}
	return paymentRow{
		ID: row.PaymentID, HoldID: p.HoldID, Reference: p.Reference, AmountCents: row.AmountCents,
		Currency: p.Currency, Status: paymentPending, SessionExpiresAt: &expires, CreatedAt: row.CreatedAt,
	}, nil
}

// setCheckoutURL records the provider's checkout page while the payment
// is pending without one; ok false otherwise (another call stored its page
// first, or the payment was failed meanwhile).
func (r *Repository) setCheckoutURL(ctx context.Context, paymentID int64, url string) (bool, error) {
	n, err := r.q.SetPaymentCheckoutURL(ctx, db.SetPaymentCheckoutURLParams{PaymentID: paymentID, CheckoutUrl: &url})
	if err != nil {
		return false, fmt.Errorf("set checkout url: %w", err)
	}
	return n == 1, nil
}

// payment reads one of the fan's payments with its order (nil when none),
// ok false when it doesn't exist or is another fan's.
func (r *Repository) payment(ctx context.Context, paymentID, userID int64) (paymentRow, bool, error) {
	row, err := r.q.GetPayment(ctx, db.GetPaymentParams{PaymentID: paymentID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return paymentRow{}, false, nil
	}
	if err != nil {
		return paymentRow{}, false, fmt.Errorf("get payment: %w", err)
	}
	return paymentRow{
		ID: row.PaymentID, HoldID: row.HoldID, Reference: row.ProviderPaymentID, AmountCents: row.AmountCents,
		Currency: row.Currency, Status: row.PaymentStatus, CheckoutURL: row.CheckoutUrl,
		SessionExpiresAt: row.SessionExpiresAt, CreatedAt: row.CreatedAt, OrderID: row.OrderID,
	}, true, nil
}
