package checkout

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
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

// errHoldLimit is the anti-spinning limit's answer: 429 hold_limit, with
// Retry-After when one more hold may start (Step 4 design 4.5, step 4).
func errHoldLimit(retryAfter time.Duration) error {
	return apperr.TooManyRequests("hold_limit",
		"You have released or let expire too many holds for this event. Please try again later.", retryAfter)
}

// errPresaleCodeLocked is the presale lockout's answer: 429
// presale_code_locked, with Retry-After when the lockout ends, like
// login_locked.
func errPresaleCodeLocked(retryAfter time.Duration) error {
	return apperr.TooManyRequests("presale_code_locked", "Too many wrong presale codes. Please try again later.", retryAfter)
}

// presaleCodeRuleName prefixes the presale lockout's keys, one per fan,
// event and presale release (decided 2026-12-10, after review):
// ratelimit:presale_code:v1:<user ID>:<event ID>:<release ID>.
const presaleCodeRuleName = "presale_code"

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
	// SpinLimit is the anti-spinning limit: Limit holds for one event that
	// ended unpaid within Per (at least 1s) stop a fan from starting
	// another (HOLD_SPIN_LIMIT).
	SpinLimit ratelimit.Rule
	// PresaleFailures wrong presale codes per fan, event and presale
	// release within PresaleWindow lock that fan out of that release's
	// presale until the window ends (the login lockout's numbers: LOGIN_LOCKOUT_FAILURES,
	// LOGIN_LOCKOUT_DURATION; decided 2026-12-03, 7A).
	PresaleFailures int
	PresaleWindow   time.Duration
	// PaymentExpiryGrace is how long after its session ended a payment in
	// progress still blocks its hold (D15, PAYMENT_EXPIRY_GRACE): until
	// then the provider's word decides; after it, a change to the hold
	// fails the payment (abandoned) and goes on.
	PaymentExpiryGrace time.Duration
}

