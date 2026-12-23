package organizer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// The venues endpoints' answers (docs/api-design.md 6.5).
var (
	errVenueNotFound    = apperr.NotFound("venue_not_found", "No venue has that ID.")
	errCityNotFound     = apperr.NotFound("city_not_found", "No city has that ID.")
	errVenueNotEditable = apperr.Forbidden("venue_not_editable",
		"Only the organization that created this venue can change it.")
)

// errVenueExists is 409 venue_exists with the venue's ID (V1): the place is
// already there, use it.
func errVenueExists(venueID int64) error {
	return apperr.Conflict("venue_exists", "This venue already exists in that city: use it.").
		WithDetails(map[string]any{"venue_id": venueID})
}

// The venue fields' limits (6.5, decision 3).
const (
	maxVenueNameLen  = 200
	maxAddressLen    = 300
	maxPostalCodeLen = 20
	maxWebsiteLen    = 500
	maxCapacity      = 1_000_000
)

// Venue is a real place, shared by every organization (D5), as the API
// shows it.
type Venue struct {
	ID         int64     `json:"venue_id"`
	Name       string    `json:"name"`
	City       City      `json:"city"`
	Address    string    `json:"address"`
	PostalCode *string   `json:"postal_code"`
	Capacity   *int      `json:"capacity"`
	Website    *string   `json:"website"`
	Editable   bool      `json:"editable"` // created by the signed-in organization (V2)
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// City is the city a venue is in.
type City struct {
	ID      int64  `json:"city_id"`
	Name    string `json:"name"`
	Country string `json:"country"`
}

// venueDetails is what venues.venue_details holds (6.5, decision 3): fixed,
// checked fields. Keys the seed wrote that aren't here are ignored.
type venueDetails struct {
	Address    string  `json:"address"`
	PostalCode *string `json:"postal_code,omitempty"`
	Capacity   *int    `json:"capacity,omitempty"`
	Website    *string `json:"website,omitempty"`
}

// VenueInput is a new venue: every field, already trimmed by the handler.
type VenueInput struct {
	Name       string
	CityID     int64
	Address    string
	PostalCode *string
	Capacity   *int
	Website    *string
}

// VenuePatch is a change to a venue: nil fields stay as they are; for the
// optional details, Clear* removes the value.
type VenuePatch struct {
	Name            *string
	CityID          *int64
	Address         *string
	PostalCode      *string
	ClearPostalCode bool
	Capacity        *int
	ClearCapacity   bool
	Website         *string
	ClearWebsite    bool
}

// VenueQuery is GET /organizer/venues' filters and page.
type VenueQuery struct {
	Q      string // a part of the name; "" = any
	CityID int64  // 0 = any city
	Limit  int
	Cursor *venueCursor
}

// VenuePage is one page of venues.
type VenuePage struct {
	Venues     []Venue
	NextCursor string // "" on the last page
}

// Venues is the venues' rules: every organization lists and reads every
// venue, creates one only if the place isn't there yet (V1), and edits only
// the ones it created (V2).
type Venues struct {
	repo *Repository
}

// NewVenues returns the venues service.
func NewVenues(repo *Repository) *Venues {
	return &Venues{repo: repo}
}

// List returns a page of venues sorted by name, then ID.
func (v *Venues) List(ctx context.Context, orgID int64, q VenueQuery) (VenuePage, error) {
	venues, next, err := v.repo.listVenues(ctx, orgID, q)
	if err != nil {
		return VenuePage{}, err
	}
	page := VenuePage{Venues: venues}
	if next != nil {
		page.NextCursor = next.encode()
	}
	return page, nil
}

// Get returns one venue.
func (v *Venues) Get(ctx context.Context, orgID, venueID int64) (Venue, error) {
	venue, err := v.repo.venue(ctx, orgID, venueID)
	if errors.Is(err, errNoRow) {
		return Venue{}, errVenueNotFound
	}
	return venue, err
}

// Create adds a venue created by the organization. One with the same name
// (ignoring case and outer spaces) in the city → 409 venue_exists with its
// ID, also when another organization creates it at the same moment.
func (v *Venues) Create(ctx context.Context, orgID, userID int64, in VenueInput) (Venue, error) {
	if err := checkVenueInput(in); err != nil {
		return Venue{}, err
	}
	details := venueDetails{Address: in.Address, PostalCode: in.PostalCode, Capacity: in.Capacity, Website: in.Website}
	var venueID int64
	err := v.repo.inTx(ctx, func(tx *Repository) error {
		ok, err := tx.cityExists(ctx, in.CityID)
		if err != nil {
			return err
		}
		if !ok {
			return errCityNotFound
		}
		id, created, err := tx.insertVenue(ctx, orgID, userID, in.Name, in.CityID, details)
		if err != nil {
			return err
		}
		if !created {
			existing, err := tx.findVenueByName(ctx, in.CityID, in.Name)
			if err != nil {
				return err
			}
			return errVenueExists(existing)
		}
		venueID = id
		return nil
	})
	if err != nil {
		return Venue{}, err
	}
	return v.Get(ctx, orgID, venueID)
}

// Update changes a venue the organization created. Another organization's
// venue → 403 venue_not_editable (venues are shared, so it exists for them:
// 404 would be a lie); a rename onto an existing venue → 409 venue_exists.
func (v *Venues) Update(ctx context.Context, orgID, userID, venueID int64, p VenuePatch) (Venue, error) {
	err := v.repo.inTx(ctx, func(tx *Repository) error {
		cur, err := tx.lockVenue(ctx, venueID)
		if errors.Is(err, errNoRow) {
			return errVenueNotFound
		}
		if err != nil {
			return err
		}
		if cur.createdByOrg == nil || *cur.createdByOrg != orgID {
			return errVenueNotEditable
		}
		in := applyVenuePatch(cur, p)
		if err := checkVenueInput(in); err != nil {
			return err
		}
		if in.CityID != cur.cityID {
			ok, err := tx.cityExists(ctx, in.CityID)
			if err != nil {
				return err
			}
			if !ok {
				return errCityNotFound
			}
		}
		details := venueDetails{Address: in.Address, PostalCode: in.PostalCode, Capacity: in.Capacity, Website: in.Website}
		taken, err := tx.updateVenue(ctx, userID, venueID, in.Name, in.CityID, details)
		if err != nil {
			return err
		}
		if taken {
			existing, err := tx.findVenueByName(ctx, in.CityID, in.Name)
			if err != nil {
				return err
			}
			return errVenueExists(existing)
		}
		return nil
	})
	if err != nil {
		return Venue{}, err
	}
	return v.Get(ctx, orgID, venueID)
}

// lockedVenue is a venue read under its lock, for a change.
type lockedVenue struct {
	name         string
	cityID       int64
	details      venueDetails
	createdByOrg *int64
}

// applyVenuePatch is the venue after the patch.
func applyVenuePatch(cur lockedVenue, p VenuePatch) VenueInput {
	in := VenueInput{Name: cur.name, CityID: cur.cityID, Address: cur.details.Address,
		PostalCode: cur.details.PostalCode, Capacity: cur.details.Capacity, Website: cur.details.Website}
	if p.Name != nil {
		in.Name = *p.Name
	}
	if p.CityID != nil {
		in.CityID = *p.CityID
	}
	if p.Address != nil {
		in.Address = *p.Address
	}
	switch {
	case p.ClearPostalCode:
		in.PostalCode = nil
	case p.PostalCode != nil:
		in.PostalCode = p.PostalCode
	}
	switch {
	case p.ClearCapacity:
		in.Capacity = nil
	case p.Capacity != nil:
		in.Capacity = p.Capacity
	}
	switch {
	case p.ClearWebsite:
		in.Website = nil
	case p.Website != nil:
		in.Website = p.Website
	}
	return in
}

// checkVenueInput checks a whole venue (6.5, decision 3), in the service so
// no caller can store one that breaks the rules. Every problem comes back
// at once.
func checkVenueInput(in VenueInput) error {
	problems := map[string]string{}
	checkText(problems, "name", in.Name, maxVenueNameLen, true)
	if in.CityID <= 0 {
		problems["city_id"] = "must be a positive integer"
	}
	checkText(problems, "address", in.Address, maxAddressLen, true)
	if in.PostalCode != nil {
		checkText(problems, "postal_code", *in.PostalCode, maxPostalCodeLen, true)
	}
	if in.Capacity != nil && (*in.Capacity < 1 || *in.Capacity > maxCapacity) {
		problems["capacity"] = fmt.Sprintf("must be from 1 to %d", maxCapacity)
	}
	if in.Website != nil {
		if msg := checkWebsite(*in.Website); msg != "" {
			problems["website"] = msg
		}
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

// checkText checks a trimmed text field: not blank when required, at most
// max characters, no outer spaces (the handler trims them).
func checkText(problems map[string]string, field, s string, max int, required bool) {
	switch {
	case s != strings.TrimSpace(s):
		problems[field] = "must not start or end with spaces"
	case required && s == "":
		problems[field] = "is required"
	case !utf8.ValidString(s):
		problems[field] = "must be valid UTF-8"
	case hasControl(s):
		problems[field] = "must not contain control characters"
	case utf8.RuneCountInString(s) > max:
		problems[field] = fmt.Sprintf("must be at most %d characters", max)
	}
}

// checkWebsite says what is wrong with a website, or "": an absolute
// http:// or https:// URL with a host (6.5, decision 3).
func checkWebsite(s string) string {
	if len(s) > maxWebsiteLen {
		return fmt.Sprintf("must be at most %d characters", maxWebsiteLen)
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "must be an http:// or https:// URL"
	}
	return ""
}

// decodeVenueDetails reads venue_details; unreadable details read as empty
// (the seed's, or a future shape) rather than failing the request.
func decodeVenueDetails(b []byte) venueDetails {
	var d venueDetails
	_ = json.Unmarshal(b, &d)
	return d
}
