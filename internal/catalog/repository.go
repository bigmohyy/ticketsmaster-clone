package catalog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// errEventNotFound is returned both for an event that doesn't exist and for
// a draft, so a fan can't tell the two apart.
var errEventNotFound = apperr.NotFound("event_not_found", "This event doesn't exist")

// errLayoutNotFound is returned for a layout that doesn't exist.
var errLayoutNotFound = apperr.NotFound("layout_not_found", "This layout doesn't exist")

// Repository reads catalog data. It runs sqlc's queries and converts their
// rows into this package's own types, so nothing above it sees sqlc or pgx.
type Repository struct {
	q    *db.Queries
	conn Conn
}

// Conn is what a Repository runs on: the pool, or a transaction. Both run
// queries and can begin a transaction (inside a transaction, a savepoint).
type Conn interface {
	db.DBTX
	database.Beginner
}

// The service depends on interfaces, not on *Repository. These lines make
// the compiler check that *Repository still satisfies them.
var (
	_ EventReader        = (*Repository)(nil)
	_ Store              = (*Repository)(nil)
	_ AvailabilityReader = (*Repository)(nil)
	_ SaleScheduleReader = (*Repository)(nil)
	_ Store              = (*CachedStore)(nil)
	_ CacheRefresher     = (*CachedStore)(nil)
)

// NewRepository returns a Repository that runs its queries on conn: the
// connection pool, or a transaction.
func NewRepository(conn Conn) *Repository {
	return &Repository{q: db.New(conn), conn: conn}
}

// EventData loads everything the event page needs. A missing event returns
// an apperr NotFound error; drafts are returned like any other event.
//
// Its five queries run in one read-only REPEATABLE READ transaction
// (database.WithSnapshot, decided 2026-11-26, after review), so the page
// shows one moment: without it, a ticket sold or an organizer edit
// committing between two queries could pair one moment's releases with
// another's stock. The cost: one pool connection is held for the five
// queries plus BEGIN and COMMIT.
func (r *Repository) EventData(ctx context.Context, eventID int64) (EventData, error) {
	var data EventData
	err := database.WithSnapshot(ctx, r.conn, func(tx pgx.Tx) error {
		var err error
		data, err = eventData(ctx, db.New(tx), eventID)
		return err
	})
	return data, err
}

// eventData runs EventData's queries on q.
func eventData(ctx context.Context, q *db.Queries, eventID int64) (EventData, error) {
	row, err := q.GetEventPage(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return EventData{}, errEventNotFound
	}
	if err != nil {
		return EventData{}, fmt.Errorf("get event %d: %w", eventID, err)
	}

	performers, err := q.ListEventPerformers(ctx, eventID)
	if err != nil {
		return EventData{}, fmt.Errorf("list performers of event %d: %w", eventID, err)
	}
	matches, err := q.ListEventMatches(ctx, eventID)
	if err != nil {
		return EventData{}, fmt.Errorf("list matches of event %d: %w", eventID, err)
	}
	stock, err := q.ListEventReleaseStock(ctx, eventID)
	if err != nil {
		return EventData{}, fmt.Errorf("list release stock of event %d: %w", eventID, err)
	}
	windows, err := q.ListEventSaleWindows(ctx, eventID)
	if err != nil {
		return EventData{}, fmt.Errorf("list sale windows of event %d: %w", eventID, err)
	}

	// Times are converted to UTC, so every time the API sends has the same
	// offset ("Z"), whatever the server's time zone.
	data := EventData{
		Event: Event{
			ID:          row.EventID,
			Name:        row.EventName,
			Status:      row.EventStatus,
			TicketLimit: int(row.TicketLimit),
			StartsAt:    row.StartsAt.UTC(),
			EndsAt:      row.EndsAt.UTC(),
			LayoutID:    row.LayoutID,
			Venue: Venue{
				ID:      row.VenueID,
				Name:    row.VenueName,
				City:    row.CityName,
				Country: row.Country,
			},
			Category:    Category{ID: row.CategoryID, Name: row.CategoryName},
			Subcategory: Category{ID: row.SubcategoryID, Name: row.SubcategoryName},
		},
		// Empty, not nil, so they are sent as [] rather than null.
		Performers: make([]Performer, 0, len(performers)),
		Matches:    make([]Match, 0, len(matches)),
		Releases:   make([]ReleaseStock, 0, len(stock)),
		Windows:    toSaleWindows(windows),
	}
	for _, p := range performers {
		data.Performers = append(data.Performers, Performer{ID: p.ArtistID, Name: p.ArtistName})
	}
	for _, m := range matches {
		data.Matches = append(data.Matches, Match{
			ID:       m.MatchID,
			StartsAt: m.StartsAt.UTC(),
			EndsAt:   m.EndsAt.UTC(),
			Team1:    Team{ID: m.Team1ID, Name: m.Team1Name},
			Team2:    Team{ID: m.Team2ID, Name: m.Team2Name},
		})
	}
	for _, s := range stock {
		data.Releases = append(data.Releases, ReleaseStock{
			ID:               s.ReleaseID,
			PriceCents:       s.PriceCents,
			AvailableTickets: s.AvailableTickets,
			HeldTickets:      s.HeldTickets,
			TotalTickets:     s.TotalTickets,
		})
	}
	return data, nil
}

