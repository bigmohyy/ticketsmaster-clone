package auth

import (
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// SessionCookie is the session cookie's name. The __Host- prefix makes the
// browser itself enforce Secure, Path=/ and no Domain, so no subdomain can
// set or overwrite it (decided 2026-11-22).
const SessionCookie = "__Host-session"

// OrgSessionCookie is the organizer session cookie's name (step 6, D2 A):
// its own cookie, with the same attributes, so a browser can hold a fan
// session and an organizer session at once and neither is ever read in
// place of the other (the organizer routes read only this one).
const OrgSessionCookie = "__Host-org-session"

// Handler serves the auth endpoints: it speaks HTTP and leaves the rules
// to Service.
type Handler struct {
	service *Service
	now     func() time.Time
}

// NewHandler returns the auth endpoints for service.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service, now: time.Now}
}

// maxBodyBytes bounds the bodies of signup, login and PATCH /me (64 KiB,
// decided 2026-12-05), so an oversized one is refused (400
// body_too_large) after reading that much. The largest valid body is
// PATCH /me's, about 53 KB: two passwords of maxPasswordBytes with every
// byte escaped in JSON's 6-byte form (a backslash, u, 4 hex digits; 49,152
// in all), two names of maxNameLen characters at 12 bytes each (a
// character outside the BMP, escaped as a UTF-16 pair: 2,400), the email
// at 6 bytes a byte (1,524), and the keys.
const maxBodyBytes = 64 << 10

