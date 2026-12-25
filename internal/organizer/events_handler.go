package organizer

import (
	"net/http"
	"strings"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

// The event list's page sizes.
const (
	// DefaultEventPageSize is the events per page without a limit.
	DefaultEventPageSize = 20
	// MaxEventPageSize is the largest limit accepted.
	MaxEventPageSize = 100
)

var (
	errInvalidEventID = apperr.Invalid("invalid_event_id", "event_id must be a positive integer.")
	eventListParams   = []string{"status", "q", "when", "sort", "limit", "cursor"}
)

// EventsHandler serves /api/v1/organizer/events (6.6): any member lists and
// reads the organization's events; managers and owners create, change and
// delete them (the routes' auth.RequireRole).
type EventsHandler struct {
	events *Events
}

// NewEventsHandler returns the events endpoints.
func NewEventsHandler(events *Events) *EventsHandler {
	return &EventsHandler{events: events}
}

type eventResponse struct {
	Event Event `json:"event"`
}

type eventPageResponse struct {
	Events     []Event `json:"events"`
	NextCursor *string `json:"next_cursor"`
}

// List handles GET /api/v1/organizer/events: the organization's events,
// drafts included, filtered by status (repeatable), q (a part of the name)
// and when (upcoming by default: until the event ends), soonest first
// (latest first for when=past) unless sort says otherwise (E6).
func (h *EventsHandler) List(w http.ResponseWriter, r *http.Request) {
	o, ok := auth.OrganizerFrom(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	qr := readQuery(r, eventListParams, []string{"status"})
	q := EventQuery{
		Statuses: qr.allOf("status", eventStatuses),
		Q:        qr.text("q"),
		When:     qr.oneOf("when", eventWhenUpcoming, []string{eventWhenUpcoming, eventWhenPast, eventWhenAll}),
		Limit:    qr.limit(DefaultEventPageSize, MaxEventPageSize),
	}
	q.Latest = q.When == eventWhenPast
	if qr.has("sort") {
		q.Latest = qr.oneOf("sort", eventSortSoonest, []string{eventSortSoonest, eventSortLatest}) == eventSortLatest
	}
	if err := qr.err(); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	if qr.has("cursor") {
		c, err := decodeEventCursor(r.URL.Query().Get("cursor"))
		if err != nil {
			httpx.WriteError(w, r, errInvalidCursor)
			return
		}
		q.Cursor = c
	}
	page, err := h.events.List(r.Context(), o.OrgID, q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	resp := eventPageResponse{Events: page.Events}
	if page.NextCursor != "" {
		resp.NextCursor = &page.NextCursor
	}
	httpx.WriteJSON(w, r, http.StatusOK, resp)
}

// Get handles GET /api/v1/organizer/events/{event_id}.
func (h *EventsHandler) Get(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "event_id", errInvalidEventID)
	if !ok {
		return
	}
	ev, err := h.events.Get(r.Context(), o.OrgID, id)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, eventResponse{Event: ev})
}

// createEventRequest is POST /organizer/events' body.
type createEventRequest struct {
	Name          string     `json:"name"`
	LayoutID      int64      `json:"layout_id"`
	SubcategoryID int64      `json:"subcategory_id"`
	StartsAt      *time.Time `json:"starts_at"`
	EndsAt        *time.Time `json:"ends_at"`
	TicketLimit   int        `json:"ticket_limit"`
	HighDemand    bool       `json:"high_demand"`
	ArtistIDs     []int64    `json:"artist_ids"`
}

// Validate trims the name and checks the IDs and times are there; the
// rules are the service's.
func (r *createEventRequest) Validate() error {
	r.Name = strings.TrimSpace(r.Name)
	bad := map[string]string{}
	if r.LayoutID <= 0 {
		bad["layout_id"] = "is required: a positive integer"
	}
	if r.SubcategoryID <= 0 {
		bad["subcategory_id"] = "is required: a positive integer"
	}
	if r.StartsAt == nil {
		bad["starts_at"] = "is required"
	}
	if r.EndsAt == nil {
		bad["ends_at"] = "is required"
	}
	if len(bad) > 0 {
		return apperr.InvalidFields(bad)
	}
	return nil
}

// Create handles POST /api/v1/organizer/events: 201 and the new draft.
func (h *EventsHandler) Create(w http.ResponseWriter, r *http.Request) {
	o, ok := auth.OrganizerFrom(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	req, err := httpx.DecodeJSON[createEventRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	ev, err := h.events.Create(r.Context(), o.OrgID, o.UserID, EventInput{
		Name: req.Name, LayoutID: req.LayoutID, SubcategoryID: req.SubcategoryID,
		StartsAt: *req.StartsAt, EndsAt: *req.EndsAt, TicketLimit: req.TicketLimit,
		HighDemand: req.HighDemand, ArtistIDs: req.ArtistIDs,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusCreated, eventResponse{Event: ev})
}

// updateEventRequest is PATCH /organizer/events/{event_id}'s body: absent
// fields stay as they are; null is refused for every field (none is
// optional); artist_ids replaces the whole list ([] removes every artist).
// shift_matches is an instruction, not a field: with a new starts_at,
// every match moves with the event (6.9); alone it changes nothing.
type updateEventRequest struct {
	Name          optional[string]    `json:"name"`
	LayoutID      optional[int64]     `json:"layout_id"`
	SubcategoryID optional[int64]     `json:"subcategory_id"`
	StartsAt      optional[time.Time] `json:"starts_at"`
	EndsAt        optional[time.Time] `json:"ends_at"`
	TicketLimit   optional[int]       `json:"ticket_limit"`
	HighDemand    optional[bool]      `json:"high_demand"`
	ArtistIDs     optional[[]int64]   `json:"artist_ids"`
	ShiftMatches  optional[bool]      `json:"shift_matches"`
}

// Validate refuses null, bad IDs and an empty change, and trims the name.
func (r *updateEventRequest) Validate() error {
	bad := map[string]string{}
	set := false
	for name, f := range map[string]interface {
		isSet() bool
		isNull() bool
	}{
		"name": r.Name, "layout_id": r.LayoutID, "subcategory_id": r.SubcategoryID, "starts_at": r.StartsAt,
		"ends_at": r.EndsAt, "ticket_limit": r.TicketLimit, "high_demand": r.HighDemand, "artist_ids": r.ArtistIDs,
	} {
		set = set || f.isSet()
		if f.isNull() {
			bad[name] = "must not be null"
		}
	}
	if r.ShiftMatches.Null {
		bad["shift_matches"] = "must not be null"
	}
	if v := r.LayoutID.ptr(); v != nil && *v <= 0 {
		bad["layout_id"] = "must be a positive integer"
	}
	if v := r.SubcategoryID.ptr(); v != nil && *v <= 0 {
		bad["subcategory_id"] = "must be a positive integer"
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
	if r.ArtistIDs.Set && r.ArtistIDs.Value == nil {
		r.ArtistIDs.Value = []int64{}
	}
	return nil
}

// Update handles PATCH /api/v1/organizer/events/{event_id}: the fields its
// status allows (6.6).
func (h *EventsHandler) Update(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "event_id", errInvalidEventID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSON[updateEventRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	ev, err := h.events.Update(r.Context(), o.OrgID, o.UserID, id, EventPatch{
		Name: req.Name.ptr(), LayoutID: req.LayoutID.ptr(), SubcategoryID: req.SubcategoryID.ptr(),
		StartsAt: req.StartsAt.ptr(), EndsAt: req.EndsAt.ptr(), TicketLimit: req.TicketLimit.ptr(),
		HighDemand: req.HighDemand.ptr(), ArtistIDs: req.ArtistIDs.ptr(),
		ShiftMatches: req.ShiftMatches.Value,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, eventResponse{Event: ev})
}

// Delete handles DELETE /api/v1/organizer/events/{event_id}: 204 for a
// draft with no tickets and no history (E8).
func (h *EventsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "event_id", errInvalidEventID)
	if !ok {
		return
	}
	if err := h.events.Delete(r.Context(), o.OrgID, id); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Publish handles POST /api/v1/organizer/events/{event_id}/publish: 200
// and the event (6.8 P2; already published: no change).
func (h *EventsHandler) Publish(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "event_id", errInvalidEventID)
	if !ok {
		return
	}
	e, err := h.events.Publish(r.Context(), o.OrgID, o.UserID, id)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, eventResponse{Event: e})
}

// Unpublish handles POST /api/v1/organizer/events/{event_id}/unpublish:
// 200 and the event, now a draft or postponed (6.8 P3/P4; a draft or
// postponed event: no change).
func (h *EventsHandler) Unpublish(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "event_id", errInvalidEventID)
	if !ok {
		return
	}
	e, err := h.events.Unpublish(r.Context(), o.OrgID, o.UserID, id)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, eventResponse{Event: e})
}
