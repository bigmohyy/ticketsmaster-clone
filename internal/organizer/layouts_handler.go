package organizer

import (
	"net/http"
	"strings"

	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

// MaxLayoutBody is the largest layout body accepted (D7, ~2 MiB): enough
// for 100,000 seats given as row ranges.
const MaxLayoutBody = 2 << 20

// LayoutsHandler serves the organizer's layouts (6.5): any member reads;
// managers and owners create, change and delete (the routes'
// auth.RequireRole).
type LayoutsHandler struct {
	layouts *Layouts
}

// NewLayoutsHandler returns the layouts endpoints.
func NewLayoutsHandler(layouts *Layouts) *LayoutsHandler {
	return &LayoutsHandler{layouts: layouts}
}

type layoutListResponse struct {
	Layouts []LayoutSummary `json:"layouts"`
}

type layoutResponse struct {
	Layout any `json:"layout"`
}

func newOrgLayoutResponse(l catalog.Layout) layoutResponse {
	return layoutResponse{Layout: catalog.LayoutBody(l)}
}

// ListForVenue handles GET /api/v1/organizer/venues/{venue_id}/layouts:
// the organization's layouts at the venue.
func (h *LayoutsHandler) ListForVenue(w http.ResponseWriter, r *http.Request) {
	o, venueID, ok := organizerAndID(w, r, "venue_id", errInvalidVenueID)
	if !ok {
		return
	}
	list, err := h.layouts.ListForVenue(r.Context(), o.OrgID, venueID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, layoutListResponse{Layouts: list})
}

// Get handles GET /api/v1/organizer/layouts/{layout_id}: one of the
// organization's layouts with every seat, in the public layout's shape.
func (h *LayoutsHandler) Get(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "layout_id", errInvalidLayoutID)
	if !ok {
		return
	}
	l, err := h.layouts.Get(r.Context(), o.OrgID, id)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newOrgLayoutResponse(l))
}

// createLayoutRequest is POST /organizer/venues/{venue_id}/layouts' body.
type createLayoutRequest struct {
	Name      string         `json:"name"`
	ImagePath string         `json:"image_path"`
	Sections  []SectionInput `json:"sections"`
}

// Validate trims the text fields; the rules are the service's.
func (r *createLayoutRequest) Validate() error {
	r.Name, r.ImagePath = strings.TrimSpace(r.Name), strings.TrimSpace(r.ImagePath)
	trimSections(r.Sections)
	return nil
}

// Create handles POST /api/v1/organizer/venues/{venue_id}/layouts: 201 and
// the layout with its seats.
func (h *LayoutsHandler) Create(w http.ResponseWriter, r *http.Request) {
	o, venueID, ok := organizerAndID(w, r, "venue_id", errInvalidVenueID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSONMax[createLayoutRequest](w, r, MaxLayoutBody)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	l, err := h.layouts.Create(r.Context(), o.OrgID, o.UserID, venueID,
		LayoutInput{Name: req.Name, ImagePath: req.ImagePath, Sections: req.Sections})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusCreated, newOrgLayoutResponse(l))
}

// updateLayoutRequest is PATCH /organizer/layouts/{layout_id}'s body.
type updateLayoutRequest struct {
	Name      *string `json:"name"`
	ImagePath *string `json:"image_path"`
}

// Validate trims the fields and refuses an empty change.
func (r *updateLayoutRequest) Validate() error {
	r.Name, r.ImagePath = trimPtr(r.Name), trimPtr(r.ImagePath)
	if r.Name == nil && r.ImagePath == nil {
		return apperr.InvalidFields(map[string]string{"body": "changes nothing: give name or image_path"})
	}
	return nil
}

// Update handles PATCH /api/v1/organizer/layouts/{layout_id}: the name and
// image, at any time.
func (h *LayoutsHandler) Update(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "layout_id", errInvalidLayoutID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSON[updateLayoutRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	l, err := h.layouts.Update(r.Context(), o.OrgID, o.UserID, id, LayoutPatch{Name: req.Name, ImagePath: req.ImagePath})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newOrgLayoutResponse(l))
}

// replaceSectionsRequest is PUT /organizer/layouts/{layout_id}/sections'
// body: the new sections, as in creation.
type replaceSectionsRequest struct {
	Sections []SectionInput `json:"sections"`
}

// Validate trims the text fields; the rules are the service's.
func (r *replaceSectionsRequest) Validate() error {
	trimSections(r.Sections)
	return nil
}

// ReplaceSections handles PUT /api/v1/organizer/layouts/{layout_id}/sections:
// every section and seat replaced (6.5, decision 4); 409
// layout_has_tickets once an event using it has a ticket.
func (h *LayoutsHandler) ReplaceSections(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "layout_id", errInvalidLayoutID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSONMax[replaceSectionsRequest](w, r, MaxLayoutBody)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	l, err := h.layouts.ReplaceSections(r.Context(), o.OrgID, o.UserID, id, req.Sections)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newOrgLayoutResponse(l))
}

// Delete handles DELETE /api/v1/organizer/layouts/{layout_id}: 204; 409
// layout_in_use while an event uses it.
func (h *LayoutsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "layout_id", errInvalidLayoutID)
	if !ok {
		return
	}
	if err := h.layouts.Delete(r.Context(), o.OrgID, id); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// trimSections trims every name, row label and seat number in place.
func trimSections(sections []SectionInput) {
	for i := range sections {
		s := &sections[i]
		s.Name = strings.TrimSpace(s.Name)
		for j := range s.Rows {
			s.Rows[j].Row = strings.TrimSpace(s.Rows[j].Row)
		}
		for j := range s.Seats {
			s.Seats[j].Row = strings.TrimSpace(s.Seats[j].Row)
			s.Seats[j].Number = strings.TrimSpace(s.Seats[j].Number)
		}
	}
}
