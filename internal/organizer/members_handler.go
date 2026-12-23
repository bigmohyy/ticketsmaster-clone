package organizer

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

var (
	errUnauthenticated = apperr.Unauthorized("unauthenticated", "You need to log in.")
	errInvalidUserID   = apperr.Invalid("invalid_user_id", "user_id must be a positive integer.")
)

// MembersHandler serves /api/v1/organizer/members (step 6, M2, M4).
// Listing is open to every member; adding, re-roling and removing need the
// owner role (the routes' auth.RequireRole).
type MembersHandler struct {
	members *Members
}

// NewMembersHandler returns the members endpoints.
func NewMembersHandler(members *Members) *MembersHandler {
	return &MembersHandler{members: members}
}

type membersResponse struct {
	Members []Member `json:"members"`
}

type memberResponse struct {
	Member Member `json:"member"`
}

// List handles GET /api/v1/organizer/members.
func (h *MembersHandler) List(w http.ResponseWriter, r *http.Request) {
	o, ok := auth.OrganizerFrom(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	members, err := h.members.List(r.Context(), o.OrgID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, membersResponse{Members: members})
}

// addMemberRequest is POST /organizer/members' body.
type addMemberRequest struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

// maxEmailLen is the longest email accepted (RFC 5321's path limit).
const maxEmailLen = 254

// Validate checks the shape: an email and a known role.
func (r *addMemberRequest) Validate() error {
	r.Email = strings.ToLower(strings.TrimSpace(r.Email))
	problems := map[string]string{}
	switch {
	case r.Email == "":
		problems["email"] = "is required"
	case len(r.Email) > maxEmailLen:
		problems["email"] = "must be at most 254 characters"
	}
	if !auth.ValidRole(r.Role) {
		problems["role"] = "must be owner, manager or viewer"
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

// Add handles POST /api/v1/organizer/members: 201 and the member.
func (h *MembersHandler) Add(w http.ResponseWriter, r *http.Request) {
	o, ok := auth.OrganizerFrom(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	req, err := httpx.DecodeJSON[addMemberRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	m, err := h.members.Add(r.Context(), o.OrgID, req.Email, req.Role)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusCreated, memberResponse{Member: m})
}

// changeRoleRequest is PATCH /organizer/members/{user_id}'s body.
type changeRoleRequest struct {
	Role string `json:"role"`
}

// Validate checks the role is known.
func (r *changeRoleRequest) Validate() error {
	if !auth.ValidRole(r.Role) {
		return apperr.InvalidFields(map[string]string{"role": "must be owner, manager or viewer"})
	}
	return nil
}

// ChangeRole handles PATCH /api/v1/organizer/members/{user_id}: 200 and the
// member. Their organizer sessions for this organization end (M4); changing
// one's own role logs oneself out of it too.
func (h *MembersHandler) ChangeRole(w http.ResponseWriter, r *http.Request) {
	o, userID, ok := memberTarget(w, r)
	if !ok {
		return
	}
	req, err := httpx.DecodeJSON[changeRoleRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	m, err := h.members.ChangeRole(r.Context(), o.OrgID, userID, req.Role)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, memberResponse{Member: m})
}

// Remove handles DELETE /api/v1/organizer/members/{user_id}: 204.
func (h *MembersHandler) Remove(w http.ResponseWriter, r *http.Request) {
	o, userID, ok := memberTarget(w, r)
	if !ok {
		return
	}
	if err := h.members.Remove(r.Context(), o.OrgID, userID); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// memberTarget reads the organizer and the {user_id} in the path, or writes
// the error.
func memberTarget(w http.ResponseWriter, r *http.Request) (auth.Organizer, int64, bool) {
	o, ok := auth.OrganizerFrom(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return auth.Organizer{}, 0, false
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "user_id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, r, errInvalidUserID)
		return auth.Organizer{}, 0, false
	}
	return o, id, true
}
