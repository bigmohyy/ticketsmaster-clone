package checkout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// The webhook's data access (Step 5 design, build step 4): finding the
// payment an event is about, locking its hold then the payment, recording
// the event once, and the conversion's writes.

// paymentProviderID finds a provider's row by name.
func (r *Repository) paymentProviderID(ctx context.Context, name string) (int64, error) {
	id, err := r.q.GetPaymentProviderID(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("the payment provider %q isn't in payment_providers", name)
	}
	if err != nil {
		return 0, fmt.Errorf("get payment provider: %w", err)
	}
	return id, nil
}

// paymentRef is the payment an event is about, found without a lock.
type paymentRef struct {
	PaymentID, HoldID int64
}

// findPaymentByReference finds a provider's payment by our reference, ok
// false when we have none with it.
func (r *Repository) findPaymentByReference(ctx context.Context, providerID int64, reference string) (paymentRef, bool, error) {
	row, err := r.q.FindPaymentByReference(ctx, db.FindPaymentByReferenceParams{ProviderID: providerID, Reference: reference})
	if errors.Is(err, pgx.ErrNoRows) {
		return paymentRef{}, false, nil
	}
	if err != nil {
		return paymentRef{}, false, fmt.Errorf("find payment by reference: %w", err)
	}
	return paymentRef{PaymentID: row.PaymentID, HoldID: row.HoldID}, true, nil
}

// webhookHold is a payment's hold, locked for the webhook.
type webhookHold struct {
	ID, EventID, UserID int64
	Status              string
	ExpiresAt           time.Time
	PastExpiry          bool // active and past expires_at, by Postgres's clock
}

// lockHoldForWebhook locks a payment's hold (it always exists: the
// payment's foreign key).
func (r *Repository) lockHoldForWebhook(ctx context.Context, holdID int64) (webhookHold, error) {
	row, err := r.q.LockHoldForWebhook(ctx, holdID)
	if err != nil {
		return webhookHold{}, fmt.Errorf("lock hold %d for webhook: %w", holdID, err)
	}
	return webhookHold{
		ID: row.HoldID, EventID: row.EventID, UserID: row.UserID, Status: row.HoldStatus,
		ExpiresAt: row.ExpiresAt, PastExpiry: row.PastExpiry,
	}, nil
}

// lockedPayment is a payment locked for the webhook.
type lockedPayment struct {
	ID, HoldID, UserID int64
	AmountCents        int64
	Currency           string
	Status             string
	CheckoutURL        *string
	PaidAt             *time.Time
	RefundDueAt        *time.Time
	ProviderSessionID  *string
}

// lockPayment locks a payment by ID, after its hold's lock.
func (r *Repository) lockPayment(ctx context.Context, paymentID int64) (lockedPayment, error) {
	row, err := r.q.LockPayment(ctx, paymentID)
	if err != nil {
		return lockedPayment{}, fmt.Errorf("lock payment %d: %w", paymentID, err)
	}
	return lockedPayment{
		ID: row.PaymentID, HoldID: row.HoldID, UserID: row.UserID, AmountCents: row.AmountCents,
		Currency: row.Currency, Status: row.PaymentStatus, CheckoutURL: row.CheckoutUrl,
		PaidAt: row.PaidAt, RefundDueAt: row.RefundDueAt, ProviderSessionID: row.ProviderSessionID,
	}, nil
}

// What a stored provider event did (payment_events.outcome, follow-up of
// build step 4, item 2).
const (
	outcomeApplied = "applied" // it changed the payment (a parked refund: later)
	outcomeIgnored = "ignored" // nothing changed
	outcomeParked  = "parked"  // a refund waiting for the payment's success
)

// recordPaymentEvent stores a provider event once, with its outcome;
// false when it was stored before (a redelivery). paymentID 0 stores it
// with no payment.
func (r *Repository) recordPaymentEvent(ctx context.Context, providerID int64, eventID string, paymentID int64, eventType, outcome string) (bool, error) {
	var payment *int64
	if paymentID != 0 {
		payment = &paymentID
	}
	n, err := r.q.RecordPaymentEvent(ctx, db.RecordPaymentEventParams{
		ProviderID: providerID, ProviderEventID: eventID, PaymentID: payment, EventType: eventType, Outcome: outcome,
	})
	if err != nil {
		return false, fmt.Errorf("record payment event: %w", err)
	}
	return n == 1, nil
}

