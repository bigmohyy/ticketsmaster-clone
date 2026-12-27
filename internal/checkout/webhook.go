package checkout

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"time"
	"unicode/utf8"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// The provider's event types (decided 2026-12-14, fakepay's (h)): exactly
// these four. Any other is logged as unknown and answered 2xx (D16).
const (
	EventPaymentSucceeded = "payment.succeeded"
	EventPaymentFailed    = "payment.failed" // declined
	EventPaymentExpired   = "payment.expired"
	EventPaymentRefunded  = "payment.refunded"
)

// maxEventField bounds an event's ID, type and reference (the handler's
// webhookEvent.Validate): ours are short, and a longer one is no event of
// ours.
const maxEventField = 255

// knownEventType says whether t is one of the four event types.
func knownEventType(t string) bool {
	switch t {
	case EventPaymentSucceeded, EventPaymentFailed, EventPaymentExpired, EventPaymentRefunded:
		return true
	}
	return false
}

// errInvalidEvent is what webhookEvent.Validate finds wrong with a signed
// event of a known type (its message becomes ProviderEvent.Malformed).
// It isn't answered 400 any more (follow-up 2 of build step 4, item 5): the
// provider would only send it again, and it can never be valid.
func errInvalidEvent(message string) error {
	return apperr.Invalid("invalid_event", message)
}

// ProviderEvent is a provider's event, its signature already checked (the
// handler's job).
type ProviderEvent struct {
	ID        string // the provider's event ID, the same across its retries
	Type      string
	Reference string // our payment reference (D5)
	// SessionID is the provider's session (cs_…), saved on the payment
	// while it has none (build step 5, decision 1): its refund needs it.
	// Optional: an event without one, or with an unusable one, changes
	// nothing.
	SessionID   string
	AmountCents int64
	Currency    string
	PaidAt      *time.Time // payment.succeeded only
	// Malformed says why a signed event of a known type can never be valid
	// (a missing or over-long ID or reference, a success without paid_at:
	// the handler's webhookEvent.Validate); "" when it is well formed.
	Malformed string
}

// EventResult says what an event did, for the webhook's answer and tests.
type EventResult string

const (
	// EventProcessed: the event changed the payment (and maybe more).
	EventProcessed EventResult = "processed"
	// EventDuplicate: the provider sent this event before; nothing done.
	EventDuplicate EventResult = "duplicate"
	// EventIgnored: recorded or logged, but nothing changed: an unknown
	// type or reference, or an event that doesn't apply to the payment's
	// state (D4's impossible transition).
	EventIgnored EventResult = "ignored"
	// EventParked: a refund that arrived before the payment took any money
	// we know of, stored and kept until the payment's success is applied
	// (follow-up of build step 4, item 2).
	EventParked EventResult = "parked"
)

// Why a success can't become an order, so the money is owed back (D9 and
// the decisions of 2026-12-15). Logged as "reason".
const (
	refundAmountMismatch = "amount_or_currency_mismatch"
	refundHoldEnded      = "hold_ended"
	refundPaidLate       = "paid_after_hold_expiry"
	refundEventCancelled = "event_cancelled"
	refundAlreadyFailed  = "payment_already_failed"
	refundTicketsChanged = "hold_tickets_changed"
	// refundInvalidEvent: a payment.succeeded without paid_at, its
	// reference ours (follow-up 3 of build step 4, item 1): the money moved,
	// but the event can't be trusted to say when.
	refundInvalidEvent = "invalid_event"
)

// maxLoggedField bounds an unknown event's type and ID in its log line
// (follow-up 3, item 4): any length is accepted, never logged whole.
const maxLoggedField = 100

