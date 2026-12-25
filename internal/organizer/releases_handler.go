package organizer

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

// MaxAssignmentBody is the largest seat assignment body accepted (R3):
// 20,000 seat IDs of up to 19 digits each, with their commas, are under
// 400 KiB.
const MaxAssignmentBody = 512 << 10

var errInvalidReleaseID = apperr.Invalid("invalid_release_id", "release_id must be a positive integer.")

// ReleasesHandler serves the organizer's releases and seat assignment
// (6.7): any member reads; managers and owners create, change, delete and
// assign (the routes' auth.RequireRole). The service decides from the
// member's role whether presale codes are shown (R9).
type ReleasesHandler struct {
	releases *Releases
}

// NewReleasesHandler returns the releases endpoints.
func NewReleasesHandler(releases *Releases) *ReleasesHandler {
	return &ReleasesHandler{releases: releases}
}

type releaseResponse struct {
	Release Release `json:"release"`
}

type releasesResponse struct {
	Releases []Release `json:"releases"`
}

type assignmentResponse struct {
	Tickets AssignmentResult `json:"tickets"`
}

// List handles GET /api/v1/organizer/events/{event_id}/releases: the
// event's releases, oldest first, unpaged (at most maxEventReleases).
func (h *ReleasesHandler) List(w http.ResponseWriter, r *http.Request) {
	o, eventID, ok := organizerAndID(w, r, "event_id", errInvalidEventID)
	if !ok {
		return
	}
	if r.URL.RawQuery != "" {
		httpx.WriteError(w, r, apperr.Invalid("invalid_query", "This list takes no query parameters."))
		return
	}
	list, err := h.releases.List(r.Context(), o.OrgID, eventID, o.Role)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, releasesResponse{Releases: list})
}

// Get handles GET /api/v1/organizer/releases/{release_id}.
func (h *ReleasesHandler) Get(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "release_id", errInvalidReleaseID)
	if !ok {
		return
	}
	rel, err := h.releases.Get(r.Context(), o.OrgID, id, o.Role)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, releaseResponse{Release: rel})
}

// createReleaseRequest is POST /organizer/events/{event_id}/releases' body.
type createReleaseRequest struct {
	Name        string           `json:"name"`
	Type        optional[string] `json:"type"` // absent is standard; "" and null are refused
	PriceCents  *int64           `json:"price_cents"`
	PerFanLimit *int             `json:"per_fan_limit"` // absent or null: none
}

// Validate trims the name, requires a price and refuses a null type; the
// rules are the service's (which refuses "").
func (r *createReleaseRequest) Validate() error {
	r.Name = strings.TrimSpace(r.Name)
	bad := map[string]string{}
	if r.PriceCents == nil {
		bad["price_cents"] = "is required"
	}
	if r.Type.isNull() {
		bad["type"] = "must not be null"
	}
	if len(bad) > 0 {
		return apperr.InvalidFields(bad)
	}
	return nil
}

