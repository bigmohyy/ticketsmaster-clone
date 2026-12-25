package organizer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

const eventStatusPostponed = "postponed"

var (
	errEventStarted = apperr.Conflict("event_already_started",
		"The event has already started: move it to new times before publishing it.")
	errNothingOnSale = apperr.Conflict("nothing_on_sale",
		"Publishing needs a release with a sale window that hasn't ended and at least one ticket.")
	// errSalesInProgress: an unpublish found fans on their checkout pages
	// (5b review, item 1). Sent with details.payments_in_progress and a
	// Retry-After (salesInProgress).
	errSalesInProgress = apperr.Conflict("sales_in_progress",
		"Fans are paying; pause sales by deleting the windows, then try again.")
)

// salesInProgress turns checkout's refusal into the organizer's answer:
// 409 sales_in_progress, how many payments, and Retry-After when the last
// of them stops counting as in progress (its session's end plus
// PAYMENT_EXPIRY_GRACE). Any other error is returned as it is.
func salesInProgress(err error) error {
	var paying *checkout.PaymentsInProgressError
	if !errors.As(err, &paying) {
		return err
	}
	e := errSalesInProgress.WithDetails(map[string]any{"payments_in_progress": paying.Count})
	e.RetryAfter = paying.RetryAfter
	return e
}

// WithPublishing gives the events service what publish and unpublish need
// besides the event-sales cache (6.8, 5b): the layout cache (a layout is
// public while an event that isn't a draft uses it), the seat cache (an
// unpublish frees held tickets), and PAYMENT_EXPIRY_GRACE (a hold's
// abandoned payment is failed, not waited for, as DELETE /holds does).
// Either cache may be nil (no Redis). It returns e.
func (e *Events) WithPublishing(layouts LayoutCache, seats SectionTicketsCache, paymentGrace time.Duration) *Events {
	e.layouts, e.seats, e.paymentGrace = layouts, seats, paymentGrace
	return e
}

// Publish makes a draft or postponed event visible and on sale (6.8 P2,
// D14): its start still ahead and a release with a window that hasn't
// ended and a ticket, both by Postgres's clock. The event is locked FOR
// UPDATE (a fan's claim reads it FOR KEY SHARE, so it waits and then sees
// the new status), then its layout FOR SHARE (a replacement of the
// layout's seats, FOR UPDATE, waits, then finds a published event and
// refuses; it would refuse anyway, since publishing needs a ticket on the
// layout). A published event → 200, no change; cancelled → 409.
func (e *Events) Publish(ctx context.Context, orgID, userID, eventID int64) (Event, error) {
	var out Event
	var layoutID int64
	changed := false
	err := e.repo.inTx(ctx, func(tx *Repository) error {
		cur, err := tx.lockOrgEvent(ctx, orgID, eventID)
		if err != nil {
			return err
		}
		switch cur.status {
		case eventStatusCancel:
			return errEventCancelled
		case eventStatusPublished:
			out, err = tx.orgEvent(ctx, orgID, eventID)
			return err
		}
		e.hook(e.hooks.afterPublishLock)
		if err := tx.lockLayoutShare(ctx, cur.layoutID); err != nil {
			return err
		}
		check, err := tx.eventPublishable(ctx, eventID)
		if err != nil {
			return err
		}
		if !check.StartsAhead {
			return errEventStarted
		}
		if !check.Sellable {
			return errNothingOnSale
		}
		if err := tx.setEventStatus(ctx, userID, eventID, eventStatusPublished); err != nil {
			return err
		}
		changed, layoutID = true, cur.layoutID
		out, err = tx.orgEvent(ctx, orgID, eventID)
		return err
	})
	if err != nil {
		return Event{}, err
	}
	if changed {
		e.forget(ctx, eventID)
		e.forgetLayout(ctx, layoutID)
	}
	return out, nil
}

