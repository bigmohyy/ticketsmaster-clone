package organizer

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// The events endpoints' limits (docs/api-design.md 6.6, E2, E4, E5).
const (
	maxEventNameLen      = 200
	maxTicketLimit       = 100
	maxEventArtists      = 20
	maxEventAhead        = 2 * 365 * 24 * time.Hour
	maxEventLength       = 30 * 24 * time.Hour
	eventStatusDraft     = "draft"
	eventStatusPublished = "published"
	eventStatusCancel    = "cancelled"
	eventWhenUpcoming    = "upcoming"
	eventWhenPast        = "past"
	eventWhenAll         = "all"
	eventSortSoonest     = "starts_at"
	eventSortLatest      = "-starts_at"
	eventLockedLayout    = "layout_id"
	eventLockedSubcat    = "subcategory_id"
)

// eventStatuses are the statuses an event can have (the events table's
// CHECK), for the list's status filter.
var eventStatuses = []string{"draft", "published", "postponed", "cancelled"}

// The events endpoints' answers (6.6).
var (
	errEventNotFound       = apperr.NotFound("event_not_found", "No event of your organization has that ID.")
	errSubcategoryNotFound = apperr.NotFound("subcategory_not_found", "No subcategory has that ID.")
	errArtistNotFound      = apperr.NotFound("artist_not_found", "One or more of those artists don't exist.")
	errEventCancelled      = apperr.Conflict("event_cancelled", "This event is cancelled, so it can't be changed.")
	errEventHasTickets     = apperr.Conflict("event_has_tickets",
		"This event has tickets, so its layout can't change and it can't be deleted.")
	errEventNotDraft   = apperr.Conflict("event_not_draft", "Only a draft can be deleted.")
	errEventHasHistory = apperr.Conflict("event_has_history",
		"This draft was on sale before: holds or payments point to it, so it can't be deleted.")
)

// errMatchesOutsideEvent refuses event times that would leave matches
// outside (D9), naming the first 100 and how many there are; shifted says
// the PATCH moved the matches with shift_matches, so moving them again
// won't help.
func errMatchesOutsideEvent(ids []int64, total int, shifted bool) error {
	msg := "A match of this event would fall outside its new times: change the match first, " +
		"or send shift_matches: true with the new starts_at to move every match with the event."
	if shifted {
		msg = "The shifted matches fall outside the new times: move ends_at or edit the matches."
	}
	return apperr.Conflict("matches_outside_event", msg).
		WithDetails(map[string]any{"match_ids": ids, "count": total})
}

// errEventFieldLocked refuses changing fields a published or postponed
// event no longer allows (D9), naming them.
func errEventFieldLocked(fields []string) error {
	return apperr.Conflict("event_field_locked",
		"Once an event is published, only its name, times, ticket limit, high demand flag and artists can change.").
		WithDetails(map[string]any{"fields": fields})
}

// Event is an event in the organizer's shape (E7).
type Event struct {
	ID          int64            `json:"event_id"`
	Name        string           `json:"name"`
	Status      string           `json:"status"`
	StartsAt    time.Time        `json:"starts_at"`
	EndsAt      time.Time        `json:"ends_at"`
	TicketLimit int              `json:"ticket_limit"`
	HighDemand  bool             `json:"high_demand"`
	Venue       EventVenue       `json:"venue"`
	Layout      EventLayout      `json:"layout"`
	Subcategory EventSubcategory `json:"subcategory"`
	Artists     []EventArtist    `json:"artists"`
	Matches     []EventMatch     `json:"matches"`     // by start, then ID (6.9 G7)
	HasTickets  bool             `json:"has_tickets"` // venue and layout can no longer change
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
}

// EventVenue is an event's venue.
type EventVenue struct {
	ID   int64  `json:"venue_id"`
	Name string `json:"name"`
}

// EventLayout is an event's layout.
type EventLayout struct {
	ID   int64  `json:"layout_id"`
	Name string `json:"name"`
}

// EventSubcategory is an event's subcategory with its category.
type EventSubcategory struct {
	ID       int64         `json:"subcategory_id"`
	Name     string        `json:"name"`
	Category EventCategory `json:"category"`
}

// EventCategory is a subcategory's category.
type EventCategory struct {
	ID   int64  `json:"category_id"`
	Name string `json:"name"`
}