// toSaleWindows converts sqlc's window rows, with times in UTC.
func toSaleWindows(rows []db.ListEventSaleWindowsRow) []SaleWindow {
	windows := make([]SaleWindow, 0, len(rows))
	for _, w := range rows {
		windows = append(windows, SaleWindow{
			ReleaseID: w.ReleaseID,
			StartsAt:  w.StartsAt.UTC(),
			EndsAt:    w.EndsAt.UTC(),
			IsPresale: w.IsPresale,
		})
	}
	return windows
}

// EventSales loads an event's sale setup: status, layout, releases and
// windows. A missing event returns errEventNotFound; drafts are returned
// like any other event (the service hides them).
func (r *Repository) EventSales(ctx context.Context, eventID int64) (EventSales, error) {
	row, err := r.q.GetEventSales(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return EventSales{}, errEventNotFound
	}
	if err != nil {
		return EventSales{}, fmt.Errorf("get sales of event %d: %w", eventID, err)
	}
	releases, err := r.q.ListEventReleases(ctx, eventID)
	if err != nil {
		return EventSales{}, fmt.Errorf("list releases of event %d: %w", eventID, err)
	}
	windows, err := r.q.ListEventSaleWindows(ctx, eventID)
	if err != nil {
		return EventSales{}, fmt.Errorf("list sale windows of event %d: %w", eventID, err)
	}

	sales := EventSales{
		EventID:     row.EventID,
		Status:      row.EventStatus,
		LayoutID:    row.LayoutID,
		TicketLimit: int(row.TicketLimit),
		Releases:    make([]Release, 0, len(releases)),
		Windows:     toSaleWindows(windows),
	}
	for _, rel := range releases {
		sales.Releases = append(sales.Releases, Release{
			ID:         rel.ReleaseID,
			Name:       rel.ReleaseName,
			Type:       rel.ReleaseType,
			PriceCents: rel.PriceCents,
		})
	}
	return sales, nil
}

// SectionTickets loads the event's tickets in one section. It doesn't check
// that the section is in the event's layout: the service does, using the
// layout.
func (r *Repository) SectionTickets(ctx context.Context, eventID, sectionID int64) ([]SectionTicket, error) {
	rows, err := r.q.ListSectionTickets(ctx, db.ListSectionTicketsParams{EventID: eventID, SectionID: sectionID})
	if err != nil {
		return nil, fmt.Errorf("list tickets of event %d in section %d: %w", eventID, sectionID, err)
	}
	tickets := make([]SectionTicket, 0, len(rows))
	for _, t := range rows {
		tickets = append(tickets, SectionTicket{
			TicketID:  t.TicketID,
			SeatID:    t.SeatID,
			ReleaseID: t.ReleaseID,
			Status:    t.TicketStatus,
		})
	}
	return tickets, nil
}