// Service runs the holds' business rules.
type Service struct {
	repo   *Repository
	cache  RushCache // nil without Redis: rush's time rule alone
	policy HoldPolicy
	// presale counts wrong presale codes, per fan, event and presale
	// release (keys <user>:<event>:<release>), under
	// presaleRule (checkPresaleCode).
	presale     ratelimit.Lockout
	presaleRule ratelimit.LockoutRule
	// presaleResetFailures logs a failed reset at most once per 10 s: during
	// a redis-limits outage every right code's reset fails (decided
	// 2026-12-11, the fourth review).
	presaleResetFailures *logging.Throttled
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
	// beforeLock runs inside PATCH's transaction, before its first lock
	// (the event's; proves the checks under the locks).
	beforeLock func()
	// betweenPatchLocks runs inside PATCH's transaction, after its first
	// lock and before its second (event, then hold: proves the order an
	// unpublish shares).
	betweenPatchLocks func()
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
// presale holds the presale lockout's counts (required): a
// ratelimit.NewMemoryCeiling of its own, so a count at its limit is never
// evicted, or the limits Redis with that table as its fallback.
func NewService(repo *Repository, cache RushCache, seats SeatCache, presale ratelimit.Lockout, policy HoldPolicy) (*Service, error) {
	if repo == nil {
		return nil, errors.New("checkout: a repository is required")
	}
	if presale == nil {
		return nil, errors.New("checkout: the presale lockout's store is required")
	}
	if policy.SpinLimit.Limit < 1 || policy.SpinLimit.Per < time.Second {
		return nil, fmt.Errorf("checkout: the anti-spinning limit needs at least 1 hold per at least 1s, got %s", policy.SpinLimit)
	}
	presaleRule := ratelimit.LockoutRule{Name: presaleCodeRuleName, Failures: policy.PresaleFailures, Window: policy.PresaleWindow}
	if err := presaleRule.Validate(); err != nil {
		return nil, fmt.Errorf("checkout: %w", err)
	}
	if policy.Duration <= 0 || policy.RushDuration <= 0 || policy.RushDuration > policy.Duration {
		return nil, errors.New("checkout: hold durations must be more than 0, the rush one no longer")
	}
	if policy.RushRate < 1 || policy.RushPeriod <= 0 {
		return nil, errors.New("checkout: the rush rate must be at least 1 and the rush period more than 0")
	}
	if policy.PaymentExpiryGrace <= 0 {
		return nil, errors.New("checkout: the payment expiry grace must be more than 0")
	}
	return &Service{repo: repo, cache: cache, policy: policy, presale: presale, presaleRule: presaleRule,
		rushReadFailures:     logging.NewThrottled(logging.ThrottleEvery, time.Now),
		rushCountFailures:    logging.NewThrottled(logging.ThrottleEvery, time.Now),
		rushWriteFailures:    logging.NewThrottled(logging.ThrottleEvery, time.Now),
		presaleResetFailures: logging.NewThrottled(logging.ThrottleEvery, time.Now),
		seats:                newSeatForgetter(seats),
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
//  1. the event exists and isn't a draft (404), and isn't cancelled or
//     postponed (409 not_on_sale); no more tickets than ticket_limit at all
//     (409);
//  2. every ticket exists, belongs to the event and has a seat in its
//     layout (400 tickets_not_in_event, listed);
//  3. the fan's stale hold for the event (active but past its expiry) is
//     expired in its own short transaction; an active one left is 409
//     hold_exists with its hold_id;
//  4. anti-spinning, after 3 so the stale hold just expired is counted:
//     HOLD_SPIN_LIMIT holds for the event ended unpaid within its period →
//     429 hold_limit, Retry-After when one more may start (checkSpinLimit);
//  5. every ticket's release has a window open now (409 not_on_sale); where
//     only presale windows are open, the code must match one, under the
//     presale lockout (429 presale_code_locked, else 403; checkPresaleCode);
//  6. owned + requested ≤ ticket_limit (409 ticket_limit_exceeded); then,
//     for each release with a per_fan_limit, the fan's tickets in it
//     (owned + held) + requested ≤ it (409 release_limit_reached, every
//     release over listed; checkReleaseLimits, 6.2);
//  7. one transaction re-reads the event (1, under FOR KEY SHARE), creates the hold right
//     after (a double submit of the same fan waits on the unique index
//     while the first POST finishes, at most REQUEST_TIMEOUT, then gets
//     409 hold_exists naming it), re-reads the open windows and compares
//     the code again, never counting it (5), and recounts both limits (6), so the
//     checks before it may only refuse (a change another session committed
//     before these reads is seen; only time passing is judged at the
//     transaction's start, Postgres's now(), like every hold time); then it
//     claims the tickets, each only while still in the release whose
//     windows were checked and with a seat in the event's layout, all or
//     nothing: any ticket taken or moved → 409 tickets_unavailable, listed.
//
// Between 6 and 7, the hold's length is chosen (rush.go): the rush length
// when the event is in rush, fixed then. After 7 commits, the fan counts
// toward the event's rush (distinct fans who created a hold this minute).
//
// After each commit (the stale hold's expiry, the claim), the touched
// sections' cached seat statuses are cleared (4.7). The rate limit
// (RATE_LIMIT_HOLDS, shared with PATCH) runs before, in the router.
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

	// After the stale hold's expiry, so it is counted (owner's reminder,
	// 2026-12-03).
	if err := s.checkSpinLimit(ctx, in.UserID, in.EventID); err != nil {
		return Hold{}, err
	}

	if err := s.checkOnSale(ctx, s.repo, tickets, in.PresaleCode, &presaleFan{userID: in.UserID, eventID: in.EventID}); err != nil {
		return Hold{}, err
	}

	counted, err := s.repo.ticketsTowardLimit(ctx, in.UserID, in.EventID)
	if err != nil {
		return Hold{}, err
	}
	if counted+len(ids) > event.TicketLimit {
		return Hold{}, errTicketLimitExceeded
	}
	if err := checkReleaseLimits(ctx, s.repo, in.UserID, in.EventID, releaseGrowth(tickets, nil)); err != nil {
		return Hold{}, err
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
// looks missing, as in the catalog), isn't cancelled or postponed (409
// not_on_sale; a postponed event takes no new holds since 6.8 P3/P4), and
// allows n tickets at all (409 ticket_limit_exceeded).
func checkEventForNewHold(event eventForHold, ok bool, n int) error {
	switch {
	case !ok || event.Status == eventDraft:
		return errEventNotFound
	case event.Status == eventCancelled || event.Status == eventPostponed:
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
// returns the ID of an active hold that is still running, else 0; a hold
// past its expiry whose payment is in progress is still running (D8).
func (s *Service) expireStaleHold(ctx context.Context, userID, eventID int64) (activeID int64, err error) {
	var (
		freed   []ticketInSection
		failed  stoppedPayment // a payment this change failed, logged after the commit
		staleID int64          // the hold it belonged to
	)
	err = s.inTx(ctx, func(tx *Repository) error {
		activeID, freed, failed, staleID = 0, nil, stoppedPayment{}, 0 // a retry starts over
		h, ok, err := tx.lockActiveHold(ctx, userID, eventID)
		if err != nil || !ok {
			return err
		}
		if !h.PastExpiry {
			activeID = h.ID
			return nil
		}
		// A payment in progress keeps even a hold past its expiry: its
		// outcome decides (D8, D9). One that never opened its page, or
		// whose session ended over PAYMENT_EXPIRY_GRACE ago, is failed,
		// and the hold expires.
		staleID = h.ID
		failed, err = refuseWhilePaying(ctx, tx, h.ID, s.policy.PaymentExpiryGrace)
		if errors.Is(err, errPaymentInProgress) {
			activeID = h.ID
			return nil
		} else if err != nil {
			return err
		}
		if err := tx.endHold(ctx, h.ID, statusExpired); err != nil {
			return err
		}
		freed, err = tx.freeAllHoldTickets(ctx, h.ID)
		return err
	})
	if err == nil {
		logStoppedPayment(ctx, failed, staleID, holdExpired)
		s.seats.forget(ctx, eventID, freed)
	}
	return activeID, err
}

// checkSpinLimit refuses a new hold to a fan with HOLD_SPIN_LIMIT holds
// for the event that ended unpaid (expired or released) within its period
// (Step 4 design 4.5, step 4): 429 hold_limit, Retry-After when one more
// may start. Paid holds never count.
func (s *Service) checkSpinLimit(ctx context.Context, userID, eventID int64) error {
	retryIn, limited, err := s.repo.holdSpinRetryIn(ctx, userID, eventID, s.policy.SpinLimit)
	if err != nil {
		return err
	}
	if limited {
		return errHoldLimit(retryIn)
	}
	return nil
}

// presaleFan is whose presale codes the presale lockout counts: one fan,
// for one event; the count is kept per presale release of that event
// (per fan, event and presale release, keys <user>:<event>:<release>).
type presaleFan struct {
	userID, eventID int64
}

// key is the fan's lockout key for one presale release of the event:
// <user>:<event>:<release>.
func (f presaleFan) key(releaseID int64) string {
	return strconv.FormatInt(f.userID, 10) + ":" + strconv.FormatInt(f.eventID, 10) + ":" + strconv.FormatInt(releaseID, 10)
}

// checkOnSale checks that every ticket's release has a sale window open
// now. Where a release's open windows are all presales, the code must
// match one of them; a code sent for a release with a public window open
// is ignored, never counted (Step 4 design 4.5, step 5).
//
// repo is what it reads through: the pool before any lock, or the
// transaction, where it is checked again as of the transaction's start.
// fan is set only for the check before the lock, which alone counts the
// code under the presale lockout (checkPresaleCode); the transaction's
// check passes nil and compares without counting (decided 2026-12-04), or
// one wrong code would count twice.
func (s *Service) checkOnSale(ctx context.Context, repo *Repository, tickets []requestedTicket, code string, fan *presaleFan) error {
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
	// Each release whose open windows are all presales, with their codes,
	// in release ID order.
	var presales []presaleRelease
	for _, id := range slices.Sorted(maps.Keys(releases)) {
		if r := releases[id]; !r.public {
			presales = append(presales, presaleRelease{id: id, codes: r.codes})
		}
	}
	switch {
	case len(presales) == 0:
		return nil
	case fan == nil:
		return compareCodes(code, presales)
	default:
		return s.checkPresaleCode(ctx, *fan, code, presales)
	}
}

// presaleRelease is a release of the request whose open windows are all
// presales, with their codes.
type presaleRelease struct {
	id    int64
	codes []string
}

// unmatchedReleases returns the IDs of the presale releases code matches
// none of the codes of, in order.
func unmatchedReleases(code string, presales []presaleRelease) []int64 {
	var ids []int64
	for _, r := range presales {
		if !presaleCodeMatches(code, r.codes) {
			ids = append(ids, r.id)
		}
	}
	return ids
}

// wrongCodeError is the 403 for a code that some presale releases of the
// request don't accept: wrong_presale_code, and, when it matched the others
// (two presales with different codes), the releases it failed for, in
// details (release_ids). Tickets of another presale are added with PATCH
// and that presale's own code: one request carries one code.
func wrongCodeError(unmatched []int64, presales []presaleRelease) error {
	if len(unmatched) < len(presales) {
		return errWrongPresaleCode.WithDetails(map[string]any{"release_ids": unmatched})
	}
	return errWrongPresaleCode
}

// compareCodes checks code against each presale release's codes
// (presales): none sent (or only spaces) → 403 presale_code_required; a
// release it matches none of → 403 wrong_presale_code (wrongCodeError). It
// counts nothing: the transactions' check.
func compareCodes(code string, presales []presaleRelease) error {
	if normalizePresaleCode(code) == "" {
		return errPresaleCodeRequired
	}
	if unmatched := unmatchedReleases(code, presales); len(unmatched) > 0 {
		return wrongCodeError(unmatched, presales)
	}
	return nil
}

// checkPresaleCode is compareCodes under the presale lockout (Step 4
// design 4.1, decided 2026-12-03, 7A; its scope decided 2026-12-10, after
// review): PresaleFailures wrong codes within PresaleWindow lock a fan out
// of one presale release of one event until the window ends, 429
// presale_code_locked with Retry-After, like login_locked; the wrong code
// that reaches the limit already answers it. Each presale release has a
// count of its own, so a fan who knows one presale's code (shared,
// reusable codes, decided 2026-12-10) can't wipe their guesses at another
// presale's with it.
//
// An attempt is counted on every presale release of the request before
// the comparison, in one atomic step each (Lockout.Attempt), so parallel
// guesses can't all pass a "locked?" check together. Then:
//   - any of them already locked → 429; the others' attempts are given
//     back (Lockout.Refund: nothing was compared);
//   - the code matches every release → each count is reset (Lockout.Reset),
//     like a right password: a fan with a few typos isn't left near the
//     limit, and two right codes at once can't leave them locked; a reset
//     that fails gives the attempt back instead (Lockout.Refund), so the
//     count is never left higher than the request found it;
//   - it matches none → a failure for each, kept (403, or 429 on reaching
//     the limit);
//   - it matches some but not all (two presales with different codes) →
//     403 wrong_presale_code naming the releases it failed for, not
//     counted: the matched releases are reset, the others given back.
//
// A request without a code is not counted: 429 when one of its releases
// is locked (Lockout.Peek), else 403 presale_code_required. A store error
// on a count (Attempt, Peek) fails the request (500), like password_check,
// after giving back the attempts already counted in it; a redis-limits
// outage doesn't, since the store's fallback (LockoutFallback) answers
// those from memory meanwhile, as for login. The exception is Reset:
// LockoutFallback.Reset always tries redis-limits too, even during the
// cool-down, and returns its error, so during an outage every right code's
// reset fails; it is logged (throttled) and the attempt given back
// instead, and the request still succeeds.
//
// Accepted (decided 2026-12-11, the fourth review): a reset and another
// request's refund of the same key can interleave (one request resets
// after the other counted, then the other gives its attempt back), leaving
// the count one lower than the failures it saw. Only a request with the
// release's right code resets it, and each code belongs to one release of
// its event (4.6), so whoever can do this already has the code: it can't
// help a guesser.
func (s *Service) checkPresaleCode(ctx context.Context, fan presaleFan, code string, presales []presaleRelease) error {
	keys := make([]string, len(presales))
	for i, r := range presales {
		keys[i] = fan.key(r.id)
	}
	if normalizePresaleCode(code) == "" {
		var lockedFor time.Duration
		for _, key := range keys {
			seen, err := s.presale.Peek(ctx, s.presaleRule, key)
			if err != nil {
				return fmt.Errorf("presale code lockout: %w", err)
			}
			if seen.Exhausted(s.presaleRule) {
				lockedFor = max(lockedFor, seen.ResetIn)
			}
		}
		if lockedFor > 0 {
			return errPresaleCodeLocked(lockedFor)
		}
		return errPresaleCodeRequired
	}

	// The settling of each count runs apart from the request's
	// cancellation, so a fan who leaves now isn't left with attempts that
	// should have been given back or reset.
	settle := context.WithoutCancel(ctx)
	attempts := make([]ratelimit.Attempt, 0, len(keys))
	for _, key := range keys {
		a, err := s.presale.Attempt(ctx, s.presaleRule, key)
		if err != nil {
			s.refundPresale(settle, fan, presales[:len(attempts)])
			return fmt.Errorf("presale code lockout: %w", err)
		}
		attempts = append(attempts, a)
	}
	var lockedFor time.Duration
	var notLocked []presaleRelease
	for i, a := range attempts {
		if a.Locked(s.presaleRule) {
			lockedFor = max(lockedFor, a.ResetIn)
		} else {
			notLocked = append(notLocked, presales[i])
		}
	}
	if lockedFor > 0 {
		s.refundPresale(settle, fan, notLocked)
		return errPresaleCodeLocked(lockedFor)
	}

	unmatched := unmatchedReleases(code, presales)
	if len(unmatched) == len(presales) { // matches none: a failure for each
		var lockedReleases []int64
		for i, a := range attempts {
			if a.Last(s.presaleRule) {
				lockedFor = max(lockedFor, a.ResetIn)
				lockedReleases = append(lockedReleases, presales[i].id)
			}
		}
		if lockedFor > 0 {
			slog.WarnContext(ctx, "presale code locked after repeated wrong codes",
				"event_id", fan.eventID, "release_ids", lockedReleases, "locked_for", lockedFor.String())
			return errPresaleCodeLocked(lockedFor)
		}
		return errWrongPresaleCode
	}
	// The matched releases are reset; a reset that fails gives the attempt
	// back instead, so a right code never leaves the count higher than it
	// found it. The unmatched ones (a partial match) are given back.
	var refund []presaleRelease
	for _, r := range presales {
		if slices.Contains(unmatched, r.id) {
			refund = append(refund, r)
		} else if err := s.presale.Reset(settle, s.presaleRule, fan.key(r.id)); err != nil {
			s.presaleResetFailures.Warn(ctx, "presale code lockout reset failed; giving the attempt back",
				"event_id", fan.eventID, "release_id", r.id, "error", err)
			refund = append(refund, r)
		}
	}
	s.refundPresale(settle, fan, refund)
	if len(unmatched) > 0 {
		return wrongCodeError(unmatched, presales)
	}
	return nil
}

// refundPresale gives the fan back one attempt on each release (ctx is
// the settling context, apart from the request's cancellation). Each is
// tried even when an earlier one fails; a failure is logged with its event
// and release (the count stays one higher until its window ends: nothing
// else can undo it, and failing the request would not either).
func (s *Service) refundPresale(ctx context.Context, fan presaleFan, releases []presaleRelease) {
	for _, r := range releases {
		if err := s.presale.Refund(ctx, s.presaleRule, fan.key(r.id)); err != nil {
			slog.WarnContext(ctx, "presale code lockout refund failed",
				"event_id", fan.eventID, "release_id", r.id, "error", err)
		}
	}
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
		// The status a claim decides on, read under FOR KEY SHARE (6.8
		// P1): an unpublish committing first is seen; one starting later
		// waits for this transaction.
		event, ok, err := tx.lockEventForHold(ctx, eventID)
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
		// Compared again, never counted again (decided 2026-12-04): the
		// check before already counted this request's code.
		if err := s.checkOnSale(ctx, tx, tickets, in.PresaleCode, nil); err != nil {
			return err
		}
		counted, err := tx.ticketsTowardLimit(ctx, userID, eventID) // the new hold has none yet
		if err != nil {
			return err
		}
		if counted+len(ids) > event.TicketLimit {
			return errTicketLimitExceeded
		}
		// Under the hold's lock (the fan's one active hold for the event,
		// just created): no other request of theirs adds meanwhile.
		if err := checkReleaseLimits(ctx, tx, userID, eventID, releaseGrowth(tickets, nil)); err != nil {
			return err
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
// its expiry by Postgres's clock (before the worker caught it). An
// unpublish ends every active hold of its event (6.8 P3/P4), so a hold of a
// draft or postponed event has ended: 410 like any other. A hold that ended
// is the fan's own and is still shown that way, whatever its event's
// status (decided 2026-12-03); POST and PATCH answer 404 for a draft.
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
		failed  stoppedPayment // a payment this change failed, logged after the commit
		reason  stopReason     // what happened to the hold, for that log
	)
	err := s.inTx(ctx, func(tx *Repository) error {
		freed, failed, reason = nil, stoppedPayment{}, holdReleased // a retry starts over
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
		if failed, err = refuseWhilePaying(ctx, tx, h.ID, s.policy.PaymentExpiryGrace); err != nil {
			return err
		}
		status := statusReleased
		if h.PastExpiry {
			status, reason = statusExpired, holdExpired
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
	logStoppedPayment(ctx, failed, holdID, reason)
	s.seats.forget(ctx, eventID, freed)
	return nil
}

// refuseWhilePaying is 409 payment_in_progress for a hold whose payment is
// in progress: pending with a checkout page (Step 5 design D8, D9, third
// review). PATCH, DELETE and POST /holds' stale-hold path can't change
// what is being paid for, nor end the hold under the payment (also when it
// is past its expiry: the payment's outcome decides). A payment that
// isn't in progress doesn't block the hold: it is failed here, in the
// caller's transaction, and the caller goes on:
//   - a pending payment still without a page (the provider never
//     answered, or POST /payments is still waiting for it); a page
//     arriving later is never stored (SetPaymentCheckoutURL: pending only);
//   - an abandoned one (build step 5, D15): its session ended over grace
//     (PAYMENT_EXPIRY_GRACE) ago, by Postgres's clock, and no word came
//     from the provider. Its page is kept (it was an attempt, D7); a
//     success arriving later finds it failed, and the money is owed back.
//
// The payment's lock is taken under the hold's (the lock order hold →
// payment), so storing the page and failing the payment can't cross. It
// returns the payment it failed (ID 0 if none), for the caller to log
// after its commit (logStoppedPayment): a rolled-back transaction failed
// nothing.
func refuseWhilePaying(ctx context.Context, tx *Repository, holdID int64, grace time.Duration) (stoppedPayment, error) {
	live, ok, err := tx.lockLivePayment(ctx, holdID, grace)
	if err != nil || !ok {
		return stoppedPayment{}, err
	}
	switch {
	case live.Status != paymentPending:
		return stoppedPayment{}, &settledOnActiveHoldError{HoldID: holdID, PaymentID: live.ID, Status: live.Status}
	case live.Abandoned:
		if ok, err := tx.failPayment(ctx, live.ID); err != nil || !ok {
			return stoppedPayment{}, orBug(err, "payment %d stopped being pending under its lock", live.ID)
		}
		return stoppedPayment{ID: live.ID, Abandoned: true}, nil
	case live.CheckoutURL != nil:
		return stoppedPayment{}, errPaymentInProgress
	}
	n, err := tx.failUnstartedPayment(ctx, live.ID)
	if err != nil || !n {
		return stoppedPayment{}, err
	}
	return stoppedPayment{ID: live.ID}, nil
}

// settledOnActiveHoldError is a live payment that isn't pending (succeeded)
// on a hold still active: a broken state, since the webhook ends the hold
// in the transaction that settles the payment. A fan's request still sees
// it as a payment in progress (errors.Is errPaymentInProgress: 409, the
// hold left alone); the expiry worker treats it as a failure (build step 5
// follow-up, item 1), so it is counted, logged at ERROR, and retried after
// the failure wait, never looped on silently.
type settledOnActiveHoldError struct {
	HoldID, PaymentID int64
	Status            string
}

func (e *settledOnActiveHoldError) Error() string {
	return fmt.Sprintf("hold %d is active with a %s payment %d", e.HoldID, e.Status, e.PaymentID)
}

// Unwrap makes it a payment in progress (errors.Is errPaymentInProgress)
// for every caller but the worker (follow-up 2, item 1): PATCH, DELETE
// and the past-expiry paths answer 409 payment_in_progress, the apperr
// that errors.As finds through it. The worker's errors.As check for this
// type comes first.
func (e *settledOnActiveHoldError) Unwrap() error { return errPaymentInProgress }

// stoppedPayment is a payment a change to its hold (or its expiry) failed
// in the hold's transaction, logged after the commit.
type stoppedPayment struct {
	ID int64 // 0: none
	// Abandoned: it had a checkout page, and its session ended over
	// PAYMENT_EXPIRY_GRACE ago without word from the provider (else it
	// never got a page).
	Abandoned bool
}

// logStoppedPayment logs, after the commit, the payment that
// refuseWhilePaying (or the expiry worker) failed; nothing when none. An
// abandoned one is a WARN: the provider's payment.expired should have
// ended it first, so its webhook may be failing.
func logStoppedPayment(ctx context.Context, p stoppedPayment, holdID int64, reason stopReason) {
	switch {
	case p.ID == 0:
	case p.Abandoned:
		slog.WarnContext(ctx, "a payment whose checkout session ended over PAYMENT_EXPIRY_GRACE ago, with no word from the provider, failed: "+reason.describe(),
			"payment_id", p.ID, "hold_id", holdID, "reason", string(reason))
	default:
		slog.InfoContext(ctx, "a payment that never opened its checkout page failed: "+reason.describe(),
			"payment_id", p.ID, "hold_id", holdID, "reason", string(reason))
	}
}

// stopReason ends logStoppedPayment's line: why a payment was failed in
// its hold's transaction. For a payment that never opened its page, what
// happened to the hold (changed, released, expired). For an abandoned one
// (its session ended over PAYMENT_EXPIRY_GRACE ago, no word from the
// provider): expired (the worker, or a request past the hold's expiry),
// changed or released (PATCH, DELETE), "is being paid for again"
// (POST /payments opens a new payment), or abandoned (POST /payments
// opens none: attempts exhausted, a free order; follow-up 2, item 3).
type stopReason string

// describe ends the log line: what happened to the hold, or, for
// paymentAbandoned, that the payment was abandoned.
func (r stopReason) describe() string {
	if r == paymentAbandoned {
		return "abandoned"
	}
	return "its hold " + string(r)
}

const (
	holdChanged  stopReason = "changed"  // PATCH
	holdReleased stopReason = "released" // DELETE
	holdExpired  stopReason = "expired"  // past its expiry: PATCH, POST /payments, POST /holds' stale hold, the worker
	// holdPaidAgain: POST /payments failed an abandoned payment on a hold
	// not past its expiry, and starts a new one (build step 5).
	holdPaidAgain stopReason = "is being paid for again"
	// paymentAbandoned: POST /payments failed an abandoned payment but
	// opens no new one (attempts exhausted, a free order: follow-up 2,
	// item 3); the hold stays as it was.
	paymentAbandoned stopReason = "abandoned"
)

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
