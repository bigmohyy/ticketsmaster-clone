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
// /holds/{hold_id}), all or nothing, without moving its expiry:
//
//  1. the hold: another fan's or missing → 404; ended or past its expiry
//     → 410, before anything about the change (one past its expiry is
//     expired then, in its own committed transaction);
//  2. the event is a draft → 404 event_not_found, as in POST; more added
//     tickets than ticket_limit at all → 409 ticket_limit_exceeded;
//  3. the tickets: added ones in the event and its layout (400
//     tickets_not_in_event), removed ones in the hold (400
//     tickets_not_in_hold), added ones not yet in it (400
//     tickets_already_in_hold), all listed;
//  4. only then the sale of the added tickets: the event not cancelled
//     and the windows open (409 not_on_sale), the presale code (403);
//     then added tickets already held by another hold or sold → 409
//     tickets_unavailable, listed, before locking anything (after the sale
//     checks, so a fan without the presale code learns nothing about
//     presale seats);
//
//     1-4 lock nothing. The hold, the event and the tickets are read in
//     one snapshot, as of one moment: a release committing between those
//     reads can't make the hold look active and its tickets already freed;
//  5. one transaction locks the hold and re-checks it (ended meanwhile →
//     410; past its expiry → 410, expired as in 1), then locks the added
//     and removed tickets together, sorted by ID, before changing any;
//  6. under those locks, 3's ticket checks again, and a hold left empty
//     → 400 hold_would_be_empty;
//  7. ticket_limit, only when the change makes the hold bigger: owned +
//     the hold after the change ≤ ticket_limit (409), counted under the
//     hold's lock, so concurrent changes can't pass it together; removing
//     and one-for-one swaps always pass;
//  8. the added tickets are claimed (any taken → 409 tickets_unavailable,
//     listed, and the hold is unchanged), then the removed ones freed.
//
// The presale lockout and the rate limit come in build step 7.
func (s *Service) UpdateHold(ctx context.Context, in UpdateHoldInput) (Hold, error) {
	add := slices.Sorted(slices.Values(in.Add))
	remove := slices.Sorted(slices.Values(in.Remove))
	touched := slices.Sorted(slices.Values(slices.Concat(add, remove)))

	var (
		h       holdState
		event   eventForHold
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
		event, ok, err = tx.eventForHold(ctx, h.EventID)
		if err != nil {
			return err
		}
		if !ok { // can't happen: a hold's event is never deleted (foreign key)
			return errEventNotFound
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
	if event.Status == "draft" {
		return Hold{}, errEventNotFound
	}
	if len(add) > event.TicketLimit { // can never fit: refused before any lock
		return Hold{}, errTicketLimitExceeded
	}

	var added []requestedTicket
	for _, t := range tickets {
		if slices.Contains(add, t.ID) {
			added = append(added, t)
		}
	}
	if bad := ticketsNotIn(add, added, h.EventID); len(bad) > 0 {
		return Hold{}, errTicketsNotInEvent.WithDetails(map[string]any{"invalid_ticket_ids": bad})
	}
	if err := checkTicketsAgainstHold(add, remove, inHold(h.ID, tickets)); err != nil {
		return Hold{}, err
	}
	if len(add) > 0 {
		if event.Status == "cancelled" {
			return Hold{}, errNotOnSale
		}
		if err := s.checkOnSale(ctx, added, in.PresaleCode); err != nil {
			return Hold{}, err
		}
		if taken := takenElsewhere(h.ID, added); len(taken) > 0 {
			return Hold{}, errTicketsUnavailable.WithDetails(map[string]any{"unavailable_ticket_ids": taken})
		}
	}

	var hold Hold
	err = s.inTx(ctx, func(tx *Repository) error {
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
		if h.PastExpiry {
			return errPastExpiry
		}
		if err := tx.lockTickets(ctx, h.EventID, touched); err != nil {
			return err
		}

		current, err := tx.holdTickets(ctx, h.ID)
		if err != nil {
			return err
		}
		held := make([]int64, len(current))
		for i, t := range current {
			held[i] = t.TicketID
		}
		if err := checkTicketsAgainstHold(add, remove, held); err != nil {
			return err
		}
		if len(held)-len(remove)+len(add) == 0 {
			return errHoldWouldBeEmpty
		}

		if grow := len(add) - len(remove); grow > 0 {
			counted, err := tx.ticketsTowardLimit(ctx, in.UserID, h.EventID) // owned + this hold
			if err != nil {
				return err
			}
			if counted+grow > event.TicketLimit {
				return errTicketLimitExceeded
			}
		}

		if len(add) > 0 {
			claimed, err := tx.claimTickets(ctx, h.EventID, h.ID, add)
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
		hold = Hold{ID: h.ID, EventID: h.EventID, Status: statusActive, ExpiresAt: h.ExpiresAt, Tickets: tickets}
		return nil
	})
	if errors.Is(err, errPastExpiry) {
		return Hold{}, s.expirePastHold(ctx, in.UserID, in.HoldID)
	}
	if err != nil {
		return Hold{}, err
	}
	return hold, nil
}

// checkTicketsAgainstHold checks a change against the tickets the hold
// has (held, sorted): every removed ticket must be in it (400
// tickets_not_in_hold), and no added one (400 tickets_already_in_hold),
// both listed.
func checkTicketsAgainstHold(add, remove, held []int64) error {
	if missing := notIn(remove, held); len(missing) > 0 {
		return errTicketsNotInHold.WithDetails(map[string]any{"invalid_ticket_ids": missing})
	}
	if already := alsoIn(add, held); len(already) > 0 {
		return errTicketsAlreadyInHold.WithDetails(map[string]any{"invalid_ticket_ids": already})
	}
	return nil
}

// takenElsewhere returns the IDs of the added tickets (sorted) that
// another hold has or that are sold, sorted.
func takenElsewhere(holdID int64, added []requestedTicket) []int64 {
	var ids []int64
	for _, t := range added {
		if t.Status == "sold" || (t.Status == "held" && (t.HoldID == nil || *t.HoldID != holdID)) {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

// inHold returns the IDs of the tickets that holdID has, sorted (tickets
// is sorted by ID).
func inHold(holdID int64, tickets []requestedTicket) []int64 {
	var ids []int64
	for _, t := range tickets {
		if t.Status == "held" && t.HoldID != nil && *t.HoldID == holdID {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

// expirePastHold ends one of the fan's holds that was found past its
// expiry (Postgres's clock) as the worker would, freeing its tickets, and
// commits that; then it answers 410 hold_expired. Its own transaction:
// the hold's lock, then its tickets in ID order (Step 4 design 4.4).
func (s *Service) expirePastHold(ctx context.Context, userID, holdID int64) error {
	err := s.inTx(ctx, func(tx *Repository) error {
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
		// expires_at never moves and now() only goes forward, so it is
		// still past its expiry.
		if err := tx.endHold(ctx, h.ID, statusExpired); err != nil {
			return err
		}
		_, err = tx.freeAllHoldTickets(ctx, h.ID)
		return err
	})
	if err != nil {
		return err
	}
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
