package organizer

import (
	"net/http"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

// The pickers' page sizes (artists and cities).
const (
	// DefaultPickerPageSize is the items per page without a limit.
	DefaultPickerPageSize = 20
	// MaxPickerPageSize is the largest limit accepted.
	MaxPickerPageSize = 100
)

var (
	pickerParams = []string{"q", "limit", "cursor"}
	teamParams   = []string{"q", "subcategory_id", "limit", "cursor"}
)

// LookupsHandler serves the pickers (6.6 E9, 6.9 G6): GET
// /organizer/subcategories, /organizer/artists, /organizer/cities and
// /organizer/teams, for any member.
type LookupsHandler struct {
	lookups *Lookups
}

// NewLookupsHandler returns the pickers' endpoints.
func NewLookupsHandler(lookups *Lookups) *LookupsHandler {
	return &LookupsHandler{lookups: lookups}
}

type subcategoriesResponse struct {
	Categories []SubcategoryGroup `json:"categories"`
}

type artistPageResponse struct {
	Artists    []ArtistItem `json:"artists"`
	NextCursor *string      `json:"next_cursor"`
}

type teamPageResponse struct {
	Teams      []TeamItem `json:"teams"`
	NextCursor *string    `json:"next_cursor"`
}

type cityPageResponse struct {
	Cities     []CityItem `json:"cities"`
	NextCursor *string    `json:"next_cursor"`
}

// Subcategories handles GET /api/v1/organizer/subcategories: every one,
// grouped by category.
func (h *LookupsHandler) Subcategories(w http.ResponseWriter, r *http.Request) {
	if err := readQuery(r, nil, nil).err(); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	groups, err := h.lookups.Subcategories(r.Context())
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, subcategoriesResponse{Categories: groups})
}

// Artists handles GET /api/v1/organizer/artists: by name, q a part of it.
func (h *LookupsHandler) Artists(w http.ResponseWriter, r *http.Request) {
	q, ok := nameQuery(w, r)
	if !ok {
		return
	}
	page, err := h.lookups.Artists(r.Context(), q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	resp := artistPageResponse{Artists: page.Artists}
	if page.NextCursor != "" {
		resp.NextCursor = &page.NextCursor
	}
	httpx.WriteJSON(w, r, http.StatusOK, resp)
}

// Cities handles GET /api/v1/organizer/cities: by name, q a part of it.
func (h *LookupsHandler) Cities(w http.ResponseWriter, r *http.Request) {
	q, ok := nameQuery(w, r)
	if !ok {
		return
	}
	page, err := h.lookups.Cities(r.Context(), q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	resp := cityPageResponse{Cities: page.Cities}
	if page.NextCursor != "" {
		resp.NextCursor = &page.NextCursor
	}
	httpx.WriteJSON(w, r, http.StatusOK, resp)
}

// Teams handles GET /api/v1/organizer/teams: by name, q a part of it,
// subcategory_id one subcategory's (6.9 G6).
func (h *LookupsHandler) Teams(w http.ResponseWriter, r *http.Request) {
	qr := readQuery(r, teamParams, nil)
	subcategory := qr.positiveID("subcategory_id")
	q, ok := readNameQuery(w, r, qr)
	if !ok {
		return
	}
	page, err := h.lookups.Teams(r.Context(), TeamQuery{NameQuery: q, SubcategoryID: subcategory})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	resp := teamPageResponse{Teams: page.Teams}
	if page.NextCursor != "" {
		resp.NextCursor = &page.NextCursor
	}
	httpx.WriteJSON(w, r, http.StatusOK, resp)
}

// nameQuery reads a picker's q, limit and cursor, or writes the error.
func nameQuery(w http.ResponseWriter, r *http.Request) (NameQuery, bool) {
	return readNameQuery(w, r, readQuery(r, pickerParams, nil))
}

// readNameQuery reads q, limit and cursor from qr, or writes the error
// for every problem qr collected (its own parameters' too).
func readNameQuery(w http.ResponseWriter, r *http.Request, qr *queryReader) (NameQuery, bool) {
	q := NameQuery{Q: qr.text("q"), Limit: qr.limit(DefaultPickerPageSize, MaxPickerPageSize)}
	if err := qr.err(); err != nil {
		httpx.WriteError(w, r, err)
		return NameQuery{}, false
	}
	if qr.has("cursor") {
		c, err := decodeNameCursor(r.URL.Query().Get("cursor"))
		if err != nil {
			httpx.WriteError(w, r, errInvalidCursor)
			return NameQuery{}, false
		}
		q.Cursor = c
	}
	return q, true
}
