package organizer

import (
	"net/http"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

var errInvalidMatchID = apperr.Invalid("invalid_match_id", "match_id must be a positive integer.")

// addMatchRequest is POST /organizer/events/{event_id}/matches' body.
type addMatchRequest struct {
	Team1ID  int64      `json:"team1_id"`
	Team2ID  int64      `json:"team2_id"`
	StartsAt *time.Time `json:"starts_at"`
	EndsAt   *time.Time `json:"ends_at"`
}

// Validate checks every field is there; the rules are the service's
// (6.9).
func (r *addMatchRequest) Validate() error {
	bad := map[string]string{}
	if r.Team1ID <= 0 {
		bad["team1_id"] = "is required: a positive integer"
	}
	if r.Team2ID <= 0 {
		bad["team2_id"] = "is required: a positive integer"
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

// updateMatchRequest is PATCH /organizer/matches/{match_id}'s body: absent
// fields stay as they are; null is refused (none is optional).
type updateMatchRequest struct {
	Team1ID  optional[int64]     `json:"team1_id"`
	Team2ID  optional[int64]     `json:"team2_id"`
	StartsAt optional[time.Time] `json:"starts_at"`
	EndsAt   optional[time.Time] `json:"ends_at"`
}

// Validate refuses null, bad IDs and an empty change.
func (r *updateMatchRequest) Validate() error {
	bad := map[string]string{}
	set := false
	for name, f := range map[string]interface {
		isSet() bool
		isNull() bool
	}{"team1_id": r.Team1ID, "team2_id": r.Team2ID, "starts_at": r.StartsAt, "ends_at": r.EndsAt} {
		set = set || f.isSet()
		if f.isNull() {
			bad[name] = "must not be null"
		}
	}
	if v := r.Team1ID.ptr(); v != nil && *v <= 0 {
		bad["team1_id"] = "must be a positive integer"
	}
	if v := r.Team2ID.ptr(); v != nil && *v <= 0 {
		bad["team2_id"] = "must be a positive integer"
	}
	if len(bad) > 0 {
		return apperr.InvalidFields(bad)
	}
	if !set {
		return apperr.InvalidFields(map[string]string{"body": "changes nothing: give at least one field"})
	}
	return nil
}

type matchResponse struct {
	Match EventMatch `json:"match"`
}

// AddMatch handles POST /api/v1/organizer/events/{event_id}/matches: 201
// and the new match.
func (h *EventsHandler) AddMatch(w http.ResponseWriter, r *http.Request) {
	o, eventID, ok := organizerAndID(w, r, "event_id", errInvalidEventID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSON[addMatchRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	m, err := h.events.AddMatch(r.Context(), o.OrgID, o.UserID, eventID, MatchInput{
		Team1ID: req.Team1ID, Team2ID: req.Team2ID, StartsAt: *req.StartsAt, EndsAt: *req.EndsAt,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusCreated, matchResponse{Match: m})
}

// UpdateMatch handles PATCH /api/v1/organizer/matches/{match_id}: 200 and
// the match.
func (h *EventsHandler) UpdateMatch(w http.ResponseWriter, r *http.Request) {
	o, matchID, ok := organizerAndID(w, r, "match_id", errInvalidMatchID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSON[updateMatchRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	m, err := h.events.UpdateMatch(r.Context(), o.OrgID, o.UserID, matchID, MatchPatch{
		Team1ID: req.Team1ID.ptr(), Team2ID: req.Team2ID.ptr(), StartsAt: req.StartsAt.ptr(), EndsAt: req.EndsAt.ptr(),
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, matchResponse{Match: m})
}

// DeleteMatch handles DELETE /api/v1/organizer/matches/{match_id}: 204.
func (h *EventsHandler) DeleteMatch(w http.ResponseWriter, r *http.Request) {
	o, matchID, ok := organizerAndID(w, r, "match_id", errInvalidMatchID)
	if !ok {
		return
	}
	if err := h.events.DeleteMatch(r.Context(), o.OrgID, matchID); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