// truncated cuts s to at most n bytes, on a character boundary.
func truncated(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// usableField says whether an event's ID or reference can be stored and
// looked up: present and at most maxEventField bytes.
func usableField(s string) bool { return s != "" && len(s) <= maxEventField }

// missingPaidAt says whether ev is a payment.succeeded without paid_at.
func missingPaidAt(ev ProviderEvent) bool {
	return ev.Type == EventPaymentSucceeded && ev.PaidAt == nil
}

// eventOutcome is what HandleEvent's transaction did, logged and acted on
// after the commit.
type eventOutcome struct {
	result       EventResult
	paymentID    int64
	holdID       int64
	statusBefore string // the payment's status when the event arrived

	orderID      int64 // a conversion
	sold         int
	refundReason string // money owed back
	refundedSold bool   // a refund of a payment that itself became an order
	parkedRefund bool   // the success also applied a refund parked before it
	impossible   bool   // doesn't apply to the payment's state
	malformed    string // ev.Malformed: the event can never be valid (ERROR)
	// A refund parked on the hold's pending payment (follow-up 2, item 1):
	// the payment failed, and the hold ended (endedHold: released or
	// expired) when it was still active.
	failedForRefund bool
	endedHold       string

	// A conversion refused because the hold's tickets don't add up to the
	// payment (refundTicketsChanged), logged at ERROR after the commit.
	ticketCount int
	ticketCents int64

	eventID int64             // the hold's event, for the seat cache
	tickets []ticketInSection // sold or freed tickets, for the seat cache
}

// HandleEvent applies a provider event (the payment webhook, Step 5 design
// D4, D9, D16, build step 4). The event is found by our reference without
// a lock; then, in one transaction, its hold is locked, then the payment
// (hold → payment → tickets, 5.3), the event recorded once (a redelivery
// stops there: EventDuplicate), and everything re-checked under the locks:
//   - payment.succeeded on a pending payment converts it (convert): the
//     payment succeeded with the signed paid_at, an order, its
//     ticket_orders, the tickets sold with their codes, the hold
//     converted. When it can't become an order (the hold ended, or paid
//     after its expiry, the event cancelled, another amount or currency),
//     the payment still succeeds, with refund_due_at set; a hold still
//     active is ended and its tickets freed. On a failed payment, the
//     money is owed back too (refund_due_at; the status stays failed);
//   - payment.failed and payment.expired fail a pending payment (its page
//     kept: it was an attempt); the hold stays active, so the fan can try
//     again while it lasts;
//   - payment.refunded follows the state machine (review of build step
//     4, call 2): it refunds a payment that took money, a succeeded one
//     (when that payment became an order, the order keeps its tickets:
//     decided 2026-12-15, option A, logged) or a failed one we owed money
//     on (refund_due_at set, by a late success). For any other (pending,
//     or failed with nothing owed) it is parked (follow-up, item 2):
//     stored with outcome parked, answered 2xx, and applied in the
//     transaction that applies the payment's success, which then goes on
//     to refunded. On the hold's pending payment it also fails the payment
//     and ends the hold, its tickets freed (follow-up 2, item 1:
//     endForEarlyRefund); on a failed one it is only parked. One that
//     never meets a success stays parked: the payment owes nothing. A
//     refunded payment owes nothing (the refunds job skips it);
//   - an event that doesn't apply to the payment's state is recorded and
//     ignored (logged).
//
// Every stored event says what it did (payment_events.outcome: applied,
// ignored or parked). An unknown type or reference is ignored (2xx,
// logged); the latter is recorded with no payment. A known type that can
// never be valid (ev.Malformed, logged at ERROR: follow-up 2, item 5) is
// recorded as ignored with no payment, except a payment.succeeded without
// paid_at on our payment, applied (linked to it) as a success that can't
// become an order (refundInvalidEvent: a refund owed, follow-up 3, item 1). After the commit the
// touched sections' seat cache is cleared. The event's shape (an ID, a
// type, a reference) was checked by the handler (webhookEvent.Validate).
//
// Each event handled is reported to the Recorder with its result ("error"
// when handling failed, a panic included), and, after the commit, an order
// created or a refund owed.
func (p *Payments) HandleEvent(ctx context.Context, ev ProviderEvent) (result EventResult, err error) {
	defer func() {
		r := string(result)
		// A panic reaches this defer with neither set: it failed too (and
		// "" would be a series of its own).
		if err != nil || r == "" {
			r = webhookError
		}
		p.recorder.WebhookEvent(eventTypeLabel(ev.Type), r)
	}()
	if !knownEventType(ev.Type) {
		slog.WarnContext(ctx, "payment webhook: unknown event type, ignored",
			"provider_event_id", truncated(ev.ID, maxLoggedField), "type", truncated(ev.Type, maxLoggedField))
		return EventIgnored, nil
	}
	if ev.Malformed == "" && missingPaidAt(ev) {
		// fakepay always sends it: a broken body, not a late payment
		// (decided 2026-12-15). Checked here too, for any caller.
		ev.Malformed = "A payment.succeeded event needs paid_at."
	}
	providerID, err := p.repo.paymentProviderID(ctx, p.provider.Name())
	if err != nil {
		return "", err
	}
	// Only a success without paid_at goes on to its payment (the handler
	// lets no other malformed event through with a usable ID and
	// reference); anything else malformed is stored with no payment.
	if ev.Malformed != "" && (!usableField(ev.ID) || !usableField(ev.Reference) || !missingPaidAt(ev)) {
		return p.ignoreMalformed(ctx, providerID, ev)
	}
	ref, ok, err := p.repo.findPaymentByReference(ctx, providerID, ev.Reference)
	if err != nil {
		return "", err
	}
	if !ok && ev.Malformed != "" {
		return p.ignoreMalformed(ctx, providerID, ev)
	}
	if !ok {
		recorded, err := p.repo.recordPaymentEvent(ctx, providerID, ev.ID, 0, ev.Type, outcomeIgnored)
		if err != nil {
			return "", err
		}
		if !recorded {
			return EventDuplicate, nil
		}
		slog.WarnContext(ctx, "payment webhook: no payment has this reference; the event was recorded and ignored",
			"provider_event_id", ev.ID, "type", ev.Type)
		return EventIgnored, nil
	}
	p.hooks.run(p.hooks.webhookAfterLookup)

	var out eventOutcome
	err = inTxRetrying(ctx, p.repo, func(tx *Repository) error {
		out = eventOutcome{paymentID: ref.PaymentID, holdID: ref.HoldID, malformed: ev.Malformed} // a retry starts over
		h, err := tx.lockHoldForWebhook(ctx, ref.HoldID)
		if err != nil {
			return err
		}
		p.hooks.run(p.hooks.webhookBetweenLocks)
		pay, err := tx.lockPayment(ctx, ref.PaymentID)
		if err != nil {
			return err
		}
		out.statusBefore, out.eventID = pay.Status, h.EventID
		// Stored as applied; corrected below when it was ignored or parked.
		recorded, err := tx.recordPaymentEvent(ctx, providerID, ev.ID, pay.ID, ev.Type, outcomeApplied)
		if err != nil {
			return err
		}
		if !recorded {
			out.result = EventDuplicate
			return nil
		}
		out.result = EventProcessed
		// The session's ID, if we didn't have it yet (decision 1): a
		// payment whose page was never stored can still owe a refund.
		if pay.ProviderSessionID == nil && usableField(ev.SessionID) {
			if err := tx.setProviderSession(ctx, pay.ID, ev.SessionID); err != nil {
				return err
			}
		}
		if err := p.applyEvent(ctx, tx, h, pay, ev, &out); err != nil {
			return err
		}
		switch out.result {
		case EventIgnored:
			err = tx.setPaymentEventOutcome(ctx, providerID, ev.ID, outcomeIgnored)
		case EventParked:
			err = tx.setPaymentEventOutcome(ctx, providerID, ev.ID, outcomeParked)
		}
		if err == nil {
			p.hooks.run(p.hooks.webhookBeforeCommit)
			if p.hooks.webhookFailBeforeCommit != nil {
				err = p.hooks.webhookFailBeforeCommit()
			}
		}
		return err
	})
	if err != nil {
		return "", err
	}
	p.logEvent(ctx, ev, out)
	p.recordOutcome(out)
	if len(out.tickets) > 0 {
		p.seats.forget(ctx, out.eventID, out.tickets)
	}
	return out.result, nil
}

// recordOutcome reports a committed event's order or refund owed to the
// Recorder. A success that also applied a refund parked before it owes
// nothing, whatever kept it from becoming an order (logParkedRefundApplied).
func (p *Payments) recordOutcome(out eventOutcome) {
	if out.orderID != 0 {
		p.recorder.OrderCreated(out.sold)
	}
	if out.refundReason != "" && !out.parkedRefund {
		p.recorder.RefundOwed(out.refundReason)
	}
}

// ignoreMalformed handles a signed event of a known type that can never be
// valid, other than a success without paid_at for one of our payments
// (follow-up 2 of build step 4, item 5): answered 2xx, since the provider would only send
// it again, stored as ignored with no payment (the provider's mistake,
// kept for the record) and logged at ERROR. An
// event whose own ID is missing or over-long can't be stored (nothing to
// dedupe it by): logged at ERROR only, without the ID.
func (p *Payments) ignoreMalformed(ctx context.Context, providerID int64, ev ProviderEvent) (EventResult, error) {
	if ev.ID == "" || len(ev.ID) > maxEventField {
		slog.ErrorContext(ctx, "payment webhook: a signed event that can never be valid, and has no usable id; ignored, not recorded",
			"type", ev.Type, "id_length", len(ev.ID), "problem", ev.Malformed)
		return EventIgnored, nil
	}
	recorded, err := p.repo.recordPaymentEvent(ctx, providerID, ev.ID, 0, ev.Type, outcomeIgnored)
	if err != nil {
		return "", err
	}
	if !recorded {
		return EventDuplicate, nil
	}
	slog.ErrorContext(ctx, "payment webhook: a signed event that can never be valid; recorded and ignored",
		"provider_event_id", ev.ID, "type", ev.Type, "problem", ev.Malformed)
	return EventIgnored, nil
}

// applyEvent applies a newly stored event under the hold's and the
// payment's locks, saying in out what it did.
func (p *Payments) applyEvent(ctx context.Context, tx *Repository, h webhookHold, pay lockedPayment, ev ProviderEvent, out *eventOutcome) error {
	switch ev.Type {
	case EventPaymentSucceeded:
		if err := p.applySuccess(ctx, tx, h, pay, ev, out); err != nil || out.impossible {
			return err
		}
		// A refund that arrived first is applied now (follow-up, item 2).
		parked, err := tx.applyParkedRefunds(ctx, pay.ID)
		if err != nil || !parked {
			return err
		}
		out.parkedRefund = true
		return refundTookMoney(ctx, tx, pay.ID, out)
	case EventPaymentFailed, EventPaymentExpired:
		if pay.Status != paymentPending {
			out.result, out.impossible = EventIgnored, true
			return nil
		}
		_, err := tx.failPayment(ctx, pay.ID)
		return err
	default: // EventPaymentRefunded
		switch {
		case pay.Status == paymentRefunded:
			out.result, out.impossible = EventIgnored, true
			return nil
		case pay.Status == paymentSucceeded, pay.Status == paymentFailed && pay.RefundDueAt != nil:
			return refundTookMoney(ctx, tx, pay.ID, out)
		case pay.Status == paymentPending:
			out.result = EventParked
			return p.endForEarlyRefund(ctx, tx, h, pay, out)
		default: // failed with nothing owed: the hold may be a newer payment's
			out.result = EventParked
			return nil
		}
	}
}

// endForEarlyRefund handles a refund parked on the hold's pending payment
// (its live one: one pending per hold), the owner's rule of 2026-12-16
// (follow-up 2 of build step 4, item 1): the provider has already given
// the money back, so the payment can't be paid for any more. It fails
// (its page kept: an attempt), and the hold, when still active, ends now
// (released, or expired when past its expiry) with its tickets freed (the
// seat cache cleared after the commit). A success arriving later finds a
// failed payment and the parked refund: refunded, nothing owed, no order.
func (p *Payments) endForEarlyRefund(ctx context.Context, tx *Repository, h webhookHold, pay lockedPayment, out *eventOutcome) error {
	if ok, err := tx.failPayment(ctx, pay.ID); err != nil || !ok {
		return orBug(err, "payment %d stopped being pending under its lock", pay.ID)
	}
	out.failedForRefund = true
	if h.Status != statusActive {
		return nil
	}
	end := statusReleased
	if h.PastExpiry {
		end = statusExpired
	}
	if err := tx.endHold(ctx, h.ID, end); err != nil {
		return err
	}
	out.endedHold = end
	var err error
	out.tickets, err = tx.freeAllHoldTickets(ctx, h.ID)
	return err
}

// refundTookMoney refunds a payment that took money (succeeded, or failed
// owing it back), and notes whether that payment itself had become an
// order (item 4: another payment's order on the same hold doesn't count).
func refundTookMoney(ctx context.Context, tx *Repository, paymentID int64, out *eventOutcome) error {
	if ok, err := tx.refundPayment(ctx, paymentID); err != nil || !ok {
		return orBug(err, "payment %d couldn't be refunded under its lock", paymentID)
	}
	sold, err := tx.paymentHasOrder(ctx, paymentID)
	out.refundedSold = sold
	return err
}

// applySuccess handles payment.succeeded under the hold's and the
// payment's locks.
func (p *Payments) applySuccess(ctx context.Context, tx *Repository, h webhookHold, pay lockedPayment, ev ProviderEvent, out *eventOutcome) error {
	switch pay.Status {
	case paymentPending:
	case paymentFailed:
		if pay.RefundDueAt != nil {
			// A second success on it, under another event ID (follow-up 2,
			// item 6): the money is owed back once.
			out.result, out.impossible = EventIgnored, true
			return nil
		}
		// Money arrived after we gave up on this payment: owed back. The
		// status stays failed (another payment may be the hold's live
		// one now).
		if _, err := tx.markFailedPaymentRefundDue(ctx, pay.ID, ev.PaidAt); err != nil {
			return err
		}
		out.refundReason = refundAlreadyFailed
		if ev.PaidAt == nil {
			out.refundReason = refundInvalidEvent
		}
		return nil
	default: // succeeded or refunded: a second success, under another event ID
		out.result, out.impossible = EventIgnored, true
		return nil
	}
	reason, err := cannotConvert(ctx, tx, h, pay, ev)
	if err != nil {
		return err
	}
	if reason == "" {
		reason, err = p.convert(ctx, tx, h, pay, *ev.PaidAt, out)
		if err != nil || reason == "" {
			return err
		}
	}
	// It can't become an order: the payment succeeds, the money owed back.
	if ok, err := tx.succeedPayment(ctx, pay.ID, ev.PaidAt, true); err != nil || !ok {
		return orBug(err, "payment %d stopped being pending under its lock", pay.ID)
	}
	out.refundReason = reason
	if h.Status != statusActive {
		return nil
	}
	// A hold still active (cancelled event, another amount, paid after its
	// expiry before the worker ran) ends here: nothing will be sold from
	// it now, and its live payment can't be replaced while it succeeded.
	end := statusReleased
	if h.PastExpiry {
		end = statusExpired
	}
	if err := tx.endHold(ctx, h.ID, end); err != nil {
		return err
	}
	out.tickets, err = tx.freeAllHoldTickets(ctx, h.ID)
	return err
}

// cannotConvert says why a success on a pending payment can't become an
// order, or "" when it can (D9: the hold not freed and paid_at <=
// expires_at; the decisions of 2026-12-15).
func cannotConvert(ctx context.Context, tx *Repository, h webhookHold, pay lockedPayment, ev ProviderEvent) (string, error) {
	switch {
	case ev.PaidAt == nil:
		return refundInvalidEvent, nil
	case ev.AmountCents != pay.AmountCents || ev.Currency != pay.Currency:
		return refundAmountMismatch, nil
	case h.Status != statusActive:
		return refundHoldEnded, nil
	case ev.PaidAt.After(h.ExpiresAt):
		return refundPaidLate, nil
	}
	event, ok, err := tx.eventForHold(ctx, h.EventID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("hold %d: its event %d is gone", h.ID, h.EventID)
	}
	if event.Status == eventCancelled {
		return refundEventCancelled, nil
	}
	return "", nil
}

// convert turns a paid hold into an order (5.0): the hold's held tickets
// locked by ID, the payment succeeded, the order and its ticket_orders,
// the tickets sold to the fan with their codes, the hold converted. It
// returns refundHoldTicketsChanged, writing nothing, when the tickets
// don't add up to the payment (D8 should make that impossible).
func (p *Payments) convert(ctx context.Context, tx *Repository, h webhookHold, pay lockedPayment, paidAt time.Time, out *eventOutcome) (string, error) {
	tickets, err := tx.lockHoldTicketsForSale(ctx, h.ID)
	if err != nil {
		return "", err
	}
	var sum int64
	ids := make([]int64, len(tickets))
	codes := make([]string, len(tickets))
	sold := make([]ticketInSection, len(tickets))
	for i, t := range tickets {
		sum += t.PriceCents
		ids[i], codes[i] = t.TicketID, newTicketCode()
		sold[i] = ticketInSection{TicketID: t.TicketID, SectionID: t.SectionID}
	}
	if len(tickets) == 0 || sum != pay.AmountCents {
		// Logged by logEvent, after the commit.
		out.ticketCount, out.ticketCents = len(tickets), sum
		return refundTicketsChanged, nil
	}
	if ok, err := tx.succeedPayment(ctx, pay.ID, &paidAt, false); err != nil || !ok {
		return "", orBug(err, "payment %d stopped being pending under its lock", pay.ID)
	}
	orderID, err := tx.createOrder(ctx, pay.UserID, pay.ID, pay.AmountCents)
	if err != nil {
		return "", err
	}
	if n, err := tx.recordTicketSales(ctx, orderID, h.ID); err != nil || n != int64(len(tickets)) {
		return "", orBug(err, "order %d: recorded %d ticket sales, want %d", orderID, n, len(tickets))
	}
	if n, err := tx.sellHoldTickets(ctx, h.ID, pay.UserID, ids, codes); err != nil || n != int64(len(tickets)) {
		return "", orBug(err, "order %d: sold %d tickets, want %d", orderID, n, len(tickets))
	}
	if err := tx.endHold(ctx, h.ID, statusConverted); err != nil {
		return "", err
	}
	out.orderID, out.sold, out.tickets = orderID, len(tickets), sold
	return "", nil
}

// orBug returns err, or, when it is nil, a bug error: a write under our
// own locks that didn't change what it must have.
func orBug(err error, format string, args ...any) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("bug: "+format, args...)
}

