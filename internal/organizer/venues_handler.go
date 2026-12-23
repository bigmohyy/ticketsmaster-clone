package organizer

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

// The venue list's page sizes.
const (
	// DefaultVenuePageSize is the venues per page without a limit.
	DefaultVenuePageSize = 20
	// MaxVenuePageSize is the largest limit accepted.
	MaxVenuePageSize = 100
	// maxVenueQueryLen bounds q, a part of a venue's name.
	maxVenueQueryLen = 100
)

var (
	errInvalidVenueID  = apperr.Invalid("invalid_venue_id", "venue_id must be a positive integer.")
	errInvalidLayoutID = apperr.Invalid("invalid_layout_id", "layout_id must be a positive integer.")
	errInvalidCursor   = apperr.Invalid("invalid_cursor", "The cursor isn't one this API gave out.")
	venueListParams    = []string{"q", "city_id", "limit", "cursor"}
)

// VenuesHandler serves /api/v1/organizer/venues (6.5): any member lists and
// reads every venue; managers and owners create and edit (the routes'
// auth.RequireRole).
type VenuesHandler struct {
	venues *Venues
}

// NewVenuesHandler returns the venues endpoints.
func NewVenuesHandler(venues *Venues) *VenuesHandler {
	return &VenuesHandler{venues: venues}
}

type venueResponse struct {
	Venue Venue `json:"venue"`
}

type venuePageResponse struct {
	Venues     []Venue `json:"venues"`
	NextCursor *string `json:"next_cursor"`
}

// List handles GET /api/v1/organizer/venues: every venue, by name, filtered
// by q (a part of the name) and city_id (6.5, decision 2).
func (h *VenuesHandler) List(w http.ResponseWriter, r *http.Request) {
	o, ok := auth.OrganizerFrom(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	q, ok := venueQuery(w, r)
	if !ok {
		return
	}
	page, err := h.venues.List(r.Context(), o.OrgID, q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	resp := venuePageResponse{Venues: page.Venues}
	if page.NextCursor != "" {
		resp.NextCursor = &page.NextCursor
	}
	httpx.WriteJSON(w, r, http.StatusOK, resp)
}

// venueQuery reads the list's parameters, or writes the error: unknown or
// repeated parameters, a bad limit, city_id or q, a bad cursor.
func venueQuery(w http.ResponseWriter, r *http.Request) (VenueQuery, bool) {
	problems := map[string]string{}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		problems["query"] = "is not a valid query string"
	}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		switch {
		case !slices.Contains(venueListParams, name):
			if len(problems) < maxReportedProblems {
				problems[name] = "is not a recognised parameter"
			}
		case len(values[name]) > 1:
			problems[name] = "must be given only once"
		}
	}
	q := VenueQuery{Limit: DefaultVenuePageSize, Q: strings.TrimSpace(values.Get("q"))}
	switch {
	case !values.Has("q"):
	case q.Q == "" || len([]rune(q.Q)) > maxVenueQueryLen:
		problems["q"] = "must be from 1 to 100 characters"
	case !utf8.ValidString(q.Q) || hasControl(q.Q):
		// It goes to Postgres: a NUL or invalid UTF-8 would be a 500.
		problems["q"] = "must be valid UTF-8 without control characters"
	}
	if values.Has("city_id") {
		n, err := strconv.ParseInt(values.Get("city_id"), 10, 64)
		if err != nil || n <= 0 {
			problems["city_id"] = "must be a positive integer"
		}
		q.CityID = n
	}
	if values.Has("limit") {
		n, err := strconv.Atoi(values.Get("limit"))
		if err != nil || n < 1 || n > MaxVenuePageSize {
			problems["limit"] = "must be a whole number from 1 to " + strconv.Itoa(MaxVenuePageSize)
		}
		q.Limit = n
	}
	if len(problems) > 0 {
		e := apperr.Invalid("invalid_query", "One or more query parameters are invalid.")
		e.Fields = problems
		httpx.WriteError(w, r, e)
		return VenueQuery{}, false
	}
	if values.Has("cursor") {
		c, err := decodeVenueCursor(values.Get("cursor"))
		if err != nil {
			httpx.WriteError(w, r, errInvalidCursor)
			return VenueQuery{}, false
		}
		q.Cursor = c
	}
	return q, true
}

// Get handles GET /api/v1/organizer/venues/{venue_id}.
func (h *VenuesHandler) Get(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "venue_id", errInvalidVenueID)
	if !ok {
		return
	}
	v, err := h.venues.Get(r.Context(), o.OrgID, id)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, venueResponse{Venue: v})
}