// Layout loads a layout for fans: with every section, row and seat when
// fans may see it (Layout.Public), and without any seat when they may not,
// so a hidden layout's 404 never runs the seat query (a stadium's is
// 100,000 rows). A missing layout returns an apperr NotFound error.
func (r *Repository) Layout(ctx context.Context, layoutID int64) (Layout, error) {
	return r.layout(ctx, layoutID, false)
}

// LayoutForOrganizer loads a layout with every seat whether or not fans may
// see it: its organization's own read (the caller checks the ownership).
func (r *Repository) LayoutForOrganizer(ctx context.Context, layoutID int64) (Layout, error) {
	return r.layout(ctx, layoutID, true)
}

// layout loads a layout, its seats only when fans may see it or always.
func (r *Repository) layout(ctx context.Context, layoutID int64, always bool) (Layout, error) {
	row, err := r.q.GetLayout(ctx, layoutID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Layout{}, errLayoutNotFound
	}
	if err != nil {
		return Layout{}, fmt.Errorf("get layout %d: %w", layoutID, err)
	}
	layout := Layout{
		ID:        row.LayoutID,
		VenueID:   row.VenueID,
		Name:      row.LayoutName,
		ImagePath: row.ImagePath,
		Public:    row.Public,
	}
	if !row.Public && !always {
		return layout, nil
	}
	seats, err := r.q.ListLayoutSeats(ctx, layoutID)
	if err != nil {
		return Layout{}, fmt.Errorf("list seats of layout %d: %w", layoutID, err)
	}
	layout.Sections = groupSections(seats)
	return layout, nil
}

// LayoutSection loads one section of a layout with its rows and seats. A
// section that doesn't exist, or isn't in this layout, returns
// errSectionNotFound.
func (r *Repository) LayoutSection(ctx context.Context, layoutID, sectionID int64) (LayoutSection, error) {
	rows, err := r.q.ListSectionSeats(ctx, db.ListSectionSeatsParams{LayoutID: layoutID, SectionID: sectionID})
	if err != nil {
		return LayoutSection{}, fmt.Errorf("list seats of section %d in layout %d: %w", sectionID, layoutID, err)
	}
	if len(rows) == 0 {
		return LayoutSection{}, errSectionNotFound
	}

	// Both queries return the same columns, so sqlc's two row types have
	// identical fields and Go converts one into the other.
	seats := make([]db.ListLayoutSeatsRow, len(rows))
	for i, row := range rows {
		seats[i] = db.ListLayoutSeatsRow(row)
	}
	return groupSections(seats)[0], nil
}

// groupSections turns the flat seat rows of ListLayoutSeats (or
// ListSectionSeats) into sections, rows and seats. The rows come sorted by
// section, row and seat: a new section starts whenever the section ID
// changes, and a new row whenever the row label changes.
func groupSections(seats []db.ListLayoutSeatsRow) []LayoutSection {
	sections := []LayoutSection{} // [] rather than null when there are none
	for _, s := range seats {
		if n := len(sections); n == 0 || sections[n-1].ID != s.SectionID {
			sections = append(sections, LayoutSection{
				ID:   s.SectionID,
				Name: s.SectionName,
				Rows: []LayoutRow{},
			})
		}
		if s.SeatID == nil {
			continue // a section with no seats yet (from the LEFT JOIN)
		}
		// A pointer to the last section, so the append below changes the
		// section inside the slice, not a copy of it.
		section := &sections[len(sections)-1]
		if n := len(section.Rows); n == 0 || section.Rows[n-1].Label != *s.RowLabel {
			section.Rows = append(section.Rows, LayoutRow{Label: *s.RowLabel, Seats: []LayoutSeat{}})
		}
		row := &section.Rows[len(section.Rows)-1]
		row.Seats = append(row.Seats, LayoutSeat{
			ID:     *s.SeatID,
			Number: *s.SeatNumber,
			Rating: intPtr(s.SeatRating),
		})
	}
	return sections
}

