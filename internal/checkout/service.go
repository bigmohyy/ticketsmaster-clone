package checkout

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// Currency is the currency of every price. USD only for now, like the
// catalog's.
const Currency = "USD"

// The errors of the holds endpoints. Their codes are part of the API
// (docs/api-design.md, Step 4 design 4.5).
var (
	errEventNotFound = apperr.NotFound("event_not_found", "Event not found.")
	// errTicketsNotInEvent: some requested tickets don't exist or belong to
	// another event; the details list them.
	errTicketsNotInEvent = apperr.Invalid("tickets_not_in_event", "Some of these tickets are not part of this event.")
	// errNotOnSale: the event is cancelled, or a ticket's release has no
	// sale window open now.
	errNotOnSale           = apperr.Conflict("not_on_sale", "Some of these tickets are not on sale right now.")
	errPresaleCodeRequired = apperr.Forbidden("presale_code_required", "These tickets are in a presale: a presale code is needed.")
	errWrongPresaleCode    = apperr.Forbidden("wrong_presale_code", "The presale code is wrong.")
	errTicketLimitExceeded = apperr.Conflict("ticket_limit_exceeded", "That is more tickets than this event allows per fan.")
	errHoldExists          = apperr.Conflict("hold_exists", "You already hold tickets for this event. Change or release that hold first.")
	errTicketsUnavailable  = apperr.Conflict("tickets_unavailable", "Some of these tickets were just taken.")
	errHoldNotFound        = apperr.NotFound("hold_not_found", "Hold not found.")
	errHoldExpired         = apperr.Gone("hold_expired", "This hold has expired.")
	errHoldReleased        = apperr.Gone("hold_released", "This hold was released.")
	errHoldConverted       = apperr.Gone("hold_converted", "This hold was paid for.")
)

// HoldPolicy holds the settings of holds (config.HoldsConfig).
type HoldPolicy struct {
	// Duration is how long a hold lasts (HOLD_DURATION).
	Duration time.Duration
	// RushDuration is how long a hold created in rush lasts, at most
	// Duration (HOLD_DURATION_RUSH; see rush.go).
	RushDuration time.Duration
	// RushRate is how many distinct fans creating a hold for one event
	// within a minute turn rush on (HOLD_RUSH_RATE).
	RushRate int
	// RushPeriod is the time rule: an event with a window opened less than
	// this ago is in rush (HOLD_RUSH_PERIOD).
	RushPeriod time.Duration
}

// Service runs the holds' business rules.
type Service struct {
	repo   *Repository
	cache  RushCache // nil without Redis: rush's time rule alone
	policy HoldPolicy
	// The cache's failures, each kind logged at most once per 10 s on its
	// own, so one kind failing doesn't hide another (decided 2026-12-08).
	rushReadFailures, rushCountFailures, rushWriteFailures *logging.Throttled
	seats                                                  seatForgetter // clears the touched sections after each commit
	hooks                                                  testHooks     // its functions are unset in production
}

// testHooks are points in UpdateHold and CreateHold where a test can make
// another session change something at an exact moment (decided
// 2026-12-03). Its functions are unset in production, and set only from
// test code (export_test.go).
type testHooks struct {
	// afterHoldRead runs inside PATCH's snapshot, between the hold's read
	// and its tickets' (proves the reads are one snapshot).
	afterHoldRead func()
	// beforeLock runs inside PATCH's transaction, before the hold's lock
	// (proves the checks under the lock).
	beforeLock func()
	// beforeCreate runs inside POST's transaction, before its re-checks
	// (proves them).
	beforeCreate func()
	// beforeExpire runs inside expirePastHold's transaction, before the
	// hold's lock (proves it answers the hold's state as it is then).
	beforeExpire func()
}

// run calls hook when a test set it.
func (testHooks) run(hook func()) {
	if hook != nil {
		hook()
	}
}