// EventArtist is one of an event's artists.
type EventArtist struct {
	ID   int64  `json:"artist_id"`
	Name string `json:"name"`
}

// EventInput is a new event.
type EventInput struct {
	Name          string
	LayoutID      int64
	SubcategoryID int64
	StartsAt      time.Time
	EndsAt        time.Time
	TicketLimit   int
	HighDemand    bool
	ArtistIDs     []int64
}

// EventPatch is a change to an event; nil stays as it is. ArtistIDs, when
// set, replaces the whole list (E4). ShiftMatches moves every match by as
// much as StartsAt moves the event (6.9); without a new start it does
// nothing.
type EventPatch struct {
	Name          *string
	LayoutID      *int64
	SubcategoryID *int64
	StartsAt      *time.Time
	EndsAt        *time.Time
	TicketLimit   *int
	HighDemand    *bool
	ArtistIDs     *[]int64
	ShiftMatches  bool
}

// EventQuery is the event list's filters, order and page (E6).
type EventQuery struct {
	Statuses []string // none: every status
	Q        string
	When     string // upcoming, past or all
	Latest   bool   // latest first, else soonest first
	Limit    int
	Cursor   *eventCursor
}

// EventPage is one page of events and the cursor of the next ("" on the
// last).
type EventPage struct {
	Events     []Event
	NextCursor string
}

// EventSalesCache deletes an event's cached sale setup after a change
// commits (catalog.EventSalesForgetter, wired in main); nil without Redis.
type EventSalesCache interface {
	ForgetEventSales(ctx context.Context, eventID int64) error
}

// Events is the events' rules (6.6): an organization's own, created as
// drafts, changed field by field within what their status allows (D9),
// deleted while a draft with no tickets and no history (E8).
type Events struct {
	repo         *Repository
	cache        EventSalesCache
	layouts      LayoutCache         // WithPublishing; nil without Redis
	seats        SectionTicketsCache // WithPublishing; nil without Redis
	paymentGrace time.Duration       // WithPublishing: PAYMENT_EXPIRY_GRACE
	now          func() time.Time
	failures     *logging.Throttled
	hooks        eventHooks // unset in production
}

// eventHooks are points where a test makes another session act at an
// exact moment (export_test.go).
type eventHooks struct {
	// afterEventLock runs inside Update's transaction once the event is
	// locked and read, before the change is checked and written.
	afterEventLock func()
	// afterLayoutRead runs inside Create's and Update's transaction once
	// the layout is read (and held FOR KEY SHARE), before the write.
	afterLayoutRead func()
	// afterPublishLock runs inside Publish's and Unpublish's transaction
	// once the event is locked FOR UPDATE (and is to change), before
	// anything else is read or locked.
	afterPublishLock func()
	// afterMatchLock runs inside AddMatch's, UpdateMatch's and
	// DeleteMatch's transaction once the event is locked FOR NO KEY
	// UPDATE, before anything else is read.
	afterMatchLock func()
}

// NewEvents returns the events service. cache may be nil (no Redis); now
// is the clock the times are checked against.
func NewEvents(repo *Repository, cache EventSalesCache, now func() time.Time) *Events {
	return &Events{repo: repo, cache: cache, now: now,
		failures: logging.NewThrottled(logging.ThrottleEvery, time.Now)}
}

// List returns a page of the organization's events (E6). The page, the
// events, their artists and their matches are read in one snapshot, so a
// change committing meanwhile shows whole or not at all.
func (e *Events) List(ctx context.Context, orgID int64, q EventQuery) (EventPage, error) {
	var page EventPage
	err := e.repo.inSnapshot(ctx, func(tx *Repository) error {
		ids, next, err := tx.listOrgEvents(ctx, orgID, q)
		if err != nil {
			return err
		}
		if page.Events, err = tx.orgEvents(ctx, orgID, ids); err != nil {
			return err
		}
		if next != nil {
			page.NextCursor = next.encode()
		}
		return nil
	})
	if err != nil {
		return EventPage{}, err
	}
	return page, nil
}

// Get returns one of the organization's events, drafts included: the
// event, its artists and its matches from one snapshot (an event PATCH
// with shift_matches, committing between the reads, can't show the new
// times with the old matches).
func (e *Events) Get(ctx context.Context, orgID, eventID int64) (Event, error) {
	var ev Event
	err := e.repo.inSnapshot(ctx, func(tx *Repository) error {
		var err error
		ev, err = tx.orgEvent(ctx, orgID, eventID)
		return err
	})
	return ev, err
}

