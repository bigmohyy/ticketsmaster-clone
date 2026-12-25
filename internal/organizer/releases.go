package organizer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// The releases endpoints' limits (docs/api-design.md 6.7).
const (
	maxReleaseNameLen  = 100
	minPriceCents      = 1          // R1: no free tickets until free orders exist
	maxPriceCents      = 10_000_000 // R1: $100,000
	maxEventReleases   = 100        // keeps the unpaged list small
	maxAssignmentSeats = 20_000     // R3
	// maxAssignmentSections bounds section_ids before the database counts
	// their seats (R3 still caps the seats).
	maxAssignmentSections = 1_000
	// maxConflictDetails is how many ticket IDs a 409 lists (R4).
	maxConflictDetails = 100
	// assignmentAttempts is how many times an assignment runs when
	// another one creates its seats' tickets meanwhile, or Postgres picks
	// it as a deadlock's victim.
	assignmentAttempts = 2
	releaseCurrency    = "USD"
	releaseTypeVIP     = "vip"
	releaseTypeStd     = "standard"
)

// releaseTypes are the release types (the releases table's CHECK).
var releaseTypes = []string{releaseTypeStd, releaseTypeVIP}

// The releases endpoints' answers (6.7).
var (
	errReleaseNotFound  = apperr.NotFound("release_not_found", "No release of your organization has that ID.")
	errReleaseNameTaken = apperr.Conflict("release_name_taken", "This event already has a release with that name.")
	errTooManyReleases  = apperr.Conflict("too_many_releases",
		fmt.Sprintf("An event can have at most %d releases.", maxEventReleases))
	errReleaseTypeLocked = apperr.Conflict("release_type_locked",
		"Tickets of this release are held or sold, so its type can't change.")
	errReleaseHasSales = apperr.Conflict("release_has_sales",
		"Tickets of this release are held or sold, so it can't be deleted.")
	errSeatNotFound       = apperr.NotFound("seat_not_found", "One or more of those seats aren't in the event's layout.")
	errSectionNotFound    = apperr.NotFound("section_not_found", "One or more of those sections aren't in the event's layout.")
	errAssignmentConflict = apperr.Conflict("assignment_conflict",
		"Another change to these seats happened at the same time; try again.")
	// errSeatsTakenMeanwhile is an assignment that found a seat's ticket
	// created by another one after it looked: the transaction runs again.
	errSeatsTakenMeanwhile = errors.New("seats got tickets meanwhile")
)

// errTicketsHeldOrSold refuses an assignment or a delete that touches held
// or sold tickets (D11, D12), listing the first maxConflictDetails of them
// and how many there are (R4).
func errTicketsHeldOrSold(ids []int64) error {
	shown := ids[:min(len(ids), maxConflictDetails)]
	return apperr.Conflict("tickets_held_or_sold",
		"Some of these tickets are held by fans or sold, so they can't change.").
		WithDetails(map[string]any{"ticket_ids": shown, "count": len(ids)})
}

// errReleaseLimitsAboveTicketLimit refuses an event PATCH lowering
// ticket_limit below some releases' per_fan_limit (6.8 F2), listing them
// (an event has at most maxEventReleases).
func errReleaseLimitsAboveTicketLimit(ids []int64) error {
	return apperr.Conflict("release_limits_above_ticket_limit",
		"Some releases allow a fan more tickets than this: lower their per_fan_limit first.").
		WithDetails(map[string]any{"release_ids": ids})
}