// signupRequest is POST /auth/signup's body.
type signupRequest struct {
	Email     string `json:"email"`
	Password  string `json:"password"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

// Validate normalizes the fields (email trimmed and lowercased, names
// trimmed; the password is kept exactly as typed) and checks them against
// the rules in rules.go. Every problem is reported together.
//
// The password is checked against the account's own words only from the
// fields that passed their own checks: the check normalizes them (NFKC),
// and a refused field may be up to the 64 KiB body limit long
// (maxBodyBytes).
func (r *signupRequest) Validate() error {
	r.Email = normalizeEmail(r.Email)
	r.FirstName = strings.TrimSpace(r.FirstName)
	r.LastName = strings.TrimSpace(r.LastName)

	problems := map[string]string{}
	valid := func(field, value, problem string) string {
		if problem != "" {
			problems[field] = problem
			return ""
		}
		return value
	}
	email := valid("email", r.Email, emailProblem(r.Email))
	first := valid("first_name", r.FirstName, nameProblem(r.FirstName))
	last := valid("last_name", r.LastName, nameProblem(r.LastName))
	if p := newPasswordProblem(r.Password, email, first, last); p != "" {
		problems["password"] = p
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

// loginRequest is POST /auth/login's body. ChallengeToken is optional: a
// solved challenge, sent again after a login_challenge_required answer.
type loginRequest struct {
	Email          string `json:"email"`
	Password       string `json:"password"`
	ChallengeToken string `json:"challenge_token"`
}

// maxChallengeTokenLen is the longest challenge token accepted, in bytes.
// Providers' tokens are up to 2048 characters (Cloudflare Turnstile's
// documented limit), all ASCII, so 2048 bytes; anything longer is not one,
// and is refused before it is sent on.
const maxChallengeTokenLen = 2048

// Validate checks only that both are there, and not absurdly long: never
// the password rules (see newPasswordProblem), and never the email's
// format, since a malformed email simply has no account. A password over
// maxPasswordBytes is refused before it reaches the hasher, which would
// normalize all of it inside a hashing slot; the 400 says nothing about
// accounts, since no password that long can exist.
func (r *loginRequest) Validate() error {
	r.Email = normalizeEmail(r.Email)
	problems := map[string]string{}
	switch {
	case r.Email == "":
		problems["email"] = "is required"
	case len(r.Email) > maxEmailLen:
		problems["email"] = "must be at most 254 characters"
	}
	switch {
	case r.Password == "":
		problems["password"] = "is required"
	case passwordTooLong(r.Password):
		problems["password"] = tooLongProblem
	}
	if len(r.ChallengeToken) > maxChallengeTokenLen {
		problems["challenge_token"] = "must be at most 2048 bytes"
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

// userResponse is the body of signup and login: {"user": {...}}. The token
// is only ever in the cookie, never in a body.
type userResponse struct {
	User User `json:"user"`
}

// Signup handles POST /api/v1/auth/signup: 201, the user, and the cookie.
func (h *Handler) Signup(w http.ResponseWriter, r *http.Request) {
	req, err := httpx.DecodeJSONMax[signupRequest](w, r, maxBodyBytes)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	in := SignupInput{Email: req.Email, Password: req.Password, FirstName: req.FirstName, LastName: req.LastName}
	result, err := h.service.Signup(r.Context(), in, sessionToken(r))
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	h.setSessionCookie(w, result)
	httpx.WriteJSON(w, r, http.StatusCreated, userResponse{User: result.User})
}

// Login handles POST /api/v1/auth/login: 200, the user, and the cookie.
func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	req, err := httpx.DecodeJSONMax[loginRequest](w, r, maxBodyBytes)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	// The lockout counts per email + client IP. Without a known IP (no
	// RealIP), every such request shares one key: stricter, never looser.
	client, ok := httpx.ByIP(r)
	if !ok {
		client = "unknown"
	}
	remoteIP, _ := reqctx.ClientIP(r.Context())
	result, err := h.service.Login(r.Context(), LoginInput{
		Email: req.Email, Password: req.Password, Client: client, RemoteIP: remoteIP,
		OldToken: sessionToken(r), ChallengeToken: req.ChallengeToken,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	h.setSessionCookie(w, result)
	httpx.WriteJSON(w, r, http.StatusOK, userResponse{User: result.User})
}

// Logout handles POST /api/v1/auth/logout: 204 and an expired cookie,
// also with no or an unknown cookie (always safe to repeat). If the
// session can't be ended (the database is down), the cookie is still
// cleared, and the error tells the client the logout didn't fully happen.
func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	err := h.service.Logout(r.Context(), sessionToken(r))
	clearSessionCookie(w)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// LogoutAll handles POST /api/v1/auth/logout-all: every session of the
// logged-in fan ends; 204 and an expired cookie. The route is behind
// RequireUser, which answers 401 without a session; the check here only
// guards against a route mounted without it.
func (h *Handler) LogoutAll(w http.ResponseWriter, r *http.Request) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	if err := h.service.LogoutAll(r.Context(), userID); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	clearSessionCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

// sessionToken returns the request's session cookie, or "".
func sessionToken(r *http.Request) string {
	return cookieValue(r, SessionCookie)
}

// cookieValue returns the request's cookie named name, or "".
func cookieValue(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

// setSessionCookie sends the session's token: HttpOnly (page scripts can't
// read it), Secure (HTTPS only), SameSite=Strict (never sent on requests
// another site starts), Path=/ and no Domain (required by __Host-). It
// lasts until the session's absolute limit (decided 2026-11-24): the
// server decides validity, with the idle timeout and sliding; the browser
// only keeps the cookie that long.
func (h *Handler) setSessionCookie(w http.ResponseWriter, result LoggedIn) {
	setCookie(w, SessionCookie, result.Token, result.Session.AbsoluteExpiresAt, h.now())
}

// setCookie sends a session cookie named name holding token, kept until
// absoluteExpiresAt (see setSessionCookie).
func setCookie(w http.ResponseWriter, name, token string, absoluteExpiresAt, now time.Time) {
	maxAge := int(math.Ceil(absoluteExpiresAt.Sub(now).Seconds()))
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    token,
		Path:     "/",
		MaxAge:   max(maxAge, 1),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
}

// clearSessionCookie tells the browser to delete the cookie, with the same
// attributes (a __Host- cookie without them would be refused).
func clearSessionCookie(w http.ResponseWriter) {
	clearCookie(w, SessionCookie)
}

// clearCookie deletes the session cookie named name.
func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1, // sent as Max-Age=0: delete now
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
}

// updateMeRequest is PATCH /me's body. A field left out (nil) is kept.
// Email is only there to be refused: changing it waits for email
// verification (decided 2026-11-28). It has no Validate: every rule is in
// the service (Service.UpdateMe), which reports all problems at once.
type updateMeRequest struct {
	FirstName       *string `json:"first_name"`
	LastName        *string `json:"last_name"`
	Email           *string `json:"email"`
	NewPassword     *string `json:"new_password"`
	CurrentPassword *string `json:"current_password"`
}

// Me handles GET /api/v1/me: 200 and the logged-in fan's account. The route
// is behind RequireUser, which answers 401 without a session; the check here
// only guards against a route mounted without it.
func (h *Handler) Me(w http.ResponseWriter, r *http.Request) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	user, err := h.service.Me(r.Context(), userID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, userResponse{User: user})
}

// UpdateMe handles PATCH /api/v1/me: 200 and the updated account. A
// password change also sends a new session cookie: every session of the
// fan has ended, this one included (decided 2026-11-28).
func (h *Handler) UpdateMe(w http.ResponseWriter, r *http.Request) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	req, err := httpx.DecodeJSONMax[updateMeRequest](w, r, maxBodyBytes)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	result, err := h.service.UpdateMe(r.Context(), userID, UpdateMeInput{
		FirstName: req.FirstName, LastName: req.LastName, Email: req.Email,
		NewPassword: req.NewPassword, CurrentPassword: req.CurrentPassword,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	if result.Token != "" {
		h.setSessionCookie(w, result)
	}
	httpx.WriteJSON(w, r, http.StatusOK, userResponse{User: result.User})
}