// logEvent writes what an event did, after its commit: one line per
// event.
func (p *Payments) logEvent(ctx context.Context, ev ProviderEvent, out eventOutcome) {
	attrs := []any{"provider_event_id", ev.ID, "type", ev.Type, "payment_id", out.paymentID, "hold_id", out.holdID}
	if out.malformed != "" {
		attrs = append(attrs, "problem", out.malformed)
	}
	if out.parkedRefund {
		// The success also applied a refund that had arrived before it
		// (follow-up 2, item 2): nothing is owed, whatever kept it from
		// becoming an order; never "a refund is owed".
		p.logParkedRefundApplied(ctx, out, append(attrs, "payment_status_before", out.statusBefore))
		return
	}
	switch {
	case out.result == EventDuplicate:
		slog.InfoContext(ctx, "payment webhook: event received before; nothing done", attrs...)
	case out.result == EventParked && out.failedForRefund:
		// A fan's hold may end here: worth a WARN.
		a := append(attrs, "payment_status", out.statusBefore)
		if out.endedHold != "" {
			a = append(a, "hold_status", out.endedHold, "tickets_freed", len(out.tickets))
		}
		slog.WarnContext(ctx, "payment webhook: a refund arrived before the payment's success; parked, the payment failed and its hold ended (if active), nothing is owed", a...)
	case out.result == EventParked:
		slog.InfoContext(ctx, "payment webhook: a refund arrived before the payment took any money; parked until its success arrives",
			append(attrs, "payment_status", out.statusBefore)...)
	case out.impossible && ev.Type == EventPaymentRefunded && out.statusBefore == paymentRefunded:
		// The refunds job closed it from the provider's own answer first
		// (build step 5, decision 3): this is its webhook, second. Logged
		// at INFO on purpose, for any repeat payment.refunded on a refunded
		// payment: a provider sending a second refund without one being
		// asked for is an anomaly of the provider, out of scope while
		// fakepay is the provider (open-items, Production hardening).
		slog.InfoContext(ctx, "payment webhook: the payment was already refunded; ignored",
			append(attrs, "payment_status", out.statusBefore)...)
	case out.impossible:
		slog.WarnContext(ctx, "payment webhook: the event doesn't apply to the payment's state; ignored",
			append(attrs, "payment_status", out.statusBefore)...)
	case out.orderID != 0:
		slog.InfoContext(ctx, "payment succeeded; order created", append(attrs, "order_id", out.orderID, "tickets", out.sold)...)
	case out.refundReason == refundTicketsChanged:
		slog.ErrorContext(ctx, "payment succeeded but the hold's tickets don't add up to it; not converted, a refund is owed",
			append(attrs, "reason", out.refundReason, "tickets", out.ticketCount, "tickets_cents", out.ticketCents,
				"payment_cents", ev.AmountCents)...)
	case out.refundReason == refundAmountMismatch, out.refundReason == refundInvalidEvent:
		slog.ErrorContext(ctx, "payment succeeded but can't become an order; a refund is owed", append(attrs, "reason", out.refundReason)...)
	case out.refundReason != "":
		slog.WarnContext(ctx, "payment succeeded but can't become an order; a refund is owed", append(attrs, "reason", out.refundReason)...)
	case out.refundedSold:
		slog.WarnContext(ctx, "payment refunded by the provider after its order was created; the order and its tickets are unchanged", attrs...)
	default:
		slog.InfoContext(ctx, "payment webhook: event applied", attrs...)
	}
}