// NewService returns a holds service. A hold lasts policy.Duration, or
// policy.RushDuration when its event is in rush (rush.go). cache is the
// cache Redis, or nil (a nil interface, never a nil *cache.Redis) without
// one: rush's time rule then decides alone. seats clears the cached seat
// statuses after each change (seatcache.go), or is nil without Redis.
func NewService(repo *Repository, cache RushCache, seats SeatCache, policy HoldPolicy) (*Service, error) {
	if repo == nil {
		return nil, errors.New("checkout: a repository is required")
	}
	if policy.Duration <= 0 || policy.RushDuration <= 0 || policy.RushDuration > policy.Duration {
		return nil, errors.New("checkout: hold durations must be more than 0, the rush one no longer")
	}
	if policy.RushRate < 1 || policy.RushPeriod <= 0 {
		return nil, errors.New("checkout: the rush rate must be at least 1 and the rush period more than 0")
	}
	return &Service{repo: repo, cache: cache, policy: policy,
		rushReadFailures:  logging.NewThrottled(logging.ThrottleEvery, time.Now),
		rushCountFailures: logging.NewThrottled(logging.ThrottleEvery, time.Now),
		rushWriteFailures: logging.NewThrottled(logging.ThrottleEvery, time.Now),
		seats:             newSeatForgetter(seats),
	}, nil
}

// Hold is a fan's hold as the API shows it.
type Hold struct {
	ID        int64
	EventID   int64
	Status    string
	ExpiresAt time.Time
	Rush      bool         // created in rush, so it lasts the rush length
	Tickets   []HoldTicket // sorted by ticket ID
}

// TotalCents is the sum of the hold's ticket prices, in cents.
func (h Hold) TotalCents() int64 {
	var total int64
	for _, t := range h.Tickets {
		total += t.PriceCents
	}
	return total
}

// HoldTicket is one ticket in a hold, with the price copied when it was
// held.
type HoldTicket struct {
	TicketID    int64
	SectionID   int64
	SectionName string
	Row         string
	Number      string
	ReleaseID   int64
	ReleaseName string
	ReleaseType string
	PriceCents  int64
}

// CreateHoldInput is a fan's request to hold tickets.
type CreateHoldInput struct {
	UserID    int64
	EventID   int64
	TicketIDs []int64 // 1 or more, no duplicates (the handler checks)
	// PresaleCode is needed when only presale windows are open for a
	// ticket's release; ignored when a public window is open. Empty: none.
	PresaleCode string
}

// CreateHold holds the requested tickets for the fan (POST /holds, Step 4
// design 4.5). The checks run in this order, so the cheap ones come first
// and a fan always learns the reason that matters:
//
//  1. the event exists and isn't a draft (404), and isn't cancelled (409
//     not_on_sale); no more tickets than ticket_limit at all (409);
//  2. every ticket exists, belongs to the event and has a seat in its
//     layout (400 tickets_not_in_event, listed);
//  3. the fan's stale hold for the event (active but past its expiry) is
//     expired in its own short transaction; an active one left is 409
//     hold_exists with its hold_id;
//  4. every ticket's release has a window open now (409 not_on_sale); where
//     only presale windows are open, the code must match one (403);
//  5. owned + requested ≤ ticket_limit (409 ticket_limit_exceeded);
//  6. one transaction re-reads the event (1), creates the hold right
//     after (a double submit of the same fan waits on the unique index
//     while the first POST finishes, at most REQUEST_TIMEOUT, then gets
//     409 hold_exists naming it), re-reads the open windows and the code
//     (4) and recounts (5), so the checks before it may only refuse (a
//     change another session committed before these reads is seen; only
//     time passing is judged at the transaction's start, Postgres's now(),
//     like every hold time); then it claims the
//     tickets, each only while still in the release whose windows were
//     checked and with a seat in the event's layout, all or nothing: any
//     ticket taken or moved → 409 tickets_unavailable, listed.
//
// Between 5 and 6, the hold's length is chosen (rush.go): the rush length
// when the event is in rush, fixed then. After 6 commits, the fan counts
// toward the event's rush (distinct fans who created a hold this minute).
//
// After each commit (the stale hold's expiry, the claim), the touched
// sections' cached seat statuses are cleared (4.7). Anti-spinning and the
// presale lockout come in build step 7 (4.11).
func (s *Service) CreateHold(ctx context.Context, in CreateHoldInput) (Hold, error) {
	ids := slices.Sorted(slices.Values(in.TicketIDs))

	event, ok, err := s.repo.eventForHold(ctx, in.EventID)
	if err != nil {
		return Hold{}, err
	}
	if err := checkEventForNewHold(event, ok, len(ids)); err != nil {
		return Hold{}, err
	}

	tickets, err := s.repo.requestedTickets(ctx, ids)
	if err != nil {
		return Hold{}, err
	}
	if bad := ticketsNotIn(ids, tickets, in.EventID); len(bad) > 0 {
		return Hold{}, errTicketsNotInEvent.WithDetails(map[string]any{"invalid_ticket_ids": bad})
	}

	activeID, err := s.expireStaleHold(ctx, in.UserID, in.EventID)
	if err != nil {
		return Hold{}, err
	}
	if activeID != 0 {
		return Hold{}, errHoldExists.WithDetails(map[string]any{"hold_id": activeID})
	}

	if err := s.checkOnSale(ctx, s.repo, tickets, in.PresaleCode); err != nil {
		return Hold{}, err
	}

	counted, err := s.repo.ticketsTowardLimit(ctx, in.UserID, in.EventID)
	if err != nil {
		return Hold{}, err
	}
	if counted+len(ids) > event.TicketLimit {
		return Hold{}, errTicketLimitExceeded
	}

	rush, err := s.inRush(ctx, in.EventID)
	if err != nil {
		return Hold{}, err
	}
	hold, createdAt, err := s.claim(ctx, in, ids, tickets, rush)
	if err != nil {
		return Hold{}, err
	}
	// Only a hold that committed counts toward rush (decided 2026-12-06).
	s.countForRush(ctx, in.EventID, in.UserID, createdAt)
	return hold, nil
}

