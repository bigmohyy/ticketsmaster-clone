package organizer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// eventCursor is where a page of events ends: the last event's start and
// ID, sent to the client as opaque base64 JSON.
type eventCursor struct {
	StartsAt time.Time `json:"s"`
	ID       int64     `json:"i"`
}

// maxEventCursorLen bounds a cursor before decoding it (a time and an ID
// in base64 JSON are under 100 characters).
const maxEventCursorLen = 200

func (c eventCursor) encode() string {
	b, _ := json.Marshal(c) // a time and an int: can't fail
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeEventCursor reads a cursor this API wrote; anything else is an
// error. Its time must lie in years 1 to 9999, which Postgres and
// encoding/json both handle.
func decodeEventCursor(s string) (*eventCursor, error) {
	if len(s) > maxEventCursorLen {
		return nil, errors.New("cursor too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	var c eventCursor
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	if c.ID <= 0 || dec.More() || c.StartsAt.Year() < 1 || c.StartsAt.Year() > 9999 {
		return nil, errors.New("bad cursor")
	}
	return &c, nil
}

// listOrgEvents returns the IDs of up to q.Limit of the organization's
// events after q.Cursor, in the list's order, and the cursor of the next
// page (nil on the last). It reads one row more than the page to know
// whether another follows.
func (r *Repository) listOrgEvents(ctx context.Context, orgID int64, q EventQuery) ([]int64, *eventCursor, error) {
	p := db.ListOrgEventsAscParams{OrgID: orgID, RowLimit: int32(q.Limit + 1)}
	if len(q.Statuses) > 0 {
		p.Statuses = q.Statuses
	}
	if q.Q != "" {
		like := escapeLike(q.Q)
		p.Q = &like
	}
	switch q.When {
	case eventWhenUpcoming:
		p.Upcoming = new(true)
	case eventWhenPast:
		p.Upcoming = new(false)
	}
	if q.Cursor != nil {
		p.AfterStarts, p.AfterID = &q.Cursor.StartsAt, q.Cursor.ID
	}
	type idStart struct {
		id       int64
		startsAt time.Time
	}
	var rows []idStart
	var err error
	if q.Latest {
		var got []db.ListOrgEventsDescRow
		got, err = r.q.ListOrgEventsDesc(ctx, db.ListOrgEventsDescParams(p))
		for _, g := range got {
			rows = append(rows, idStart{g.EventID, g.StartsAt})
		}
	} else {
		var got []db.ListOrgEventsAscRow
		got, err = r.q.ListOrgEventsAsc(ctx, p)
		for _, g := range got {
			rows = append(rows, idStart{g.EventID, g.StartsAt})
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("list events: %w", err)
	}
	var next *eventCursor
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[len(rows)-1]
		next = &eventCursor{StartsAt: last.startsAt.UTC(), ID: last.id}
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.id
	}
	return ids, next, nil
}

// orgEvents returns the organization's events of ids in the organizer's
// shape, in the order of ids; IDs that aren't theirs are left out.
func (r *Repository) orgEvents(ctx context.Context, orgID int64, ids []int64) ([]Event, error) {
	events := make([]Event, 0, len(ids))
	if len(ids) == 0 {
		return events, nil
	}
	rows, err := r.q.GetOrgEvents(ctx, db.GetOrgEventsParams{OrgID: orgID, EventIds: ids})
	if err != nil {
		return nil, fmt.Errorf("get events: %w", err)
	}
	artists, err := r.q.ListEventsArtists(ctx, db.ListEventsArtistsParams{OrgID: orgID, EventIds: ids})
	if err != nil {
		return nil, fmt.Errorf("list event artists: %w", err)
	}
	matches, err := r.eventsMatches(ctx, orgID, ids)
	if err != nil {
		return nil, err
	}
	byEvent := make(map[int64][]EventArtist, len(ids))
	for _, a := range artists {
		byEvent[a.EventID] = append(byEvent[a.EventID], EventArtist{ID: a.ArtistID, Name: a.ArtistName})
	}
	byID := make(map[int64]db.GetOrgEventsRow, len(rows))
	for _, row := range rows {
		byID[row.EventID] = row
	}
	for _, id := range ids {
		row, ok := byID[id]
		if !ok {
			continue
		}
		list := byEvent[id]
		if list == nil {
			list = []EventArtist{} // sent as [], not null
		}
		games := matches[id]
		if games == nil {
			games = []EventMatch{}
		}
		events = append(events, Event{
			ID: row.EventID, Name: row.EventName, Status: row.EventStatus,
			StartsAt: row.StartsAt.UTC(), EndsAt: row.EndsAt.UTC(),
			TicketLimit: int(row.TicketLimit), HighDemand: row.HighDemand,
			Venue:  EventVenue{ID: row.VenueID, Name: row.VenueName},
			Layout: EventLayout{ID: row.LayoutID, Name: row.LayoutName},
			Subcategory: EventSubcategory{ID: row.SubcategoryID, Name: row.SubcategoryName,
				Category: EventCategory{ID: row.CategoryID, Name: row.CategoryName}},
			Artists: list, Matches: games, HasTickets: row.HasTickets,
			CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
		})
	}
	return events, nil
}

// orgEvent returns one of the organization's events; not theirs or
// missing → errEventNotFound.
func (r *Repository) orgEvent(ctx context.Context, orgID, eventID int64) (Event, error) {
	events, err := r.orgEvents(ctx, orgID, []int64{eventID})
	if err != nil {
		return Event{}, err
	}
	if len(events) == 0 {
		return Event{}, errEventNotFound
	}
	return events[0], nil
}

// eventFields is an event's own, changeable fields.
type eventFields struct {
	name                             string
	venueID, layoutID, subcategoryID int64
	startsAt, endsAt                 time.Time
	ticketLimit                      int
	highDemand                       bool
}

// lockedEvent is an event read under its lock.
type lockedEvent struct {
	eventFields
	status string
}

// lockOrgEvent locks one of the organization's events (FOR UPDATE) and
// reads it; not theirs or missing → errEventNotFound.
func (r *Repository) lockOrgEvent(ctx context.Context, orgID, eventID int64) (lockedEvent, error) {
	row, err := r.q.LockOrgEvent(ctx, db.LockOrgEventParams{EventID: eventID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedEvent{}, errEventNotFound
	}
	if err != nil {
		return lockedEvent{}, fmt.Errorf("lock event: %w", err)
	}
	return lockedEvent{status: row.EventStatus, eventFields: eventFields{
		name: row.EventName, venueID: row.VenueID, layoutID: row.LayoutID, subcategoryID: row.SubcategoryID,
		startsAt: row.StartsAt, endsAt: row.EndsAt, ticketLimit: int(row.TicketLimit), highDemand: row.HighDemand,
	}}, nil
}

func (r *Repository) eventHasTickets(ctx context.Context, eventID int64) (bool, error) {
	has, err := r.q.EventHasTickets(ctx, eventID)
	if err != nil {
		return false, fmt.Errorf("check event tickets: %w", err)
	}
	return has, nil
}

func (r *Repository) eventHasHolds(ctx context.Context, eventID int64) (bool, error) {
	has, err := r.q.EventHasHolds(ctx, eventID)
	if err != nil {
		return false, fmt.Errorf("check event holds: %w", err)
	}
	return has, nil
}

// orgLayoutVenue returns the venue of one of the organization's layouts
// and holds it FOR KEY SHARE until the transaction ends, so a deletion
// can't slip in before the event's insert; not theirs or missing (a
// deletion that committed while this waited included) → errLayoutNotFound
// (E1).
func (r *Repository) orgLayoutVenue(ctx context.Context, orgID, layoutID int64) (int64, error) {
	venueID, err := r.q.OrgLayoutVenue(ctx, db.OrgLayoutVenueParams{LayoutID: layoutID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errLayoutNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("get layout venue: %w", err)
	}
	return venueID, nil
}

// checkSubcategory returns errSubcategoryNotFound for a subcategory that
// doesn't exist.
func (r *Repository) checkSubcategory(ctx context.Context, subcategoryID int64) error {
	ok, err := r.q.SubcategoryExists(ctx, subcategoryID)
	if err != nil {
		return fmt.Errorf("check subcategory: %w", err)
	}
	if !ok {
		return errSubcategoryNotFound
	}
	return nil
}

// checkArtists returns errArtistNotFound unless every one of ids (no
// repeats) exists.
func (r *Repository) checkArtists(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	n, err := r.q.CountArtists(ctx, ids)
	if err != nil {
		return fmt.Errorf("check artists: %w", err)
	}
	if int(n) != len(ids) {
		return errArtistNotFound
	}
	return nil
}

// matchesOutsideEvent returns up to 100 of the event's matches that would
// fall outside startsAt-endsAt, and how many there are (D9).
func (r *Repository) matchesOutsideEvent(ctx context.Context, eventID int64, startsAt, endsAt time.Time) ([]int64, int, error) {
	rows, err := r.q.MatchesOutsideEvent(ctx, db.MatchesOutsideEventParams{EventID: eventID, StartsAt: startsAt, EndsAt: endsAt})
	if err != nil {
		return nil, 0, fmt.Errorf("list matches outside the event: %w", err)
	}
	if len(rows) == 0 {
		return nil, 0, nil
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.MatchID
	}
	return ids, int(rows[0].Total), nil
}

func (r *Repository) insertEvent(ctx context.Context, orgID, userID int64, f eventFields) (int64, error) {
	id, err := r.q.InsertEvent(ctx, db.InsertEventParams{OrgID: orgID, VenueID: f.venueID, LayoutID: f.layoutID,
		SubcategoryID: f.subcategoryID, EventName: f.name, TicketLimit: int32(f.ticketLimit), HighDemand: f.highDemand,
		StartsAt: f.startsAt, EndsAt: f.endsAt, UserID: &userID})
	if err != nil {
		return 0, fmt.Errorf("insert event: %w", err)
	}
	return id, nil
}

func (r *Repository) updateEvent(ctx context.Context, userID, eventID int64, f eventFields) error {
	err := r.q.UpdateEvent(ctx, db.UpdateEventParams{EventName: f.name, VenueID: f.venueID, LayoutID: f.layoutID,
		SubcategoryID: f.subcategoryID, TicketLimit: int32(f.ticketLimit), HighDemand: f.highDemand,
		StartsAt: f.startsAt, EndsAt: f.endsAt, UserID: &userID, EventID: eventID})
	if err != nil {
		return fmt.Errorf("update event: %w", err)
	}
	return nil
}

// setEventArtists replaces the event's artists with ids.
func (r *Repository) setEventArtists(ctx context.Context, eventID int64, ids []int64) error {
	if err := r.q.DeleteEventArtists(ctx, eventID); err != nil {
		return fmt.Errorf("delete event artists: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	if err := r.q.InsertEventArtists(ctx, db.InsertEventArtistsParams{EventID: eventID, ArtistIds: ids}); err != nil {
		return fmt.Errorf("insert event artists: %w", err)
	}
	return nil
}

// deleteEvent deletes a draft with its artists, releases and windows. A
// hold pointing to it (holds.event_id is ON DELETE RESTRICT) refuses it →
// errEventHasHistory; so would a ticket (errEventHasTickets is checked
// first, under the event's lock).
func (r *Repository) deleteEvent(ctx context.Context, eventID int64) error {
	err := r.q.DeleteEventArtists(ctx, eventID)
	if err == nil {
		err = r.q.DeleteEventReleases(ctx, eventID)
	}
	if err == nil {
		err = r.q.DeleteEvent(ctx, eventID)
	}
	if pgCode(err) == pgForeignKeyViolation {
		return errEventHasHistory
	}
	if err != nil {
		return fmt.Errorf("delete event: %w", err)
	}
	return nil
}