// SectionAvailability counts, per section of the layout, the tickets
// buyable now that match the filters (see the ListSectionAvailability
// query for the rule).
func (r *Repository) SectionAvailability(ctx context.Context, q AvailabilityQuery) ([]SectionAvailability, error) {
	rows, err := r.q.ListSectionAvailability(ctx, db.ListSectionAvailabilityParams{
		EventID:     q.EventID,
		Now:         q.Now,
		MinPrice:    q.Filters.MinPriceCents,
		MaxPrice:    q.Filters.MaxPriceCents,
		ReleaseType: optionalText(q.Filters.ReleaseType),
		Quantity:    int32(max(q.Filters.Quantity, 1)),
	})
	if err != nil {
		return nil, fmt.Errorf("list section availability of event %d: %w", q.EventID, err)
	}
	sections := make([]SectionAvailability, 0, len(rows))
	for _, row := range rows {
		sections = append(sections, SectionAvailability{
			SectionID:        row.SectionID,
			Name:             row.SectionName,
			AvailableTickets: row.AvailableTickets,
			PresaleTickets:   row.PresaleTickets,
			MinPriceCents:    row.MinPrice,
			MaxPriceCents:    row.MaxPrice,
		})
	}
	return sections, nil
}

// BuyableTickets returns one page of the tickets buyable now that match the
// filters, in the requested order, starting after q.After.
//
// The query pages correctly only for the sorts it knows: for any other, its
// ORDER BY and its cursor condition would disagree, and pages would skip or
// repeat tickets. So an unknown sort is refused here, whoever the caller is.
func (r *Repository) BuyableTickets(ctx context.Context, q TicketPageQuery) ([]BuyableTicket, error) {
	switch q.Sort {
	case SortPrice, SortPriceDesc, SortBest:
	default:
		return nil, fmt.Errorf("list buyable tickets: unknown sort %q", q.Sort)
	}

	params := db.ListBuyableTicketsParams{
		EventID:     q.EventID,
		Now:         q.Now,
		MinPrice:    q.Filters.MinPriceCents,
		MaxPrice:    q.Filters.MaxPriceCents,
		ReleaseType: optionalText(q.Filters.ReleaseType),
		Quantity:    int32(max(q.Filters.Quantity, 1)),
		Sort:        string(q.Sort),
		RowLimit:    int32(q.Limit),
	}
	if q.After != nil {
		rating := int32(q.After.RatingKey)
		params.AfterID = &q.After.TicketID
		params.AfterPrice = &q.After.PriceCents
		params.AfterRating = &rating
	}

	rows, err := r.q.ListBuyableTickets(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("list buyable tickets of event %d: %w", q.EventID, err)
	}
	tickets := make([]BuyableTicket, 0, len(rows))
	for _, row := range rows {
		tickets = append(tickets, BuyableTicket{
			TicketID:    row.TicketID,
			SectionID:   row.SectionID,
			SectionName: row.SectionName,
			Row:         row.RowLabel,
			Number:      row.SeatNumber,
			Rating:      intPtr(row.SeatRating),
			PriceCents:  row.PriceCents,
			Presale:     row.Presale,
			Release:     Release{ID: row.ReleaseID, Name: row.ReleaseName, Type: row.ReleaseType, PriceCents: row.PriceCents},
		})
	}
	return tickets, nil
}

// optionalText turns "" (no filter) into NULL for the queries.
func optionalText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// EventsOpeningSoon returns the published events with a sale window opening
// between from and to (inclusive), each with its layout.
func (r *Repository) EventsOpeningSoon(ctx context.Context, from, to time.Time) ([]UpcomingSale, error) {
	rows, err := r.q.ListEventsOpeningSoon(ctx, db.ListEventsOpeningSoonParams{FromTime: from, ToTime: to})
	if err != nil {
		return nil, fmt.Errorf("list events opening soon: %w", err)
	}
	sales := make([]UpcomingSale, 0, len(rows))
	for _, row := range rows {
		sales = append(sales, UpcomingSale{EventID: row.EventID, LayoutID: row.LayoutID})
	}
	return sales, nil
}

// intPtr converts a nullable smallint to a nullable int.
func intPtr(v *int16) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}
