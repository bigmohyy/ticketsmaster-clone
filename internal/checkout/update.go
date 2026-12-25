package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// The errors only PATCH /holds/{hold_id} has (Step 4 design 4.5).
var (
	// errTicketsNotInHold: tickets to remove that the hold doesn't have;
	// the details list them.
	errTicketsNotInHold = apperr.Invalid("tickets_not_in_hold", "Some of the tickets to remove are not in this hold.")
	// errTicketsAlreadyInHold: tickets to add that the hold already has;
	// the details list them.
	errTicketsAlreadyInHold = apperr.Invalid("tickets_already_in_hold", "Some of the tickets to add are already in this hold.")
	// errHoldWouldBeEmpty: the change removes every ticket. Releasing a
	// hold is DELETE.
	errHoldWouldBeEmpty = apperr.Invalid("hold_would_be_empty", "A hold needs at least one ticket. To release it, delete it.")
)

// errPastExpiry: the hold was found past its expiry under its lock. The
// change is rolled back, and the hold is expired in a transaction of its
// own (expirePastHold). Never leaves the service.
var errPastExpiry = errors.New("the hold is past its expiry")

// errNoLongerPastExpiry: expirePastHold found the hold active and within
// its time after all: its expiry was extended meanwhile (a payment
// extends it, step 5). UpdateHold then runs the change once more, from
// the hold's fresh state. Never leaves the service.
var errNoLongerPastExpiry = errors.New("the hold is no longer past its expiry")

// UpdateHoldInput is a fan's change to one of their holds.
type UpdateHoldInput struct {
	UserID int64
	HoldID int64
	// Add and Remove list tickets to add and to remove: at least one
	// ticket in all, none in both, no duplicates (the handler checks).
	Add    []int64
	Remove []int64
	// PresaleCode is checked for the added tickets as in CreateHold.
	PresaleCode string
}

// UpdateHold adds and removes tickets on one of the fan's holds (PATCH
// /holds/{hold_id}), all or nothing, without moving its expiry. The checks
// run in POST's order where they overlap:
//
//  1. the hold: another fan's or missing → 404; ended or past its expiry
//     → 410, before anything about the change (one past its expiry is
//     expired then, in its own committed transaction, which re-checks it
//     under the hold's lock; extended meanwhile → the whole change runs
//     once more, decided 2026-12-05);
//  2. the event: a draft → 404 event_not_found; when adding, cancelled →
//     409 not_on_sale; a change that makes the hold bigger with more added
//     tickets than ticket_limit at all → 409 ticket_limit_exceeded;
//  3. the tickets: added ones in the event and its layout (400
//     tickets_not_in_event), removed ones in the hold (400
//     tickets_not_in_hold), added ones not yet in it (400
//     tickets_already_in_hold), all listed; a hold left empty → 400
//     hold_would_be_empty;
//  4. the sale of the added tickets: the windows open (409 not_on_sale),
//     the presale code under the presale lockout, shared with POST, per
//     fan, event and presale release (429 presale_code_locked, else 403); then added tickets another hold has or that
//     are sold → 409 tickets_unavailable, listed (after the sale checks, so
//     a fan without the presale code learns nothing about presale seats);
//  5. one transaction locks the hold and re-checks it (ended meanwhile →
//     410; past its expiry → 410, expired as in 1), re-reads the event
//     and repeats 2's checks, the early ticket_limit refusal included,
//     then locks the added and removed tickets together, sorted by ID,
//     before changing any;
//  6. under those locks, in 1-4's order: 3's checks against the hold,
//     then, for added tickets, the open windows and the code (4). A change
//     another session committed before these reads is seen; only time
//     passing is judged at the transaction's start (Postgres's now()): a
//     window that closes while the PATCH waits for the hold's lock still
//     counts as open (accepted, decided 2026-12-03, like expires_at);
//  7. ticket_limit, only when the change makes the hold bigger: owned +
//     the hold after the change ≤ ticket_limit as re-read in 5 (409),
//     counted under the hold's lock, so concurrent changes can't pass it
//     together; removing, and swaps that keep the size, never meet it;
//  8. the added tickets are claimed, each only while still in the release
//     whose windows were checked and with a seat in the event's layout
//     (any taken, moved or outside the layout → 409 tickets_unavailable,
//     listed, and the hold is unchanged), then the removed ones freed.
//
// 1-4 lock nothing, and may only refuse: the transaction decides. The
// hold, the event and the tickets are read in one snapshot, as of one
// moment: a release committing between those reads can't make the hold
// look active and its tickets already freed.
//
// The rate limit (RATE_LIMIT_HOLDS, one bucket with POST) runs before, in
// the router. Anti-spinning is POST's alone: a change keeps the same hold.
func (s *Service) UpdateHold(ctx context.Context, in UpdateHoldInput) (Hold, error) {
	hold, err := s.updateHold(ctx, in)
	if errors.Is(err, errNoLongerPastExpiry) {
		// The hold's expiry was extended between finding it past expiry
		// and expiring it: run the change again, once, on its fresh state.
		hold, err = s.updateHold(ctx, in)
		if errors.Is(err, errNoLongerPastExpiry) {
			// Twice in one request: an expiry extended again at the same
			// moment. Not worth looping for.
			return Hold{}, fmt.Errorf("update hold %d: %w, twice", in.HoldID, err)
		}
	}
	return hold, err
}

