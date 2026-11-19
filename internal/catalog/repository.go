package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// errEventNotFound is returned both for an event that doesn't exist and for
// a draft, so a fan can't tell the two apart.
var errEventNotFound = apperr.NotFound("event_not_found", "This event doesn't exist")

// Repository reads catalog data. It runs sqlc's queries and converts their
// rows into this package's own types, so nothing above it sees sqlc or pgx.
type Repository struct {
	q *db.Queries
}

// The service depends on the EventReader interface, not on *Repository.
// This line makes the compiler check that *Repository still satisfies it.
var _ EventReader = (*Repository)(nil)

// NewRepository returns a Repository that runs its queries on dbtx: the
// connection pool, or a transaction.
func NewRepository(dbtx db.DBTX) *Repository {
	return &Repository{q: db.New(dbtx)}
}

// EventData loads everything the event page needs. A missing event returns
// an apperr NotFound error; drafts are returned like any other event.
func (r *Repository) EventData(ctx context.Context, eventID int64) (EventData, error) {
	row, err := r.q.GetEventPage(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return EventData{}, errEventNotFound
	}
	if err != nil {
		return EventData{}, fmt.Errorf("get event %d: %w", eventID, err)
	}

	performers, err := r.q.ListEventPerformers(ctx, eventID)
	if err != nil {
		return EventData{}, fmt.Errorf("list performers of event %d: %w", eventID, err)
	}
	matches, err := r.q.ListEventMatches(ctx, eventID)
	if err != nil {
		return EventData{}, fmt.Errorf("list matches of event %d: %w", eventID, err)
	}
	stock, err := r.q.ListEventReleaseStock(ctx, eventID)
	if err != nil {
		return EventData{}, fmt.Errorf("list release stock of event %d: %w", eventID, err)
	}
	windows, err := r.q.ListEventSaleWindows(ctx, eventID)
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
		Windows:    make([]SaleWindow, 0, len(windows)),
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
		})
	}
	for _, w := range windows {
		data.Windows = append(data.Windows, SaleWindow{
			ReleaseID: w.ReleaseID,
			StartsAt:  w.StartsAt.UTC(),
			EndsAt:    w.EndsAt.UTC(),
			IsPresale: w.IsPresale,
		})
	}
	return data, nil
}