// Release is a release in the organizer's shape (R9).
type Release struct {
	ID         int64  `json:"release_id"`
	EventID    int64  `json:"event_id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	PriceCents int64  `json:"price_cents"`
	Currency   string `json:"currency"`
	// PerFanLimit is the release's own per-fan limit (6.2): null when it
	// has none (only the event's ticket_limit applies).
	PerFanLimit *int            `json:"per_fan_limit"`
	Tickets     ReleaseTickets  `json:"tickets"`
	Windows     []ReleaseWindow `json:"windows"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// ReleaseTickets counts a release's tickets by status.
type ReleaseTickets struct {
	Available int64 `json:"available"`
	Held      int64 `json:"held"`
	Sold      int64 `json:"sold"`
}

// ReleaseWindow is one of a release's sale windows. PresaleCode is shown
// to owners and managers only (R9): a viewer sees Presale and a null code.
type ReleaseWindow struct {
	ID          int64     `json:"window_id"`
	StartsAt    time.Time `json:"starts_at"`
	EndsAt      time.Time `json:"ends_at"`
	Presale     bool      `json:"presale"`
	PresaleCode *string   `json:"presale_code"`
}

// ReleaseInput is a new release.
type ReleaseInput struct {
	Name        string
	Type        *string // nil is standard; "" is refused
	PriceCents  int64
	PerFanLimit *int // nil: none (6.2)
}

// ReleasePatch is a change to a release; nil stays as it is.
type ReleasePatch struct {
	Name        *string
	Type        *string
	PriceCents  *int64
	PerFanLimit *PerFanLimitChange
}

// PerFanLimitChange is a PATCH naming per_fan_limit (F1): To sets it, nil
// To clears it. A PATCH that doesn't name it has no PerFanLimitChange, so
// "changed" and the new value are one thing and can't disagree.
type PerFanLimitChange struct {
	To *int
}

// Assignment is the seats to put in a release (D11): seat IDs and/or
// whole sections, each without repeats.
type Assignment struct {
	SeatIDs    []int64
	SectionIDs []int64
}

// AssignmentResult counts what an assignment did (R5).
type AssignmentResult struct {
	Created   int `json:"created"`
	Moved     int `json:"moved"`
	Unchanged int `json:"unchanged"`
}

// SectionTicketsCache deletes an event's cached ticket lists of sections
// after a change commits (catalog.SectionTicketsForgetter, wired in main);
// nil without Redis.
type SectionTicketsCache interface {
	ForgetSectionTickets(ctx context.Context, eventID int64, sectionIDs []int64) error
}

// Releases is the releases' and seat assignment's rules (6.7, D11, D12):
// every write locks the event, then (assignment) the layout, then the
// release, then tickets by ticket ID.
type Releases struct {
	repo     *Repository
	sales    EventSalesCache
	seats    SectionTicketsCache
	failures *logging.Throttled
	hooks    releaseHooks // unset in production
}

// releaseHooks are points where a test makes another session act at an
// exact moment (export_test.go).
type releaseHooks struct {
	// afterCreateLock runs inside Create's transaction once the event is
	// locked, before the releases are counted.
	afterCreateLock func()
	// afterReleaseLock runs inside a write's transaction once the release
	// is locked, before any ticket is.
	afterReleaseLock func()
	// afterTicketLock runs inside Assign's, Delete's and a type change's
	// transaction once the tickets are locked, before any is inserted,
	// moved, deleted or checked.
	afterTicketLock func()
	// afterWindowEventLock runs inside AddWindow's and DeleteWindow's
	// transaction once the event is locked, before the release is.
	afterWindowEventLock func()
	// afterWindowLock runs inside AddWindow's and DeleteWindow's
	// transaction once the release is locked, before the count and the
	// insert (the delete).
	afterWindowLock func()
	// afterInsert runs inside Assign's transaction once the missing
	// tickets are inserted, before the commit.
	afterInsert func()
	// onRetry runs when Assign's transaction failed with err and runs
	// again (or gives up).
	onRetry func(err error)
}

// NewReleases returns the releases service. Either cache may be nil (no
// Redis).
func NewReleases(repo *Repository, sales EventSalesCache, seats SectionTicketsCache) *Releases {
	return &Releases{repo: repo, sales: sales, seats: seats,
		failures: logging.NewThrottled(logging.ThrottleEvery, time.Now)}
}

// canSeePresaleCodes says whether a member with role sees presale codes
// (R9): owners and managers do, viewers and anything else don't.
func canSeePresaleCodes(role string) bool {
	return role == auth.RoleOwner || role == auth.RoleManager
}

// List returns the event's releases, oldest first; role (the member's)
// decides whether presale codes are shown (R9).
func (s *Releases) List(ctx context.Context, orgID, eventID int64, role string) ([]Release, error) {
	ok, err := s.repo.orgEventExists(ctx, orgID, eventID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errEventNotFound
	}
	return s.repo.orgReleases(ctx, orgID, &eventID, nil, canSeePresaleCodes(role))
}

// Get returns one of the organization's releases.
func (s *Releases) Get(ctx context.Context, orgID, releaseID int64, role string) (Release, error) {
	return s.repo.orgRelease(ctx, orgID, releaseID, canSeePresaleCodes(role))
}

// Create adds a release to one of the organization's events that isn't
// cancelled (R2).
func (s *Releases) Create(ctx context.Context, orgID, userID, eventID int64, in ReleaseInput, role string) (Release, error) {
	releaseType := releaseTypeStd
	if in.Type != nil {
		releaseType = *in.Type
	}
	bad := problems{}
	checkReleaseName(bad, in.Name)
	checkReleaseType(bad, releaseType)
	checkPrice(bad, in.PriceCents)
	if in.PerFanLimit != nil {
		checkPerFanLimit(bad, *in.PerFanLimit)
	}
	if len(bad) > 0 {
		return Release{}, apperr.InvalidFields(bad)
	}
	fields := releaseFields{name: in.Name, releaseType: releaseType, priceCents: in.PriceCents}
	if in.PerFanLimit != nil {
		fields.perFanLimit = *in.PerFanLimit
	}
	var created Release
	var status string
	err := s.repo.inTx(ctx, func(tx *Repository) error {
		// FOR NO KEY UPDATE, not SHARE: two creates run one after the
		// other, so the count below is exact (the 100 cap).
		ev, err := tx.lockOrgEventForReleaseCreate(ctx, orgID, eventID)
		if err != nil {
			return err
		}
		status = ev.status
		s.hook(s.hooks.afterCreateLock)
		if ev.status == eventStatusCancel {
			return errEventCancelled
		}
		n, err := tx.countEventReleases(ctx, eventID)
		if err != nil {
			return err
		}
		if n >= maxEventReleases {
			return errTooManyReleases
		}
		// L2, under the event's lock: an event PATCH lowering ticket_limit
		// (FOR UPDATE) waits, then sees this release (F2).
		if err := checkLimitFitsEvent(fields.perFanLimit, ev.ticketLimit); err != nil {
			return err
		}
		id, err := tx.insertRelease(ctx, eventID, userID, fields)
		if err != nil {
			return err
		}
		created, err = tx.orgRelease(ctx, orgID, id, canSeePresaleCodes(role)) // in the transaction, as events do
		return err
	})
	if err != nil {
		return Release{}, err
	}
	s.afterChange(ctx, status, eventID, nil)
	return created, nil
}

// Update changes a release's name, type, price or per-fan limit (D12,
// 6.2): the price at any time (holds and sales keep the price they
// copied), the type only while no ticket of it is held or sold, the
// per-fan limit at any time up to the event's ticket_limit, read under the
// event's lock (L2), or cleared with null (F1; lowering it keeps the holds
// already over it). A value equal to the current one is no change; a PATCH
// that changes nothing writes nothing and clears no cache.
func (s *Releases) Update(ctx context.Context, orgID, userID, releaseID int64, p ReleasePatch, role string) (Release, error) {
	bad := problems{}
	if p.Name != nil {
		checkReleaseName(bad, *p.Name)
	}
	if p.Type != nil {
		checkReleaseType(bad, *p.Type)
	}
	if p.PriceCents != nil {
		checkPrice(bad, *p.PriceCents)
	}
	if p.PerFanLimit != nil && p.PerFanLimit.To != nil {
		checkPerFanLimit(bad, *p.PerFanLimit.To)
	}
	if len(bad) > 0 {
		return Release{}, apperr.InvalidFields(bad)
	}
	eventID, err := s.repo.orgReleaseEvent(ctx, orgID, releaseID)
	if err != nil {
		return Release{}, err
	}
	var updated Release
	var status string
	changed := false
	err = s.repo.inTx(ctx, func(tx *Repository) error {
		ev, err := tx.lockOrgEventShare(ctx, orgID, eventID, errReleaseNotFound)
		if err != nil {
			return err
		}
		status = ev.status
		if ev.status == eventStatusCancel {
			return errEventCancelled
		}
		cur, err := tx.lockReleaseUpdate(ctx, eventID, releaseID)
		if err != nil {
			return err
		}
		s.hook(s.hooks.afterReleaseLock)
		next := cur
		if p.Name != nil {
			next.name = *p.Name
		}
		if p.Type != nil {
			next.releaseType = *p.Type
		}
		if p.PriceCents != nil {
			next.priceCents = *p.PriceCents
		}
		if p.PerFanLimit != nil {
			next.perFanLimit = 0 // null clears it (F1)
			if p.PerFanLimit.To != nil {
				next.perFanLimit = *p.PerFanLimit.To
			}
		}
		// L2 under the event's FOR SHARE (an event PATCH, FOR UPDATE, waits
		// for this one, then sees the new limit). Lowering a limit keeps
		// the holds already over it.
		if next.perFanLimit != cur.perFanLimit {
			if err := checkLimitFitsEvent(next.perFanLimit, ev.ticketLimit); err != nil {
				return err
			}
		}
		if next.releaseType != cur.releaseType {
			// D12: the type is locked while any ticket is held or sold.
			// Every ticket of the release is locked by ticket ID (the
			// order holds use, as Delete does) before the check, so a
			// claim in progress (available → held) or a sale (held →
			// sold) is waited for and seen; a claim that comes later
			// waits for this commit and holds under the new type.
			tickets, err := tx.lockReleaseTickets(ctx, releaseID)
			if err != nil {
				return err
			}
			s.hook(s.hooks.afterTicketLock)
			for _, t := range tickets {
				if t.status != ticketAvailable {
					return errReleaseTypeLocked
				}
			}
		}
		if changed = next != cur; changed {
			if err := tx.updateRelease(ctx, userID, releaseID, next); err != nil {
				return err
			}
		}
		updated, err = tx.orgRelease(ctx, orgID, releaseID, canSeePresaleCodes(role))
		return err
	})
	if err != nil {
		return Release{}, err
	}
	if changed {
		s.afterChange(ctx, status, eventID, nil)
	}
	return updated, nil
}

// Delete deletes a release none of whose tickets is held or sold (D12):
// its available tickets go (their seats back to no ticket) and its
// windows with it. Under the release's lock, its tickets are locked by
// ticket ID and checked, so a fan's hold committing first makes this 409,
// and this committing first makes the fan's claim find no ticket.
func (s *Releases) Delete(ctx context.Context, orgID, releaseID int64) error {
	eventID, err := s.repo.orgReleaseEvent(ctx, orgID, releaseID)
	if err != nil {
		return err
	}
	var status string
	var sections []int64
	err = s.repo.inTx(ctx, func(tx *Repository) error {
		ev, err := tx.lockOrgEventShare(ctx, orgID, eventID, errReleaseNotFound)
		if err != nil {
			return err
		}
		status = ev.status
		if ev.status == eventStatusCancel {
			return errEventCancelled
		}
		if _, err := tx.lockReleaseUpdate(ctx, eventID, releaseID); err != nil {
			return err
		}
		s.hook(s.hooks.afterReleaseLock)
		tickets, err := tx.lockReleaseTickets(ctx, releaseID)
		if err != nil {
			return err
		}
		s.hook(s.hooks.afterTicketLock)
		var taken []int64
		for _, t := range tickets {
			if t.status != ticketAvailable {
				taken = append(taken, t.id)
			}
		}
		if len(taken) > 0 {
			return errTicketsHeldOrSold(taken)
		}
		sections, err = tx.deleteRelease(ctx, releaseID)
		return err
	})
	if err != nil {
		return err
	}
	s.afterChange(ctx, status, eventID, sections)
	return nil
}

// Assign puts seats in a release (D11), all or nothing: a seat without a
// ticket gets one, an available ticket of another release of the event
// moves, a ticket already in this release is unchanged whatever its
// status, and a held or sold ticket of another release refuses the whole
// request (R4). The request's shape (IDs positive, no repeats, the list
// sizes) is the handler's (assignRequest.Validate). Locks: the
// event, its layout (so its seats can't be replaced meanwhile, and the
// seats are checked against the event's current layout), the release,
// then the seats' existing tickets by ticket ID; missing tickets are
// inserted in seat ID order. When another assignment creates a seat's
// ticket after this one looked, or Postgres picks it as a deadlock's
// victim, the transaction runs again once; again → 409
// assignment_conflict.
func (s *Releases) Assign(ctx context.Context, orgID, releaseID int64, a Assignment) (AssignmentResult, error) {
	eventID, err := s.repo.orgReleaseEvent(ctx, orgID, releaseID)
	if err != nil {
		return AssignmentResult{}, err
	}
	for attempt := 1; ; attempt++ {
		res, status, sections, err := s.assignOnce(ctx, orgID, eventID, releaseID, a)
		if errors.Is(err, errSeatsTakenMeanwhile) || pgCode(err) == pgDeadlock {
			if s.hooks.onRetry != nil {
				s.hooks.onRetry(err)
			}
			if attempt < assignmentAttempts {
				continue
			}
			return AssignmentResult{}, errAssignmentConflict
		}
		if err != nil {
			return AssignmentResult{}, err
		}
		s.afterChange(ctx, status, eventID, sections)
		return res, nil
	}
}

// assignOnce is one try of Assign, in one transaction. It returns the
// event's status and the sections whose tickets changed, for the cache.
func (s *Releases) assignOnce(ctx context.Context, orgID, eventID, releaseID int64, a Assignment) (AssignmentResult, string, []int64, error) {
	var res AssignmentResult
	var status string
	var sections []int64
	err := s.repo.inTx(ctx, func(tx *Repository) error {
		ev, err := tx.lockOrgEventShare(ctx, orgID, eventID, errReleaseNotFound)
		if err != nil {
			return err
		}
		status = ev.status
		if ev.status == eventStatusCancel {
			return errEventCancelled
		}
		if err := tx.lockLayoutShare(ctx, ev.layoutID); err != nil {
			return err
		}
		if err := tx.lockReleaseShare(ctx, eventID, releaseID); err != nil {
			return err
		}
		s.hook(s.hooks.afterReleaseLock)

		// Every ID must be the event's layout's (404 otherwise), and the
		// seats together at most R3's cap, counted before any is read.
		if len(a.SectionIDs) > 0 {
			n, err := tx.countLayoutSections(ctx, ev.layoutID, a.SectionIDs)
			if err != nil {
				return err
			}
			if n != len(a.SectionIDs) {
				return errSectionNotFound
			}
		}
		count, err := tx.countAssignmentSeats(ctx, ev.layoutID, a)
		if err != nil {
			return err
		}
		if count.inLayout != len(a.SeatIDs) {
			return errSeatNotFound
		}
		if count.total > maxAssignmentSeats {
			return errAssignmentTooBig(a, count.total)
		}
		seats, sectionOf, err := tx.assignmentSeats(ctx, ev.layoutID, a)
		if err != nil {
			return err
		}

		tickets, err := tx.lockSeatTickets(ctx, eventID, seats)
		if err != nil {
			return err
		}
		s.hook(s.hooks.afterTicketLock)
		hasTicket := make(map[int64]bool, len(tickets))
		var taken, toMove []int64
		touched := map[int64]bool{}
		for _, t := range tickets {
			hasTicket[t.seatID] = true
			switch {
			case t.releaseID == releaseID: // already here, held and sold ones too (D11)
				res.Unchanged++
			case t.status != ticketAvailable:
				taken = append(taken, t.id)
			default:
				toMove = append(toMove, t.id)
				touched[sectionOf[t.seatID]] = true
			}
		}
		if len(taken) > 0 {
			return errTicketsHeldOrSold(taken)
		}
		var missing []int64 // sorted: seats are
		for _, seat := range seats {
			if !hasTicket[seat] {
				missing = append(missing, seat)
				touched[sectionOf[seat]] = true
			}
		}
		if res.Created, err = tx.insertSeatTickets(ctx, eventID, releaseID, missing); err != nil {
			return err
		}
		if res.Created != len(missing) {
			return errSeatsTakenMeanwhile
		}
		s.hook(s.hooks.afterInsert)
		if res.Moved, err = tx.moveTickets(ctx, releaseID, toMove); err != nil {
			return err
		}
		if res.Moved != len(toMove) {
			// Locked and available a moment ago, under our lock: a bug.
			return fmt.Errorf("move tickets: %d of %d moved", res.Moved, len(toMove))
		}
		for id := range touched {
			sections = append(sections, id)
		}
		slices.Sort(sections)
		return nil
	})
	return res, status, sections, err
}

// afterChange clears what a committed change made stale, when the event
// isn't a draft (drafts are never cached): the event's sale setup
// (release names, types, prices and windows) and the touched sections'
// ticket lists. Each is tried once; a failure is logged (throttled) and
// left to the entry's TTL.
func (s *Releases) afterChange(ctx context.Context, status string, eventID int64, sections []int64) {
	if status == eventStatusDraft {
		return
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	var failed []string
	var errs []error
	if s.sales != nil {
		if err := s.sales.ForgetEventSales(clearCtx, eventID); err != nil {
			failed, errs = append(failed, "event_sales"), append(errs, err)
		}
	}
	if s.seats != nil && len(sections) > 0 {
		if err := s.seats.ForgetSectionTickets(clearCtx, eventID, sections); err != nil {
			failed, errs = append(failed, "section_tickets"), append(errs, err)
		}
	}
	if len(failed) > 0 {
		// One line per change, naming every clear that failed.
		s.failures.Warn(ctx, "clearing the cache after a release change failed; the entries expire on their own",
			"event_id", eventID, "failed", strings.Join(failed, ","), "sections", len(sections), "error", errors.Join(errs...))
	}
}

func (s *Releases) hook(fn func()) {
	if fn != nil {
		fn()
	}
}

// ticketAvailable is a ticket no fan holds or owns.
const ticketAvailable = "available"

func checkReleaseName(bad problems, name string) {
	if msg := textProblem(name, maxReleaseNameLen); msg != "" {
		bad.add("name", msg)
	}
}

// errAssignmentTooBig is R3's 400 for an assignment naming more than
// maxAssignmentSeats seats, its message written out for each shape of
// request.
func errAssignmentTooBig(a Assignment, total int) error {
	var field, msg string
	switch {
	case len(a.SectionIDs) == 0:
		field = "seat_ids"
		msg = fmt.Sprintf("names %d seats; one request takes at most %d seats", total, maxAssignmentSeats)
	case len(a.SeatIDs) == 0:
		field = "section_ids"
		msg = fmt.Sprintf("these sections have %d seats; one request takes at most %d seats", total, maxAssignmentSeats)
	default:
		field = "section_ids"
		msg = fmt.Sprintf("these sections and seat_ids together name %d seats; one request takes at most %d seats", total, maxAssignmentSeats)
	}
	return apperr.InvalidFields(map[string]string{field: msg})
}

func checkReleaseType(bad problems, t string) {
	if !slices.Contains(releaseTypes, t) {
		bad.add("type", "must be standard or vip")
	}
}

// checkPerFanLimit checks a release's per-fan limit on its own: 1 to
// maxTicketLimit (the event's ticket_limit, which bounds it, is at most
// that; checkLimitFitsEvent compares with the event's).
func checkPerFanLimit(bad problems, n int) {
	if n < 1 || n > maxTicketLimit {
		bad.add("per_fan_limit", fmt.Sprintf("must be from 1 to %d, or null for none", maxTicketLimit))
	}
}

// checkLimitFitsEvent refuses a per-fan limit above the event's
// ticket_limit (6.8 L2: 400 on the field); 0 (none) always fits.
func checkLimitFitsEvent(perFanLimit, ticketLimit int) error {
	if perFanLimit > ticketLimit {
		return apperr.InvalidFields(map[string]string{
			"per_fan_limit": fmt.Sprintf("must be at most the event's ticket limit (%d)", ticketLimit)})
	}
	return nil
}

func checkPrice(bad problems, cents int64) {
	if cents < minPriceCents || cents > maxPriceCents {
		bad.add("price_cents", fmt.Sprintf("must be from %d to %d (cents)", minPriceCents, maxPriceCents))
	}
}