// Create adds a draft event of the organization on one of its layouts (the
// venue is the layout's, E1).
func (e *Events) Create(ctx context.Context, orgID, userID int64, in EventInput) (Event, error) {
	in.StartsAt, in.EndsAt = toMicros(in.StartsAt), toMicros(in.EndsAt)
	bad := problems{}
	checkEventName(bad, in.Name)
	checkTicketLimit(bad, in.TicketLimit)
	checkArtistIDs(bad, in.ArtistIDs)
	checkEventTimes(bad, in.StartsAt, in.EndsAt, e.now())
	if len(bad) > 0 {
		return Event{}, apperr.InvalidFields(bad)
	}
	var created Event
	err := e.repo.inTx(ctx, func(tx *Repository) error {
		venueID, err := tx.orgLayoutVenue(ctx, orgID, in.LayoutID)
		if err != nil {
			return err
		}
		if e.hooks.afterLayoutRead != nil {
			e.hooks.afterLayoutRead()
		}
		if err := tx.checkSubcategory(ctx, in.SubcategoryID); err != nil {
			return err
		}
		if err := tx.checkArtists(ctx, in.ArtistIDs); err != nil {
			return err
		}
		f := eventFields{name: in.Name, venueID: venueID, layoutID: in.LayoutID, subcategoryID: in.SubcategoryID,
			startsAt: in.StartsAt, endsAt: in.EndsAt, ticketLimit: in.TicketLimit, highDemand: in.HighDemand}
		eventID, err := tx.insertEvent(ctx, orgID, userID, f)
		if err != nil {
			return err
		}
		if err := tx.setEventArtists(ctx, eventID, in.ArtistIDs); err != nil {
			return err
		}
		// The answer is read in the transaction: a failed read rolls the
		// event back rather than answering 500 for an event that was saved.
		created, err = tx.orgEvent(ctx, orgID, eventID)
		return err
	})
	if err != nil {
		return Event{}, err
	}
	return created, nil
}