// updateHold is one run of UpdateHold.
func (s *Service) updateHold(ctx context.Context, in UpdateHoldInput) (Hold, error) {
	add := slices.Sorted(slices.Values(in.Add))
	remove := slices.Sorted(slices.Values(in.Remove))
	touched := slices.Sorted(slices.Values(slices.Concat(add, remove)))
	grows := len(add) > len(remove)

	var (
		h       holdState
		event   eventForHold
		held    []int64 // the hold's tickets
		tickets []requestedTicket
	)
	err := s.repo.inSnapshot(ctx, func(tx *Repository) error {
		var ok bool
		var err error
		h, ok, err = tx.hold(ctx, in.HoldID, in.UserID)
		if err != nil {
			return err
		}
		if !ok {
			return errHoldNotFound
		}
		if endedError(h) != nil {
			return nil // answered below; nothing else to read
		}
		s.hooks.run(s.hooks.afterHoldRead)
		event, ok, err = tx.eventForHold(ctx, h.EventID)
		if err != nil {
			return err
		}
		if !ok { // can't happen: a hold's event is never deleted (foreign key)
			return errEventNotFound
		}
		if held, err = tx.holdTicketIDs(ctx, h.ID); err != nil {
			return err
		}
		tickets, err = tx.requestedTickets(ctx, touched)
		return err
	})
	if err != nil {
		return Hold{}, err
	}
	if err := endedError(h); err != nil {
		if h.Status == statusActive { // past its expiry: expire it now
			return Hold{}, s.expirePastHold(ctx, in.UserID, in.HoldID)
		}
		return Hold{}, err
	}
	if err := checkEventForChange(event, len(add) > 0); err != nil {
		return Hold{}, err
	}
	if grows && len(add) > event.TicketLimit { // can never fit
		return Hold{}, errTicketLimitExceeded
	}

	var added, removed []requestedTicket
	for _, t := range tickets {
		switch {
		case slices.Contains(add, t.ID):
			added = append(added, t)
		case slices.Contains(remove, t.ID):
			removed = append(removed, t)
		}
	}
	if bad := ticketsNotIn(add, added, h.EventID); len(bad) > 0 {
		return Hold{}, errTicketsNotInEvent.WithDetails(map[string]any{"invalid_ticket_ids": bad})
	}
	if err := checkTicketsAgainstHold(add, remove, held); err != nil {
		return Hold{}, err
	}
	if len(add) > 0 {
		if err := s.checkOnSale(ctx, s.repo, added, in.PresaleCode, &presaleFan{userID: in.UserID, eventID: h.EventID}); err != nil {
			return Hold{}, err
		}
		if taken := takenElsewhere(h.ID, added); len(taken) > 0 {
			return Hold{}, errTicketsUnavailable.WithDetails(map[string]any{"unavailable_ticket_ids": taken})
		}
	}

	var (
		hold    Hold
		changed []ticketInSection // claimed and freed, for the seat cache
		failed  stoppedPayment    // a payment this change failed, logged after the commit
	)
	err = s.inTx(ctx, func(tx *Repository) error {
		changed, failed = nil, stoppedPayment{} // a retry starts over
		s.hooks.run(s.hooks.beforeLock)
		// The event first, FOR KEY SHARE, its status read in that statement
		// (6.8 P1), then the hold: the lock order event → hold → payment →
		// tickets that an unpublish (event FOR UPDATE, then each hold)
		// shares, so the two can't deadlock. A hold's event never changes.
		event, ok, err := tx.lockEventForHold(ctx, h.EventID) // the outer h: the snapshot read
		if err != nil {
			return err
		}
		if !ok {
			return errEventNotFound
		}
		s.hooks.run(s.hooks.betweenPatchLocks)
		h, ok, err := tx.lockHold(ctx, in.HoldID, in.UserID)
		if err != nil {
			return err
		}
		if !ok {
			return errHoldNotFound
		}
		if h.Status != statusActive {
			return endedError(h)
		}
		if failed, err = refuseWhilePaying(ctx, tx, h.ID, s.policy.PaymentExpiryGrace); err != nil {
			return err
		}
		if h.PastExpiry { // rolled back: expirePastHold fails the payment and logs it
			return errPastExpiry
		}
		if err := checkEventForChange(event, len(add) > 0); err != nil {
			return err
		}
		if grows && len(add) > event.TicketLimit { // as before the lock, with the limit re-read
			return errTicketLimitExceeded
		}
		if err := tx.lockTickets(ctx, h.EventID, touched); err != nil {
			return err
		}
		held, err := tx.holdTicketIDs(ctx, h.ID)
		if err != nil {
			return err
		}
		if err := checkTicketsAgainstHold(add, remove, held); err != nil {
			return err
		}
		if len(add) > 0 {
			// The windows of the releases the tickets were read with; the
			// claim refuses a ticket moved to another release since.
			// Compared again, never counted again (decided 2026-12-04).
			if err := s.checkOnSale(ctx, tx, added, in.PresaleCode, nil); err != nil {
				return err
			}
		}

		if grows {
			counted, err := tx.ticketsTowardLimit(ctx, in.UserID, h.EventID) // owned + this hold
			if err != nil {
				return err
			}
			if counted+len(add)-len(remove) > event.TicketLimit {
				return errTicketLimitExceeded
			}
		}
		// Every release whose count grows, whatever the hold's size does
		// (6.8 L1): a swap into a limited release is checked too. The
		// removed tickets' releases are the snapshot's: a held ticket
		// never changes release (D11).
		if err := checkReleaseLimits(ctx, tx, in.UserID, h.EventID, releaseGrowth(added, removed)); err != nil {
			return err
		}

		var claimed []ticketInSection
		if len(add) > 0 {
			claimed, err = tx.claimTickets(ctx, h.EventID, h.ID, added)
			if err != nil {
				return err
			}
			if len(claimed) < len(add) {
				return errTicketsUnavailable.WithDetails(map[string]any{"unavailable_ticket_ids": notIn(add, ticketIDs(claimed))})
			}
		}
		freed, err := tx.freeHoldTickets(ctx, h.ID, remove)
		if err != nil {
			return err
		}
		if len(freed) != len(remove) {
			// Can't happen: the removed tickets were checked against the
			// hold under its lock. Roll back rather than answer a change
			// that wasn't made.
			return fmt.Errorf("update hold %d: freed %d of %d removed tickets", h.ID, len(freed), len(remove))
		}

		tickets, err := tx.holdTickets(ctx, h.ID)
		if err != nil {
			return err
		}
		hold = Hold{ID: h.ID, EventID: h.EventID, Status: statusActive, ExpiresAt: h.ExpiresAt, Rush: h.Rush, Tickets: tickets}
		changed = slices.Concat(claimed, freed)
		return nil
	})
	if errors.Is(err, errPastExpiry) {
		return Hold{}, s.expirePastHold(ctx, in.UserID, in.HoldID)
	}
	if err != nil {
		return Hold{}, err
	}
	logStoppedPayment(ctx, failed, hold.ID, holdChanged)
	s.seats.forget(ctx, hold.EventID, changed)
	return hold, nil
}