// logParkedRefundApplied writes the one line of a success that applied a
// refund parked before it: the payment is refunded and nothing is owed.
// A wrong amount or tickets that don't add up stay at ERROR, an order
// kept with its tickets (decision 3) at WARN.
func (p *Payments) logParkedRefundApplied(ctx context.Context, out eventOutcome, attrs []any) {
	if out.refundReason != "" {
		attrs = append(attrs, "reason", out.refundReason)
	}
	switch {
	case out.refundedSold:
		slog.WarnContext(ctx, "payment succeeded and its order was created, but the provider had already refunded it (the refund arrived before the success); nothing is owed, the order and its tickets are unchanged",
			append(attrs, "order_id", out.orderID)...)
	case out.refundReason == refundTicketsChanged:
		slog.ErrorContext(ctx, "payment succeeded but the hold's tickets don't add up to it, and the provider had already refunded it (the refund arrived before the success); not converted, nothing is owed",
			append(attrs, "tickets", out.ticketCount, "tickets_cents", out.ticketCents)...)
	case out.refundReason == refundInvalidEvent:
		slog.ErrorContext(ctx, "payment succeeded without paid_at, and the provider had already refunded it (the refund arrived before the success); not converted, nothing is owed", attrs...)
	case out.refundReason == refundAmountMismatch:
		slog.ErrorContext(ctx, "payment succeeded with another amount or currency, and the provider had already refunded it (the refund arrived before the success); not converted, nothing is owed", attrs...)
	default:
		slog.InfoContext(ctx, "payment succeeded but was already refunded by the provider (the refund arrived before the success); not converted, nothing is owed", attrs...)
	}
}

// ticketCodeEncoding writes ticket codes in upper-case base32 without
// padding: letters and digits only, the QR code's alphanumeric mode.
var ticketCodeEncoding = referenceEncoding

// newTicketCode returns a new ticket code (D10): 128 random bits, base32,
// 26 characters. A collision (practically impossible) fails the
// conversion's transaction on barcode's unique index, and the provider's
// retry tries new codes.
func newTicketCode() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand, Go 1.24+)
	return ticketCodeEncoding.EncodeToString(b)
}