// checkEventForNewHold checks the event of a new hold for n tickets: it
// exists and isn't a draft (404: a draft is private to its organizer and
// looks missing, as in the catalog), isn't cancelled (409 not_on_sale; a
// postponed event still sells, the catalog shows its seats), and allows n
// tickets at all (409 ticket_limit_exceeded).
func checkEventForNewHold(event eventForHold, ok bool, n int) error {
	switch {
	case !ok || event.Status == "draft":
		return errEventNotFound
	case event.Status == "cancelled":
		return errNotOnSale
	case n > event.TicketLimit:
		return errTicketLimitExceeded
	}
	return nil
}

// ticketsNotIn returns the requested IDs that are missing from found,
// belong to another event, or have a seat outside the event's layout,
// sorted.
func ticketsNotIn(ids []int64, found []requestedTicket, eventID int64) []int64 {
	ok := make(map[int64]bool, len(found))
	for _, t := range found {
		ok[t.ID] = t.EventID == eventID && t.SeatInLayout
	}
	var bad []int64
	for _, id := range ids {
		if !ok[id] {
			bad = append(bad, id)
		}
	}
	return bad
}

// expireStaleHold expires the fan's active hold for the event if it is
// past its expiry (Postgres's clock), in its own short transaction: lock
// the hold, end it, free its tickets in ID order, commit (Step 4 design
// 4.4.6: inside the claim transaction it would break the lock order). It
// returns the ID of an active hold that is still running, else 0.
func (s *Service) expireStaleHold(ctx context.Context, userID, eventID int64) (activeID int64, err error) {
	var freed []ticketInSection
	err = s.inTx(ctx, func(tx *Repository) error {
		activeID, freed = 0, nil // a retry starts over
		h, ok, err := tx.lockActiveHold(ctx, userID, eventID)
		if err != nil || !ok {
			return err
		}
		if !h.PastExpiry {
			activeID = h.ID
			return nil
		}
		if err := tx.endHold(ctx, h.ID, statusExpired); err != nil {
			return err
		}
		freed, err = tx.freeAllHoldTickets(ctx, h.ID)
		return err
	})
	if err == nil {
		s.seats.forget(ctx, eventID, freed)
	}
	return activeID, err
}

