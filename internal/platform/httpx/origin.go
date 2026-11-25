package httpx

import (
	"net/http"
	"slices"
)

// CheckOrigin refuses every state-changing request (POST, PUT, PATCH,
// DELETE) whose Origin header isn't one of allowed, with 403
// origin_not_allowed. It is the CSRF protection, with the SameSite=Strict
// cookie (decided 2026-11-22, docs/api-design.md 3.4):
//
//   - It covers requests with or without a session cookie. Covering only
//     those with one would leave login CSRF open: another site posting the
//     attacker's credentials to /auth/login, logging the victim into the
//     attacker's account.
//   - It fails closed: a missing Origin, or "null" (sandboxed pages, some
//     redirects), is refused too. Browsers send Origin on every POST,
//     PUT, PATCH and DELETE; non-browser clients (Postman, curl) send it
//     by hand.
//
// allowed is CORS_ALLOWED_ORIGINS, already normalized by config to the
// exact form browsers send, so plain comparison is enough. exempt lists
// paths it doesn't apply to: the payment webhook (step 5 of Phase 1),
// called server to server and checked by its signature instead.
//
// Reading methods (GET, HEAD, OPTIONS) pass: they change nothing, and
// CORS decides who may read the answer.
func CheckOrigin(allowed []string, exempt ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if changesState(r.Method) && !slices.Contains(exempt, r.URL.Path) &&
				!slices.Contains(allowed, r.Header.Get("Origin")) {
				WriteErrorStatus(w, r, http.StatusForbidden, "origin_not_allowed",
					"This request must come from an allowed origin")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// changesState reports whether a request with this method can change
// something on the server.
func changesState(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}