// Unpublish takes a published event off sale (6.8 P3/P4, D15 revised):
// with nothing ever sold it becomes a draft again (hidden, fully
// editable); otherwise postponed (shown as postponed, no new holds, sold
// tickets valid; times editable, publish again). In one transaction, under
// the event's FOR UPDATE: every active hold is released in hold ID order
// and its tickets freed (checkout.ReleaseEventHolds, called with this
// transaction: checkout owns the hold, payment and ticket rules). Fans on
// their checkout pages → 409 sales_in_progress and nothing changes: to
// pull a selling event, delete its windows first, then unpublish once the
// pages have closed (Retry-After says when at the latest). A draft or
// postponed event → 200, no change; cancelled → 409.
func (e *Events) Unpublish(ctx context.Context, orgID, userID, eventID int64) (Event, error) {
	var out Event
	var layoutID int64
	var status string
	var released checkout.EventHoldsReleased
	changed := false
	err := e.repo.inTx(ctx, func(tx *Repository) error {
		cur, err := tx.lockOrgEvent(ctx, orgID, eventID)
		if err != nil {
			return err
		}
		switch cur.status {
		case eventStatusCancel:
			return errEventCancelled
		case eventStatusDraft, eventStatusPostponed:
			out, err = tx.orgEvent(ctx, orgID, eventID)
			return err
		}
		e.hook(e.hooks.afterPublishLock)
		if released, err = checkout.ReleaseEventHolds(ctx, tx.conn, eventID, e.paymentGrace); err != nil {
			return salesInProgress(err)
		}
		// Sales are read only now, with every active hold locked: a
		// payment's success (the webhook locks the hold, not the event)
		// that converted a hold while this waited for its lock has
		// committed, and this statement's snapshot sees it. Read before
		// the holds' locks, it could be missed: a draft with a sold ticket.
		sold, err := tx.eventHasSales(ctx, eventID)
		if err != nil {
			return err
		}
		status = eventStatusDraft
		if sold {
			status = eventStatusPostponed
		}
		if err := tx.setEventStatus(ctx, userID, eventID, status); err != nil {
			return err
		}
		changed, layoutID = true, cur.layoutID
		out, err = tx.orgEvent(ctx, orgID, eventID)
		return err
	})
	if err != nil {
		return Event{}, err
	}
	if changed {
		released.LogStoppedPayments(ctx)
		e.forget(ctx, eventID)
		e.forgetSeats(ctx, eventID, released.Sections())
		if status == eventStatusDraft {
			// It may be hidden again (no other event that isn't a draft
			// uses it): its cached copy must not outlive that.
			e.forgetLayout(ctx, layoutID)
		}
	}
	return out, nil
}

// forgetLayout deletes the layout's cached entries (its sections' too),
// tried once; a failure is logged (throttled) and left to the TTL.
func (e *Events) forgetLayout(ctx context.Context, layoutID int64) {
	if e.layouts == nil {
		return
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	sections, err := e.repo.layoutSectionIDs(clearCtx, layoutID)
	if err == nil {
		err = e.layouts.ForgetLayout(clearCtx, layoutID, sections)
	}
	if err != nil {
		e.failures.Warn(ctx, "clearing a layout from the cache after a publish or unpublish failed; it expires on its own",
			"layout_id", layoutID, "error", err)
	}
}

// forgetSeats deletes the freed sections' cached ticket lists, tried once.
func (e *Events) forgetSeats(ctx context.Context, eventID int64, sections []int64) {
	if e.seats == nil || len(sections) == 0 {
		return
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := e.seats.ForgetSectionTickets(clearCtx, eventID, sections); err != nil {
		e.failures.Warn(ctx, "clearing freed sections from the cache after an unpublish failed; they expire on their own",
			"event_id", eventID, "sections", len(sections), "error", err)
	}
}

func (e *Events) hook(fn func()) {
	if fn != nil {
		fn()
	}
}

// eventHasSales, eventPublishable, setEventStatus and layoutSectionIDs are
// the repository's side of publish and unpublish.

func (r *Repository) eventHasSales(ctx context.Context, eventID int64) (bool, error) {
	sold, err := r.q.EventHasSales(ctx, eventID)
	if err != nil {
		return false, fmt.Errorf("check event sales: %w", err)
	}
	return sold, nil
}

func (r *Repository) eventPublishable(ctx context.Context, eventID int64) (db.EventPublishableRow, error) {
	check, err := r.q.EventPublishable(ctx, eventID)
	if err != nil {
		return db.EventPublishableRow{}, fmt.Errorf("check event publishable: %w", err)
	}
	return check, nil
}

func (r *Repository) setEventStatus(ctx context.Context, userID, eventID int64, status string) error {
	if err := r.q.SetEventStatus(ctx, db.SetEventStatusParams{EventStatus: status, UserID: &userID, EventID: eventID}); err != nil {
		return fmt.Errorf("set event status: %w", err)
	}
	return nil
}

func (r *Repository) layoutSectionIDs(ctx context.Context, layoutID int64) ([]int64, error) {
	ids, err := r.q.LayoutSectionIDs(ctx, layoutID)
	if err != nil {
		return nil, fmt.Errorf("list layout sections: %w", err)
	}
	return ids, nil
}