// createVenueRequest is POST /organizer/venues' body.
type createVenueRequest struct {
	Name       string  `json:"name"`
	CityID     int64   `json:"city_id"`
	Address    string  `json:"address"`
	PostalCode *string `json:"postal_code"`
	Capacity   *int    `json:"capacity"`
	Website    *string `json:"website"`
}

// Validate trims the text fields; the rules are the service's
// (checkVenueInput), so every problem comes back in one answer.
func (r *createVenueRequest) Validate() error {
	r.Name, r.Address = strings.TrimSpace(r.Name), strings.TrimSpace(r.Address)
	r.PostalCode, r.Website = trimPtr(r.PostalCode), trimPtr(r.Website)
	return nil
}

// Create handles POST /api/v1/organizer/venues: 201 and the venue; 409
// venue_exists with its venue_id when the place is already there.
func (h *VenuesHandler) Create(w http.ResponseWriter, r *http.Request) {
	o, ok := auth.OrganizerFrom(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	req, err := httpx.DecodeJSON[createVenueRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	v, err := h.venues.Create(r.Context(), o.OrgID, o.UserID, VenueInput{Name: req.Name, CityID: req.CityID,
		Address: req.Address, PostalCode: req.PostalCode, Capacity: req.Capacity, Website: req.Website})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusCreated, venueResponse{Venue: v})
}

// updateVenueRequest is PATCH /organizer/venues/{venue_id}'s body: absent
// fields stay; null clears an optional one (postal_code, capacity,
// website) and is refused for a required one.
type updateVenueRequest struct {
	Name       optional[string] `json:"name"`
	CityID     optional[int64]  `json:"city_id"`
	Address    optional[string] `json:"address"`
	PostalCode optional[string] `json:"postal_code"`
	Capacity   optional[int]    `json:"capacity"`
	Website    optional[string] `json:"website"`
}

// Validate refuses null for the required fields and an empty body.
func (r *updateVenueRequest) Validate() error {
	problems := map[string]string{}
	for field, o := range map[string]interface{ isNull() bool }{"name": r.Name, "city_id": r.CityID, "address": r.Address} {
		if o.isNull() {
			problems[field] = "can't be null"
		}
	}
	if !r.Name.Set && !r.CityID.Set && !r.Address.Set && !r.PostalCode.Set && !r.Capacity.Set && !r.Website.Set {
		problems["body"] = "changes nothing: give at least one field"
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

func (r *updateVenueRequest) patch() VenuePatch {
	var p VenuePatch
	if r.Name.Set {
		s := strings.TrimSpace(r.Name.Value)
		p.Name = &s
	}
	if r.CityID.Set {
		p.CityID = &r.CityID.Value
	}
	if r.Address.Set {
		s := strings.TrimSpace(r.Address.Value)
		p.Address = &s
	}
	p.PostalCode, p.ClearPostalCode = r.PostalCode.ptr(), r.PostalCode.Null
	if p.PostalCode != nil {
		p.PostalCode = trimPtr(p.PostalCode)
	}
	p.Capacity, p.ClearCapacity = r.Capacity.ptr(), r.Capacity.Null
	p.Website, p.ClearWebsite = r.Website.ptr(), r.Website.Null
	if p.Website != nil {
		p.Website = trimPtr(p.Website)
	}
	return p
}

// Update handles PATCH /api/v1/organizer/venues/{venue_id}: 200 and the
// venue; 403 venue_not_editable for a venue another organization created.
func (h *VenuesHandler) Update(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "venue_id", errInvalidVenueID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSON[updateVenueRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	v, err := h.venues.Update(r.Context(), o.OrgID, o.UserID, id, req.patch())
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, venueResponse{Venue: v})
}

// organizerAndID reads the organizer and an ID in the path, or writes the
// error.
func organizerAndID(w http.ResponseWriter, r *http.Request, name string, invalid error) (auth.Organizer, int64, bool) {
	o, ok := auth.OrganizerFrom(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return auth.Organizer{}, 0, false
	}
	id, err := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, r, invalid)
		return auth.Organizer{}, 0, false
	}
	return o, id, true
}

func trimPtr(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	return &t
}

// optional is a PATCH field: Set when the body names it, Null when it is
// null, Value otherwise.
type optional[T any] struct {
	Set   bool
	Null  bool
	Value T
}

// UnmarshalJSON runs only for a field the body names.
func (o *optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Null = true
		return nil
	}
	return json.Unmarshal(b, &o.Value)
}

func (o optional[T]) isNull() bool { return o.Null }

// ptr is the value, or nil when absent or null.
func (o optional[T]) ptr() *T {
	if !o.Set || o.Null {
		return nil
	}
	v := o.Value
	return &v
}