// checkOnSale checks that every ticket's release has a sale window open
// now. Where a release's open windows are all presales, the code must
// match one of them; a code sent for a release with a public window open
// is ignored (Step 4 design 4.5, step 5).
//
// repo is what it reads through: the pool before any lock, or the
// transaction, where it is checked again as of the transaction's start.
func (s *Service) checkOnSale(ctx context.Context, repo *Repository, tickets []requestedTicket, code string) error {
	var releaseIDs []int64
	for _, t := range tickets {
		if !slices.Contains(releaseIDs, t.ReleaseID) {
			releaseIDs = append(releaseIDs, t.ReleaseID)
		}
	}
	windows, err := repo.openWindows(ctx, releaseIDs)
	if err != nil {
		return err
	}

	type release struct {
		open, public bool
		codes        []string
	}
	releases := make(map[int64]*release, len(releaseIDs))
	for _, id := range releaseIDs {
		releases[id] = &release{}
	}
	for _, w := range windows {
		r := releases[w.ReleaseID]
		r.open = true
		if w.PresaleCode == nil {
			r.public = true
		} else {
			r.codes = append(r.codes, *w.PresaleCode)
		}
	}

	// Not on sale first: a code can't help there.
	for _, r := range releases {
		if !r.open {
			return errNotOnSale
		}
	}
	for _, r := range releases {
		if r.public {
			continue
		}
		if normalizePresaleCode(code) == "" { // only spaces counts as none
			return errPresaleCodeRequired
		}
		if !presaleCodeMatches(code, r.codes) {
			return errWrongPresaleCode
		}
	}
	return nil
}

// presaleCodeMatches reports whether code is one of codes, ignoring case
// and surrounding spaces (decided 2026-12-03: fans retype codes from
// emails), in constant time: both sides are normalized, then hashed
// (SHA-256), so the comparison takes the same time whatever the lengths,
// and every code is compared, so the time doesn't tell which one matched
// either.
func presaleCodeMatches(code string, codes []string) bool {
	given := sha256.Sum256([]byte(normalizePresaleCode(code)))
	match := 0
	for _, c := range codes {
		want := sha256.Sum256([]byte(normalizePresaleCode(c)))
		match |= subtle.ConstantTimeCompare(given[:], want[:])
	}
	return match == 1
}

// normalizePresaleCode is the form codes are compared in: surrounding
// spaces trimmed, upper case.
func normalizePresaleCode(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}

// claim re-checks the event, the windows and the ticket limit, then
// creates the hold (a rush hold when rush) and claims the tickets (ids,
// sorted by ID; tickets as requestedTickets read them), in one
// transaction: all or nothing. createdAt is the hold's created_at.
func (s *Service) claim(ctx context.Context, in CreateHoldInput, ids []int64, tickets []requestedTicket, rush bool) (hold Hold, createdAt time.Time, err error) {
	userID, eventID := in.UserID, in.EventID
	var changed []ticketInSection
	err = s.inTx(ctx, func(tx *Repository) error {
		changed = nil // a retry starts over
		s.hooks.run(s.hooks.beforeCreate)
		event, ok, err := tx.eventForHold(ctx, eventID)
		if err != nil {
			return err
		}
		if err := checkEventForNewHold(event, ok, len(ids)); err != nil {
			return err
		}
		// The hold right after the event, before the other re-checks: a
		// second POST of the same fan (a double submit) waits here on the
		// unique index until the first finishes (at most REQUEST_TIMEOUT),
		// then gets 409 hold_exists naming that hold, not a refusal
		// counted or checked alongside the first one.
		holdID, expiresAt, created, err := tx.createHold(ctx, userID, eventID, s.holdLength(rush), rush)
		if err != nil {
			return err
		}
		if err := s.checkOnSale(ctx, tx, tickets, in.PresaleCode); err != nil {
			return err
		}
		counted, err := tx.ticketsTowardLimit(ctx, userID, eventID) // the new hold has none yet
		if err != nil {
			return err
		}
		if counted+len(ids) > event.TicketLimit {
			return errTicketLimitExceeded
		}
		claimed, err := tx.claimTickets(ctx, eventID, holdID, tickets)
		if err != nil {
			return err
		}
		if len(claimed) < len(ids) {
			// Roll back: the fan keeps nothing, and learns which were taken.
			// A seat in another fan's hold past its expiry, not yet expired
			// by the worker, is taken too (accepted: see takenElsewhere).
			return errTicketsUnavailable.WithDetails(map[string]any{"unavailable_ticket_ids": notIn(ids, ticketIDs(claimed))})
		}
		tickets, err := tx.holdTickets(ctx, holdID)
		if err != nil {
			return err
		}
		hold = Hold{ID: holdID, EventID: eventID, Status: statusActive, ExpiresAt: expiresAt, Rush: rush, Tickets: tickets}
		createdAt, changed = created, claimed
		return nil
	})
	if errors.Is(err, errActiveHoldExists) {
		// A racing POST from the same fan made a hold first (its
		// transaction committed after our stale-hold check).
		id, ok, lookupErr := s.repo.activeHoldID(ctx, userID, eventID)
		if lookupErr != nil {
			return Hold{}, time.Time{}, lookupErr
		}
		if !ok {
			// That hold ended again meanwhile: rare; the fan retries.
			return Hold{}, time.Time{}, errHoldExists
		}
		return Hold{}, time.Time{}, errHoldExists.WithDetails(map[string]any{"hold_id": id})
	}
	if err != nil {
		return Hold{}, time.Time{}, err
	}
	s.seats.forget(ctx, eventID, changed)
	return hold, createdAt, nil
}