// setPaymentEventOutcome records what an event stored in this transaction
// did.
func (r *Repository) setPaymentEventOutcome(ctx context.Context, providerID int64, eventID, outcome string) error {
	n, err := r.q.SetPaymentEventOutcome(ctx, db.SetPaymentEventOutcomeParams{
		ProviderID: providerID, ProviderEventID: eventID, Outcome: outcome,
	})
	if err != nil {
		return fmt.Errorf("set payment event outcome: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("bug: set payment event outcome: event %q not stored", eventID)
	}
	return nil
}

// applyParkedRefunds settles the payment's parked refunds (the oldest
// applied, any other ignored) and says whether it had one.
func (r *Repository) applyParkedRefunds(ctx context.Context, paymentID int64) (bool, error) {
	n, err := r.q.ApplyParkedRefunds(ctx, &paymentID)
	if err != nil {
		return false, fmt.Errorf("apply parked refunds: %w", err)
	}
	return n > 0, nil
}

// paymentHasOrder says whether the payment itself became an order.
func (r *Repository) paymentHasOrder(ctx context.Context, paymentID int64) (bool, error) {
	has, err := r.q.PaymentHasOrder(ctx, paymentID)
	if err != nil {
		return false, fmt.Errorf("payment has order: %w", err)
	}
	return has, nil
}

// succeedPayment records a pending payment's success; refundDue marks
// money that can't become an order. paidAt nil: the event didn't say
// (refundInvalidEvent). ok false when it wasn't pending.
func (r *Repository) succeedPayment(ctx context.Context, paymentID int64, paidAt *time.Time, refundDue bool) (bool, error) {
	n, err := r.q.SucceedPayment(ctx, db.SucceedPaymentParams{PaymentID: paymentID, PaidAt: paidAt, RefundDue: refundDue})
	if err != nil {
		return false, fmt.Errorf("succeed payment: %w", err)
	}
	return n == 1, nil
}

// markFailedPaymentRefundDue records money that arrived on a failed
// payment (paidAt nil: the event didn't say). ok false when it isn't
// failed.
func (r *Repository) markFailedPaymentRefundDue(ctx context.Context, paymentID int64, paidAt *time.Time) (bool, error) {
	n, err := r.q.MarkFailedPaymentRefundDue(ctx, db.MarkFailedPaymentRefundDueParams{PaymentID: paymentID, PaidAt: paidAt})
	if err != nil {
		return false, fmt.Errorf("mark failed payment refund due: %w", err)
	}
	return n == 1, nil
}

// failPayment records the provider's "declined" or "expired" for a
// pending payment. ok false when it wasn't pending.
func (r *Repository) failPayment(ctx context.Context, paymentID int64) (bool, error) {
	n, err := r.q.FailPayment(ctx, paymentID)
	if err != nil {
		return false, fmt.Errorf("fail payment: %w", err)
	}
	return n == 1, nil
}

// refundPayment records the provider's refund. ok false when the payment
// isn't one that can be refunded (succeeded, or failed with a refund
// owed).
func (r *Repository) refundPayment(ctx context.Context, paymentID int64) (bool, error) {
	n, err := r.q.RefundPayment(ctx, paymentID)
	if err != nil {
		return false, fmt.Errorf("refund payment: %w", err)
	}
	return n == 1, nil
}

// ticketForSale is a held ticket of a hold being converted.
type ticketForSale struct {
	TicketID, SectionID int64
	PriceCents          int64
}

// lockHoldTicketsForSale locks a locked hold's held tickets, sorted by
// ID.
func (r *Repository) lockHoldTicketsForSale(ctx context.Context, holdID int64) ([]ticketForSale, error) {
	rows, err := r.q.LockHoldTicketsForSale(ctx, &holdID)
	if err != nil {
		return nil, fmt.Errorf("lock hold tickets for sale: %w", err)
	}
	tickets := make([]ticketForSale, len(rows))
	for i, row := range rows {
		tickets[i] = ticketForSale{TicketID: row.TicketID, SectionID: row.SectionID, PriceCents: row.HeldPriceCents}
	}
	return tickets, nil
}

// createOrder records the order a successful payment paid for.
func (r *Repository) createOrder(ctx context.Context, userID, paymentID, totalCents int64) (int64, error) {
	id, err := r.q.CreateOrder(ctx, db.CreateOrderParams{UserID: userID, PaymentID: paymentID, TotalCents: totalCents})
	if err != nil {
		return 0, fmt.Errorf("create order: %w", err)
	}
	return id, nil
}

// recordTicketSales writes the hold's held tickets into the order, and
// says how many.
func (r *Repository) recordTicketSales(ctx context.Context, orderID, holdID int64) (int64, error) {
	n, err := r.q.RecordTicketSales(ctx, db.RecordTicketSalesParams{OrderID: orderID, HoldID: &holdID})
	if err != nil {
		return 0, fmt.Errorf("record ticket sales: %w", err)
	}
	return n, nil
}

// sellHoldTickets sells the hold's held tickets to ownerID, codes[i] the
// ticket code of ticketIDs[i], and says how many it sold.
func (r *Repository) sellHoldTickets(ctx context.Context, holdID, ownerID int64, ticketIDs []int64, codes []string) (int64, error) {
	n, err := r.q.SellHoldTickets(ctx, db.SellHoldTicketsParams{
		HoldID: &holdID, OwnerID: &ownerID, TicketIds: ticketIDs, Codes: codes,
	})
	if err != nil {
		return 0, fmt.Errorf("sell hold tickets: %w", err)
	}
	return n, nil
}