// Update changes an event within what its status allows (6.6): a draft
// every field (its layout only while it has no ticket); a published or
// postponed event its name, times, ticket limit, high demand flag and
// artists (another field with a new value → 409 event_field_locked); a
// cancelled one nothing (409 event_cancelled). The event's row is locked
// first, so two changes run one after the other and a ticket's insert
// (its foreign key) can't slip between the ticket check and a layout
// change. A new starts_at with ShiftMatches moves every match by the same
// delta in the same transaction (6.9); without it, a match left outside
// the new times → 409 matches_outside_event. A change to an event that
// isn't a draft clears its cached sale setup after the commit.
func (e *Events) Update(ctx context.Context, orgID, userID, eventID int64, p EventPatch) (Event, error) {
	if p.StartsAt != nil {
		p.StartsAt = new(toMicros(*p.StartsAt))
	}
	if p.EndsAt != nil {
		p.EndsAt = new(toMicros(*p.EndsAt))
	}
	bad := problems{}
	if p.Name != nil {
		checkEventName(bad, *p.Name)
	}
	if p.TicketLimit != nil {
		checkTicketLimit(bad, *p.TicketLimit)
	}
	if p.ArtistIDs != nil {
		checkArtistIDs(bad, *p.ArtistIDs)
	}
	if len(bad) > 0 {
		return Event{}, apperr.InvalidFields(bad)
	}
	var status string
	var updated Event
	err := e.repo.inTx(ctx, func(tx *Repository) error {
		cur, err := tx.lockOrgEvent(ctx, orgID, eventID)
		if err != nil {
			return err
		}
		status = cur.status
		if e.hooks.afterEventLock != nil {
			e.hooks.afterEventLock()
		}
		if cur.status == eventStatusCancel {
			return errEventCancelled
		}
		next := cur.eventFields
		if p.Name != nil {
			next.name = *p.Name
		}
		if p.TicketLimit != nil {
			next.ticketLimit = *p.TicketLimit
		}
		if p.HighDemand != nil {
			next.highDemand = *p.HighDemand
		}
		if p.LayoutID != nil {
			next.layoutID = *p.LayoutID
		}
		if p.SubcategoryID != nil {
			next.subcategoryID = *p.SubcategoryID
		}
		if p.StartsAt != nil {
			next.startsAt = *p.StartsAt
		}
		if p.EndsAt != nil {
			next.endsAt = *p.EndsAt
		}

		// D9: what a published or postponed event no longer allows. A
		// field sent with its current value is no change (a client may
		// send the whole event back).
		if cur.status != eventStatusDraft {
			var locked []string
			if next.layoutID != cur.layoutID {
				locked = append(locked, eventLockedLayout)
			}
			if next.subcategoryID != cur.subcategoryID {
				locked = append(locked, eventLockedSubcat)
			}
			if len(locked) > 0 {
				return errEventFieldLocked(locked)
			}
		}
		timesChanged := !next.startsAt.Equal(cur.startsAt) || !next.endsAt.Equal(cur.endsAt)
		shift := p.ShiftMatches && !next.startsAt.Equal(cur.startsAt)
		if timesChanged {
			now := e.now()
			if shift {
				// Moving the matches is a match change: "started" is judged
				// as the match endpoints judge it (G4), by Postgres's clock
				// read now that the event is locked, and the time checks
				// below use the same clock.
				if now, err = tx.statementTime(ctx); err != nil {
					return err
				}
				if cur.status == eventStatusPublished && !cur.startsAt.After(now) {
					return errMatchEventStarted
				}
			}
			bad := problems{}
			if cur.status == eventStatusPublished && !cur.startsAt.After(now) {
				// E2: a published event that has started (or ended)
				// keeps its times, even when the new ones would be
				// valid; the answer names the fields that changed. A
				// draft or a postponed event whose date passed may move
				// to new times that pass checkEventTimes.
				if !next.startsAt.Equal(cur.startsAt) {
					bad.add("starts_at", "can't change: the event has already started")
				}
				if !next.endsAt.Equal(cur.endsAt) {
					bad.add("ends_at", "can't change: the event has already started")
				}
			} else if next.startsAt.Equal(cur.startsAt) && !cur.startsAt.After(now) {
				// A draft or postponed event whose start passed, with
				// only ends_at sent: the start it keeps is the problem,
				// so the answer asks for a new one.
				bad.add("starts_at", "the event's start has passed: send a new starts_at with ends_at")
			} else {
				checkEventTimes(bad, next.startsAt, next.endsAt, now)
			}
			if len(bad) > 0 {
				return apperr.InvalidFields(bad)
			}
		}
		if next.layoutID != cur.layoutID {
			has, err := tx.eventHasTickets(ctx, eventID)
			if err != nil {
				return err
			}
			if has {
				return errEventHasTickets
			}
			if next.venueID, err = tx.orgLayoutVenue(ctx, orgID, next.layoutID); err != nil {
				return err
			}
			if e.hooks.afterLayoutRead != nil {
				e.hooks.afterLayoutRead()
			}
		}
		if next.subcategoryID != cur.subcategoryID {
			if err := tx.checkSubcategory(ctx, next.subcategoryID); err != nil {
				return err
			}
			// G1: matches' teams belong to the event's subcategory. Match
			// changes lock the event FOR NO KEY UPDATE, so none is added
			// while this FOR UPDATE is held.
			has, err := tx.eventHasMatches(ctx, eventID)
			if err != nil {
				return err
			}
			if has {
				return errEventHasMatches
			}
		}
		if timesChanged {
			if shift {
				// 6.9: every match moves by the start's delta, under this
				// FOR UPDATE (match changes wait for it); the check below
				// then runs on the shifted times, and a refusal rolls the
				// shift back with the rest.
				if _, err := tx.shiftEventMatches(ctx, userID, eventID, next.startsAt.Sub(cur.startsAt)); err != nil {
					return err
				}
			}
			ids, total, err := tx.matchesOutsideEvent(ctx, eventID, next.startsAt, next.endsAt)
			if err != nil {
				return err
			}
			if len(ids) > 0 {
				return errMatchesOutsideEvent(ids, total, shift)
			}
		}
		if next.ticketLimit < cur.ticketLimit {
			// F2: no release may allow a fan more than the event does.
			// Release creates and PATCHes lock the event (FOR NO KEY
			// UPDATE, FOR SHARE), so none changes a limit meanwhile.
			ids, err := tx.releasesAboveTicketLimit(ctx, eventID, next.ticketLimit)
			if err != nil {
				return err
			}
			if len(ids) > 0 {
				return errReleaseLimitsAboveTicketLimit(ids)
			}
		}
		if !next.endsAt.Equal(cur.endsAt) {
			// W3: no window may end after the event's new end. A window
			// add holds the event FOR SHARE, so it waits for this lock.
			ids, total, err := tx.windowsEndingAfter(ctx, eventID, next.endsAt)
			if err != nil {
				return err
			}
			if len(ids) > 0 {
				return errWindowsOutsideEvent(ids, total)
			}
		}
		if p.ArtistIDs != nil {
			if err := tx.checkArtists(ctx, *p.ArtistIDs); err != nil {
				return err
			}
			if err := tx.setEventArtists(ctx, eventID, *p.ArtistIDs); err != nil {
				return err
			}
		}
		if err := tx.updateEvent(ctx, userID, eventID, next); err != nil {
			return err
		}
		updated, err = tx.orgEvent(ctx, orgID, eventID) // in the transaction, as in Create
		return err
	})
	if err != nil {
		return Event{}, err
	}
	if status != eventStatusDraft {
		e.forget(ctx, eventID)
	}
	return updated, nil
}

