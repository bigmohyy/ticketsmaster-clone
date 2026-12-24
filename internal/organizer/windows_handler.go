package organizer

import (
	"net/http"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

var errInvalidWindowID = apperr.Invalid("invalid_window_id", "window_id must be a positive integer.")

// addWindowRequest is POST /organizer/releases/{release_id}/windows' body:
// starts_at absent opens the window now; presale_code absent or null is a
// public window.
type addWindowRequest struct {
	StartsAt    *time.Time `json:"starts_at"`
	EndsAt      *time.Time `json:"ends_at"`
	PresaleCode *string    `json:"presale_code"`
}

// Validate requires ends_at; every other rule (the times against the
// clock and each other, the code) is the service's (W1, W2).
func (r *addWindowRequest) Validate() error {
	if r.EndsAt == nil {
		return apperr.InvalidFields(map[string]string{"ends_at": "is required"})
	}
	return nil
}

type windowResponse struct {
	Window ReleaseWindow `json:"window"`
}

// AddWindow handles POST /api/v1/organizer/releases/{release_id}/windows:
// 201 and the new window.
func (h *ReleasesHandler) AddWindow(w http.ResponseWriter, r *http.Request) {
	o, releaseID, ok := organizerAndID(w, r, "release_id", errInvalidReleaseID)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSON[addWindowRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	win, err := h.releases.AddWindow(r.Context(), o.OrgID, o.UserID, releaseID,
		WindowInput{StartsAt: req.StartsAt, EndsAt: *req.EndsAt, PresaleCode: req.PresaleCode}, o.Role)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusCreated, windowResponse{Window: win})
}

// DeleteWindow handles DELETE /api/v1/organizer/windows/{window_id}: 204.
func (h *ReleasesHandler) DeleteWindow(w http.ResponseWriter, r *http.Request) {
	o, id, ok := organizerAndID(w, r, "window_id", errInvalidWindowID)
	if !ok {
		return
	}
	if err := h.releases.DeleteWindow(r.Context(), o.OrgID, id); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