// checkEventForChange checks the event of a hold being changed: a draft
// looks missing (404), as in POST; a cancelled or postponed event sells
// nothing, so adding is 409 not_on_sale (removing is still allowed).
func checkEventForChange(event eventForHold, adding bool) error {
	if event.Status == eventDraft {
		return errEventNotFound
	}
	if adding && (event.Status == eventCancelled || event.Status == eventPostponed) {
		return errNotOnSale
	}
	return nil
}

// checkTicketsAgainstHold checks a change against the tickets the hold
// has (held, sorted): every removed ticket must be in it (400
// tickets_not_in_hold), and no added one (400 tickets_already_in_hold),
// both listed; and the hold must keep at least one ticket (400
// hold_would_be_empty).
func checkTicketsAgainstHold(add, remove, held []int64) error {
	if missing := notIn(remove, held); len(missing) > 0 {
		return errTicketsNotInHold.WithDetails(map[string]any{"invalid_ticket_ids": missing})
	}
	if already := alsoIn(add, held); len(already) > 0 {
		return errTicketsAlreadyInHold.WithDetails(map[string]any{"invalid_ticket_ids": already})
	}
	if len(held)-len(remove)+len(add) == 0 {
		return errHoldWouldBeEmpty
	}
	return nil
}

// takenElsewhere returns the IDs of the added tickets (sorted) that
// another hold has or that are sold, sorted.
//
// A ticket in another fan's hold that is past its expiry but not yet
// expired by the worker counts as taken: it is still held in the
// database, and the claim (POST's and PATCH's alike) only takes available
// tickets. Accepted (decided 2026-12-05): the seat is refused for at most
// the worker's delay, and the worker, which wakes at the next expiry
// (NextHoldExpiry), closes the gap; freeing another fan's hold here would
// break the lock order (that hold's row first).
func takenElsewhere(holdID int64, added []requestedTicket) []int64 {
	var ids []int64
	for _, t := range added {
		if t.Status == "sold" || (t.Status == "held" && (t.HoldID == nil || *t.HoldID != holdID)) {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

// expirePastHold ends one of the fan's holds that was found past its
// expiry (Postgres's clock) as the worker would, freeing its tickets, and
// commits that; then it answers 410 hold_expired. Its own transaction:
// the hold's lock, then its tickets in ID order (Step 4 design 4.4).
// Everything is re-checked from the hold's state under the lock (decided
// 2026-12-05): gone → 404; ended meanwhile → its 410; no longer past its
// expiry (extended meanwhile: a payment, step 5) → errNoLongerPastExpiry,
// and UpdateHold runs the change once more.
func (s *Service) expirePastHold(ctx context.Context, userID, holdID int64) error {
	var (
		eventID int64
		freed   []ticketInSection
		failed  stoppedPayment // a payment this change failed, logged after the commit
	)
	err := s.inTx(ctx, func(tx *Repository) error {
		freed, failed = nil, stoppedPayment{} // a retry starts over
		s.hooks.run(s.hooks.beforeExpire)
		h, ok, err := tx.lockHold(ctx, holdID, userID)
		if err != nil {
			return err
		}
		if !ok {
			return errHoldNotFound
		}
		if h.Status != statusActive {
			return endedError(h) // ended meanwhile: say how
		}
		if failed, err = refuseWhilePaying(ctx, tx, h.ID, s.policy.PaymentExpiryGrace); err != nil {
			return err // the provider decides a paying hold's end (Step 5 design D8, D9)
		}
		if !h.PastExpiry {
			return errNoLongerPastExpiry
		}
		if err := tx.endHold(ctx, holdID, statusExpired); err != nil {
			return err
		}
		eventID = h.EventID
		freed, err = tx.freeAllHoldTickets(ctx, holdID)
		return err
	})
	if err != nil {
		return err
	}
	logStoppedPayment(ctx, failed, holdID, holdExpired)
	s.seats.forget(ctx, eventID, freed)
	return errHoldExpired
}

// notIn returns the IDs of ids (sorted) that are not in set, sorted.
func notIn(ids, set []int64) []int64 {
	return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return slices.Contains(set, id) })
}

// alsoIn returns the IDs of ids (sorted) that are in set, sorted.
func alsoIn(ids, set []int64) []int64 {
	return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return !slices.Contains(set, id) })
}