// Create handles POST /api/v1/organizer/events/{event_id}/releases: 201
// and the new release.
func (h *ReleasesHandler) Create(w http.ResponseWriter, r *http.Request) {
	o, eventID, ok := organizerAndID(w, r, "event_id", errInvalidEventID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSON[createReleaseRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	rel, err := h.releases.Create(r.Context(), o.OrgID, o.UserID, eventID,
		ReleaseInput{Name: req.Name, Type: req.Type.ptr(), PriceCents: *req.PriceCents, PerFanLimit: req.PerFanLimit}, o.Role)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusCreated, releaseResponse{Release: rel})
}

// updateReleaseRequest is PATCH /organizer/releases/{release_id}'s body:
// absent fields stay as they are; null is refused, except per_fan_limit's,
// which clears it (F1).
type updateReleaseRequest struct {
	Name        optional[string] `json:"name"`
	Type        optional[string] `json:"type"`
	PriceCents  optional[int64]  `json:"price_cents"`
	PerFanLimit optional[int]    `json:"per_fan_limit"`
}

// perFanLimitChange is the body's per_fan_limit as the service takes it:
// nil when absent, a change to the value or to none (null) otherwise.
func (r *updateReleaseRequest) perFanLimitChange() *PerFanLimitChange {
	if !r.PerFanLimit.isSet() {
		return nil
	}
	return &PerFanLimitChange{To: r.PerFanLimit.ptr()}
}

// Validate refuses null (but per_fan_limit's) and an empty change, and
// trims the name.
func (r *updateReleaseRequest) Validate() error {
	bad := map[string]string{}
	set := r.PerFanLimit.isSet()
	for name, f := range map[string]interface {
		isSet() bool
		isNull() bool
	}{"name": r.Name, "type": r.Type, "price_cents": r.PriceCents} {
		set = set || f.isSet()
		if f.isNull() {
			bad[name] = "must not be null"
		}
	}
	if len(bad) > 0 {
		return apperr.InvalidFields(bad)
	}
	if !set {
		return apperr.InvalidFields(map[string]string{"body": "changes nothing: give at least one field"})
	}
	if r.Name.Set {
		r.Name.Value = strings.TrimSpace(r.Name.Value)
	}
	return nil
}

// Update handles PATCH /api/v1/organizer/releases/{release_id}.
func (h *ReleasesHandler) Update(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "release_id", errInvalidReleaseID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSON[updateReleaseRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	rel, err := h.releases.Update(r.Context(), o.OrgID, o.UserID, id,
		ReleasePatch{Name: req.Name.ptr(), Type: req.Type.ptr(), PriceCents: req.PriceCents.ptr(),
			PerFanLimit: req.perFanLimitChange()}, o.Role)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, releaseResponse{Release: rel})
}

// Delete handles DELETE /api/v1/organizer/releases/{release_id}: 204 when
// none of its tickets is held or sold (D12).
func (h *ReleasesHandler) Delete(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "release_id", errInvalidReleaseID)
	if !ok {
		return
	}
	if err := h.releases.Delete(r.Context(), o.OrgID, id); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// assignRequest is POST /organizer/releases/{release_id}/tickets' body.
type assignRequest struct {
	SeatIDs    []int64 `json:"seat_ids"`
	SectionIDs []int64 `json:"section_ids"`
}

// Validate checks the assignment's shape (D11, R3): something to assign,
// IDs positive and not repeated, at most maxAssignmentSeats seat IDs and
// maxAssignmentSections sections. The seats' total, sections included, is
// the service's (it needs the layout).
func (r *assignRequest) Validate() error {
	bad := problems{}
	if len(r.SeatIDs) == 0 && len(r.SectionIDs) == 0 {
		bad.add("seat_ids", "give seat_ids, section_ids or both")
	}
	checkIDList(bad, "seat_ids", r.SeatIDs, maxAssignmentSeats)
	checkIDList(bad, "section_ids", r.SectionIDs, maxAssignmentSections)
	if len(bad) > 0 {
		return apperr.InvalidFields(bad)
	}
	return nil
}

func checkIDList(bad problems, field string, ids []int64, max int) {
	if len(ids) > max {
		bad.add(field, fmt.Sprintf("must have at most %d IDs", max))
		return
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 {
			bad.add(field, "must be positive integers")
			return
		}
		if seen[id] {
			bad.add(field, "must not repeat an ID")
			return
		}
		seen[id] = true
	}
}

// Assign handles POST /api/v1/organizer/releases/{release_id}/tickets: the
// seats go in the release, all or nothing (D11); 200 with the counts (R5).
func (h *ReleasesHandler) Assign(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "release_id", errInvalidReleaseID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSONMax[assignRequest](w, r, MaxAssignmentBody)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	res, err := h.releases.Assign(r.Context(), o.OrgID, id, Assignment{SeatIDs: req.SeatIDs, SectionIDs: req.SectionIDs})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, assignmentResponse{Tickets: res})
}
