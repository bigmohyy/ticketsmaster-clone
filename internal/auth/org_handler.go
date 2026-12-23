package auth

import (
	"net/http"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// orgLoginRequest is POST /organizer/auth/login's body: a login's, plus
// the organization (M3), optional.
type orgLoginRequest struct {
	loginRequest
	OrgID *int64 `json:"org_id"`
}

// Validate checks the login's fields, and that org_id, when given, is an
// ID.
func (r *orgLoginRequest) Validate() error {
	err := r.loginRequest.Validate()
	if r.OrgID == nil || *r.OrgID > 0 {
		return err
	}
	problems := map[string]string{}
	if e, ok := apperr.As(err); ok {
		for k, v := range e.Fields {
			problems[k] = v
		}
	}
	problems["org_id"] = "must be a positive integer"
	return apperr.InvalidFields(problems)
}

// organizationResponse is an organization in organizer answers.
type organizationResponse struct {
	OrgID   int64  `json:"org_id"`
	OrgName string `json:"org_name"`
}

// orgSessionResponse is the body of the organizer login and of
// GET /organizer/me: the person, the organization and their role in it.
type orgSessionResponse struct {
	User         User                 `json:"user"`
	Organization organizationResponse `json:"organization"`
	Role         string               `json:"role"`
}

// OrgLogin handles POST /api/v1/organizer/auth/login: 200, the person, the
// organization and the role, and the organizer cookie.
func (h *Handler) OrgLogin(w http.ResponseWriter, r *http.Request) {
	req, err := httpx.DecodeJSONMax[orgLoginRequest](w, r, maxBodyBytes)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	client, ok := httpx.ByIP(r)
	if !ok {
		client = "unknown"
	}
	remoteIP, _ := reqctx.ClientIP(r.Context())
	in := OrgLoginInput{LoginInput: LoginInput{
		Email: req.Email, Password: req.Password, Client: client, RemoteIP: remoteIP,
		OldToken: cookieValue(r, OrgSessionCookie), ChallengeToken: req.ChallengeToken,
	}}
	if req.OrgID != nil {
		in.OrgID = *req.OrgID
	}
	result, err := h.service.OrgLogin(r.Context(), in)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	setCookie(w, OrgSessionCookie, result.Token, result.Session.AbsoluteExpiresAt, h.now())
	httpx.WriteJSON(w, r, http.StatusOK, orgSessionResponse{
		User:         result.User,
		Organization: organizationResponse{OrgID: result.Organization.OrgID, OrgName: result.Organization.OrgName},
		Role:         result.Organization.Role,
	})
}

// OrgLogout handles POST /api/v1/organizer/auth/logout: 204, and the
// organizer cookie cleared. The fan session, if any, is untouched.
func (h *Handler) OrgLogout(w http.ResponseWriter, r *http.Request) {
	err := h.service.OrgLogout(r.Context(), cookieValue(r, OrgSessionCookie))
	clearCookie(w, OrgSessionCookie)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// OrgMe handles GET /api/v1/organizer/me, behind RequireOrganizer.
func (h *Handler) OrgMe(w http.ResponseWriter, r *http.Request) {
	o, ok := OrganizerFrom(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	user, org, err := h.service.OrgMe(r.Context(), o)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, orgSessionResponse{
		User: user, Organization: organizationResponse{OrgID: org.OrgID, OrgName: org.OrgName}, Role: o.Role,
	})
}