// GetHold returns one of the fan's holds (GET /holds/{hold_id}): 404 when
// it doesn't exist or is another fan's, 410 once it has ended or is past
// its expiry by Postgres's clock (before the worker caught it). A hold of
// an event that went back to draft is still answered 200, deliberately
// (decided 2026-12-03): it is the fan's own; whether such holds are
// released is decided with step 6. POST and PATCH answer 404 for a draft.
func (s *Service) GetHold(ctx context.Context, userID, holdID int64) (Hold, error) {
	var hold Hold
	err := s.repo.inSnapshot(ctx, func(tx *Repository) error {
		h, ok, err := tx.hold(ctx, holdID, userID)
		if err != nil {
			return err
		}
		if !ok {
			return errHoldNotFound
		}
		if err := endedError(h); err != nil {
			return err
		}
		tickets, err := tx.holdTickets(ctx, h.ID)
		if err != nil {
			return err
		}
		hold = Hold{ID: h.ID, EventID: h.EventID, Status: h.Status, ExpiresAt: h.ExpiresAt, Rush: h.Rush, Tickets: tickets}
		return nil
	})
	return hold, err
}

// endedError returns the 410 for a hold that can't be used any more, nil
// for an active hold within its time.
func endedError(h holdState) error {
	switch {
	case h.Status == statusActive && h.PastExpiry, h.Status == statusExpired:
		return errHoldExpired
	case h.Status == statusActive:
		return nil
	case h.Status == statusReleased:
		return errHoldReleased
	case h.Status == statusConverted:
		return errHoldConverted
	default:
		return fmt.Errorf("hold %d has an unknown status %q", h.ID, h.Status)
	}
}

// ReleaseHold ends one of the fan's holds and frees its tickets (DELETE
// /holds/{hold_id}). A hold that has already ended is left as it is and
// answered like a release, so repeating is safe. One past its expiry that
// the worker hasn't reached yet is ended as expired: it did expire.
func (s *Service) ReleaseHold(ctx context.Context, userID, holdID int64) error {
	var (
		eventID int64
		freed   []ticketInSection
	)
	err := s.inTx(ctx, func(tx *Repository) error {
		freed = nil // a retry starts over
		h, ok, err := tx.lockHold(ctx, holdID, userID)
		if err != nil {
			return err
		}
		if !ok {
			return errHoldNotFound
		}
		if h.Status != statusActive {
			return nil
		}
		status := statusReleased
		if h.PastExpiry {
			status = statusExpired
		}
		if err := tx.endHold(ctx, h.ID, status); err != nil {
			return err
		}
		eventID = h.EventID
		freed, err = tx.freeAllHoldTickets(ctx, h.ID)
		return err
	})
	if err != nil {
		return err
	}
	s.seats.forget(ctx, eventID, freed)
	return nil
}

// inTx runs fn in a transaction, and once more if Postgres reports a
// deadlock (40P01). Every hold transaction locks the hold row first, then
// tickets sorted by ID (Step 4 design 4.4.5), so one shouldn't happen; the
// retry covers what that misses, and the warning says it happened.
func (s *Service) inTx(ctx context.Context, fn func(tx *Repository) error) error {
	return inTxRetrying(ctx, s.repo, fn)
}

// inTxRetrying is Service.inTx on repo: the expiry worker's transactions
// take the same locks, so they retry the same way.
func inTxRetrying(ctx context.Context, repo *Repository, fn func(tx *Repository) error) error {
	err := repo.inTx(ctx, fn)
	if isDeadlock(err) {
		slog.WarnContext(ctx, "hold transaction deadlocked; retrying once", "error", err)
		err = repo.inTx(ctx, fn)
	}
	return err
}

// isDeadlock reports whether err is Postgres's deadlock_detected.
func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}
