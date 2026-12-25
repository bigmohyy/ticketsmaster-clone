package organizer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// nameCursor is where a page sorted by name ends (venues, artists,
// cities): the last row's sort key (its name, lowered and trimmed, as
// Postgres computed it) and ID. It is sent to the client as opaque base64
// JSON.
type nameCursor struct {
	Key string `json:"k"`
	ID  int64  `json:"i"`
}

// maxNameCursorLen bounds a cursor before decoding it: a name of 200
// characters (up to 800 bytes) in base64 JSON fits comfortably.
const maxNameCursorLen = 1500

func (c nameCursor) encode() string {
	b, _ := json.Marshal(c) // two plain fields: can't fail
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeNameCursor reads a cursor this API wrote; anything else is an
// error.
func decodeNameCursor(s string) (*nameCursor, error) {
	if len(s) > maxNameCursorLen {
		return nil, errors.New("cursor too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	var c nameCursor
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	// The key goes to Postgres: a NUL or invalid UTF-8 would be a 500.
	if c.ID <= 0 || dec.More() || !utf8.ValidString(c.Key) || hasControl(c.Key) {
		return nil, errors.New("bad cursor")
	}
	return &c, nil
}

// escapeLike escapes LIKE's wildcards ('%', '_') and its escape ('\'), so a
// q of "50%" means the text "50%".
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// listVenues returns up to q.Limit venues after q.Cursor, and the cursor of
// the next page (nil on the last). It reads one row more than the page to
// know whether another page follows.
func (r *Repository) listVenues(ctx context.Context, orgID int64, q VenueQuery) ([]Venue, *nameCursor, error) {
	p := db.ListVenuesParams{RowLimit: int32(q.Limit + 1)}
	if q.Q != "" {
		like := escapeLike(q.Q)
		p.Q = &like
	}
	if q.CityID > 0 {
		p.CityID = &q.CityID
	}
	if q.Cursor != nil {
		p.AfterKey, p.AfterID = &q.Cursor.Key, q.Cursor.ID
	}
	rows, err := r.q.ListVenues(ctx, p)
	if err != nil {
		return nil, nil, fmt.Errorf("list venues: %w", err)
	}
	var next *nameCursor
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[len(rows)-1]
		next = &nameCursor{Key: last.SortKey, ID: last.VenueID}
	}
	out := make([]Venue, len(rows))
	for i, row := range rows {
		out[i] = venueFrom(orgID, db.GetVenueRow{VenueID: row.VenueID, VenueName: row.VenueName, VenueDetails: row.VenueDetails,
			CreatedByOrg: row.CreatedByOrg, CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
			CityID: row.CityID, CityName: row.CityName, Country: row.Country})
	}
	return out, next, nil
}

func (r *Repository) venue(ctx context.Context, orgID, venueID int64) (Venue, error) {
	row, err := r.q.GetVenue(ctx, venueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Venue{}, errNoRow
	}
	if err != nil {
		return Venue{}, fmt.Errorf("get venue: %w", err)
	}
	return venueFrom(orgID, row), nil
}

// venueFrom is a venue as the signed-in organization sees it.
func venueFrom(orgID int64, row db.GetVenueRow) Venue {
	d := decodeVenueDetails(row.VenueDetails)
	return Venue{
		ID: row.VenueID, Name: row.VenueName,
		City:    City{ID: row.CityID, Name: row.CityName, Country: row.Country},
		Address: d.Address, PostalCode: d.PostalCode, Capacity: d.Capacity, Website: d.Website,
		Editable:  row.CreatedByOrg != nil && *row.CreatedByOrg == orgID,
		CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
}

func (r *Repository) lockVenue(ctx context.Context, venueID int64) (lockedVenue, error) {
	row, err := r.q.LockVenue(ctx, venueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedVenue{}, errNoRow
	}
	if err != nil {
		return lockedVenue{}, fmt.Errorf("lock venue: %w", err)
	}
	return lockedVenue{name: row.VenueName, cityID: row.CityID,
		details: decodeVenueDetails(row.VenueDetails), createdByOrg: row.CreatedByOrg}, nil
}

func (r *Repository) cityExists(ctx context.Context, cityID int64) (bool, error) {
	ok, err := r.q.CityExists(ctx, cityID)
	if err != nil {
		return false, fmt.Errorf("check city: %w", err)
	}
	return ok, nil
}

// insertVenue creates a venue; created is false when one with the same
// name was already in the city (InsertVenue's ON CONFLICT DO NOTHING).
func (r *Repository) insertVenue(ctx context.Context, orgID, userID int64, name string, cityID int64, d venueDetails) (id int64, created bool, err error) {
	details, err := json.Marshal(d)
	if err != nil {
		return 0, false, fmt.Errorf("encode venue details: %w", err)
	}
	id, err = r.q.InsertVenue(ctx, db.InsertVenueParams{VenueName: name, CityID: cityID, VenueDetails: details,
		OrgID: &orgID, UserID: &userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("insert venue: %w", err)
	}
	return id, true, nil
}

func (r *Repository) findVenueByName(ctx context.Context, cityID int64, name string) (int64, error) {
	id, err := r.q.FindVenueByName(ctx, db.FindVenueByNameParams{CityID: cityID, VenueName: name})
	if err != nil {
		return 0, fmt.Errorf("find venue by name: %w", err)
	}
	return id, nil
}

// updateVenue saves a venue's fields; taken is true (and nothing changed)
// when the new name is another venue's in the city. It runs in a savepoint,
// so the transaction can go on to look that venue up.
func (r *Repository) updateVenue(ctx context.Context, userID, venueID int64, name string, cityID int64, d venueDetails) (taken bool, err error) {
	details, err := json.Marshal(d)
	if err != nil {
		return false, fmt.Errorf("encode venue details: %w", err)
	}
	err = r.inTx(ctx, func(tx *Repository) error {
		return tx.q.UpdateVenue(ctx, db.UpdateVenueParams{VenueName: name, CityID: cityID, VenueDetails: details,
			UserID: &userID, VenueID: venueID})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("update venue: %w", err)
	}
	return false, nil
}