// Delete deletes a draft with no tickets and no history (E8), with its
// artists, releases and windows, in one transaction. A draft that was on
// sale before keeps holds (and their payments) pointing to it → 409
// event_has_history; the foreign key refusal answers the same, never a 500.
func (e *Events) Delete(ctx context.Context, orgID, eventID int64) error {
	return e.repo.inTx(ctx, func(tx *Repository) error {
		cur, err := tx.lockOrgEvent(ctx, orgID, eventID)
		if err != nil {
			return err
		}
		if cur.status != eventStatusDraft {
			return errEventNotDraft
		}
		has, err := tx.eventHasTickets(ctx, eventID)
		if err != nil {
			return err
		}
		if has {
			return errEventHasTickets
		}
		held, err := tx.eventHasHolds(ctx, eventID)
		if err != nil {
			return err
		}
		if held {
			return errEventHasHistory
		}
		return tx.deleteEvent(ctx, eventID)
	})
}

// forget deletes the event's cached sale setup, tried once; a failure is
// logged (throttled) and left to the entry's TTL.
func (e *Events) forget(ctx context.Context, eventID int64) {
	if e.cache == nil {
		return
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := e.cache.ForgetEventSales(clearCtx, eventID); err != nil {
		e.failures.Warn(ctx, "clearing a changed event from the cache failed; it expires on its own",
			"event_id", eventID, "error", err)
	}
}

// toMicros truncates a time to the microseconds Postgres stores, so a
// value sent back is equal to the stored one and the checks see what will
// be stored.
func toMicros(t time.Time) time.Time { return t.Truncate(time.Microsecond) }

func checkEventName(bad problems, name string) {
	if msg := textProblem(name, maxEventNameLen); msg != "" {
		bad.add("name", msg)
	}
}

func checkTicketLimit(bad problems, n int) {
	if n < 1 || n > maxTicketLimit {
		bad.add("ticket_limit", fmt.Sprintf("must be from 1 to %d", maxTicketLimit))
	}
}

func checkArtistIDs(bad problems, ids []int64) {
	if len(ids) > maxEventArtists {
		bad.add("artist_ids", fmt.Sprintf("must have at most %d artists", maxEventArtists))
		return
	}
	for i, id := range ids {
		if id <= 0 {
			bad.add("artist_ids", "must be positive integers")
			return
		}
		if slices.Contains(ids[:i], id) {
			bad.add("artist_ids", "must not repeat an artist")
			return
		}
	}
}

// checkEventTimes checks an event's times (E2): starting in the future,
// at most two years ahead, ending after it starts, at most 30 days long.
func checkEventTimes(bad problems, startsAt, endsAt, now time.Time) {
	switch {
	case startsAt.IsZero():
		bad.add("starts_at", "is required")
	case !startsAt.After(now):
		bad.add("starts_at", "must be in the future")
	case startsAt.Sub(now) > maxEventAhead:
		bad.add("starts_at", "must be at most 2 years ahead")
	}
	switch {
	case endsAt.IsZero():
		bad.add("ends_at", "is required")
	case startsAt.IsZero():
	case !endsAt.After(startsAt):
		bad.add("ends_at", "must be after starts_at")
	case endsAt.Sub(startsAt) > maxEventLength:
		bad.add("ends_at", "must be at most 30 days after starts_at")
	}
}
