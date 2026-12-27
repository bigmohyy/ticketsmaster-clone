package auth

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// ctxKey is unexported, so only this package can read or set these
// context values.
type ctxKey int

const (
	// lookupFailedKey marks a request whose session lookup failed (the
	// database and the cache unreachable): RequireUser answers 503, not 401.
	lookupFailedKey ctxKey = iota
	// tokenHashKey holds the current session's token hash (never the token).
	tokenHashKey
	// overReadCapKey holds the Retry-After (a time.Duration) of a request
	// whose user was over the session read cap: RequireUser answers 429.
	overReadCapKey
	// organizerKey holds the request's Organizer (an organizer session).
	organizerKey
)

// Middleware finds the logged-in fan of each request (LoadSession) and
// guards the routes that need one (RequireUser). See docs/api-design.md 3.4.
type Middleware struct {
	sessions *Sessions
	// cookie is the session cookie this middleware reads: SessionCookie or
	// OrgSessionCookie.
	cookie string
	// org is true for organizer sessions: LoadSession also puts the
	// Organizer in the context.
	org bool
	// lookupFailures logs failed lookups at most every 10 s: during an
	// outage, every request with a cookie fails the same way.
	lookupFailures *logging.Throttled
	// overReadCap logs requests refused by the read cap at most every 10 s:
	// someone replaying tokens while the cache is down sends many.
	overReadCap *logging.Throttled
}

// NewMiddleware returns the session middleware.
func NewMiddleware(sessions *Sessions) *Middleware {
	return newMiddleware(sessions, SessionCookie, false)
}

// NewOrgMiddleware returns the organizer session middleware (step 6): the
// same LoadSession reading the organizer cookie, with the person and their
// organization and role put in the context (OrganizerFrom), and
// RequireOrganizer / RequireRole guarding the organizer routes.
func NewOrgMiddleware(sessions *Sessions) *Middleware {
	return newMiddleware(sessions, OrgSessionCookie, true)
}

func newMiddleware(sessions *Sessions, cookie string, org bool) *Middleware {
	return &Middleware{sessions: sessions, cookie: cookie, org: org,
		lookupFailures: logging.NewThrottled(logging.ThrottleEvery, time.Now), overReadCap: logging.NewThrottled(logging.ThrottleEvery, time.Now)}
}

// LoadSession finds the session the request's cookie leads to and puts the
// fan's user ID in the context (reqctx.WithUserID), for logging, the
// per-user rate limit and the handlers. It never rejects a request: public
// routes work with or without a login, and RequireUser rejects on the
// routes that need one.
//
//   - No cookie: nothing to do.
//   - A token this server didn't issue (malformed, or its tag doesn't match:
//     see tokenSigner): no lookup; anonymous. Made-up cookies cost one
//     HMAC, so they need no rate limit of their own (decided 2026-11-26,
//     replacing the per-IP limit on failed lookups).
//   - An issued token past its own absolute expiry: no lookup either;
//     anonymous.
//   - An issued token with no session (expired, logged out): anonymous. A
//     new session is never issued here: only signup and login do that.
//   - A token whose user is over the read cap: logged (at most every 10 s,
//     with the user_id whose bucket is empty), and the request goes on as
//     anonymous, marked so that RequireUser answers 429 rate_limited with
//     Retry-After (decided 2026-11-26, after review). Public routes, login
//     and logout included, still work: a global 429 here let anyone holding
//     an old token of a fan lock that fan out of logging in and out. Only
//     reads that reach Postgres count, so it is reachable only when the
//     cache doesn't answer: unset (REDIS_URL empty), down, or failing its
//     fills (see SessionReadLimit). Going on as anonymous, the request is
//     then limited per IP by ClientLimit.
//   - The lookup itself failed (Postgres and Redis down): logged (at most
//     every 10 s), and the request goes on as anonymous, marked so that
//     RequireUser answers 503 instead of 401: the frontend mustn't log the
//     fan out over our outage.
//   - A session: the user ID, and the token's hash (for keeping this
//     session while ending the others), go into the context.
//
// It never sends Set-Cookie (decided 2026-11-26, after review): only
// Logout and Logout-all clear the cookie. Signup and login end the
// browser's old session and set a new cookie; a request still in flight
// with the old cookie would find no session, and if its clearing
// Set-Cookie reached the browser after the login's response, it would
// delete the new cookie and log the fan out right after logging in. A dead
// cookie left in the browser costs, per request until it expires, one HMAC
// if unsigned or past its own expiry, one cache read (the "no session"
// marker), or, with the cache down, one capped Postgres read.
//
// It runs after the concurrency cap, which bounds the lookups in progress,
// and before ClientLimit, which needs the user, and the global rate
// (decided 2026-11-26: so a client's refused requests can't empty the
// global bucket). So session reads are bounded by the concurrency cap,
// the per-user read cap and the pool, not by RATE_LIMIT_GLOBAL. It runs
// before the request timeout: the lookup has its own 2 s deadline
// (lookupTimeout).
func (m *Middleware) LoadSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := cookieValue(r, m.cookie)
		if token == "" {
			next.ServeHTTP(w, r)
			return
		}

		// Lookup refuses a token this server didn't sign, or one past its
		// own expiry (ErrNoSession), before any Redis or Postgres read: one
		// place decides that.
		session, err := m.sessions.Lookup(r.Context(), token)
		var overCap *tooManyReadsError
		switch {
		case errors.Is(err, ErrNoSession):
			next.ServeHTTP(w, r)
		case errors.As(err, &overCap):
			m.overReadCap.Warn(r.Context(), "session reads over the per-user cap; the request goes on as anonymous",
				"rule", sessionReadsRule, "user_id", overCap.userID)
			ctx := context.WithValue(r.Context(), overReadCapKey, overCap.retryAfter)
			next.ServeHTTP(w, r.WithContext(ctx))
		case err != nil:
			if r.Context().Err() == nil { // not just the client going away
				m.lookupFailures.Warn(r.Context(), "session lookup failed; the request goes on as anonymous", "error", err)
			}
			ctx := context.WithValue(r.Context(), lookupFailedKey, true)
			next.ServeHTTP(w, r.WithContext(ctx))
		default:
			ctx := reqctx.WithUserID(r.Context(), session.UserID)
			ctx = context.WithValue(ctx, tokenHashKey, hashToken(token))
			if m.org {
				ctx = context.WithValue(ctx, organizerKey,
					Organizer{UserID: session.UserID, OrgID: session.OrgID, Role: session.Role})
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		}
	})
}

// RequireUser guards the routes that need a logged-in fan, after
// LoadSession: with a user in the context the request goes on; when the
// session lookup failed, 503 service_unavailable with Retry-After (our
// outage, not the fan's missing login); when the token's user was over the
// session read cap, 429 rate_limited with its Retry-After (not 401: the
// frontend mustn't log the fan out over a limit); otherwise 401
// unauthenticated, the same answer for no cookie, an unknown token and an
// expired session.
func (m *Middleware) RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := reqctx.UserID(r.Context()); ok {
			next.ServeHTTP(w, r)
			return
		}
		writeNoSession(w, r)
	})
}

// RequireOrganizer guards the organizer routes, after LoadSession of an
// organizer middleware: with an Organizer in the context the request goes
// on; otherwise the same answers as RequireUser (503, 429 or 401). A fan
// session is never enough: its cookie isn't read on organizer routes.
func (m *Middleware) RequireOrganizer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := OrganizerFrom(r.Context()); ok {
			next.ServeHTTP(w, r)
			return
		}
		writeNoSession(w, r)
	})
}

// writeNoSession is the answer to a request without the session its route
// needs: 503 when the lookup failed, 429 over the read cap, else 401.
func writeNoSession(w http.ResponseWriter, r *http.Request) {
	if failed, _ := r.Context().Value(lookupFailedKey).(bool); failed {
		w.Header().Set("Retry-After", "5")
		httpx.WriteErrorStatus(w, r, http.StatusServiceUnavailable, "service_unavailable",
			"We can't check your login right now. Please try again in a moment.")
		return
	}
	if retryAfter, over := r.Context().Value(overReadCapKey).(time.Duration); over {
		reqctx.SetLimitRule(r.Context(), sessionReadsRule) // the metrics' rule label
		httpx.WriteRateLimited(w, r, retryAfter)
		return
	}
	httpx.WriteError(w, r, errUnauthenticated)
}

// sessionTokenHash returns the hash of the current request's session token,
// put there by LoadSession; ok is false without a session. The token itself
// is never kept in the context. It was meant for the password change to
// keep this session while ending the others; since the change ends every
// session (decided 2026-11-28, D10), nothing uses it yet. Kept for a later
// "log out my other devices" (docs/open-items.md).
func sessionTokenHash(ctx context.Context) (hash []byte, ok bool) {
	hash, ok = ctx.Value(tokenHashKey).([]byte)
	return hash, ok
}

// Organizer is the signed-in organizer of a request: the person, the
// organization the session is for, and their role in it (step 6, M2-M3).
type Organizer struct {
	UserID, OrgID int64
	Role          string
}

// The member roles (M2), from the most rights to the fewest.
const (
	RoleOwner   = "owner"
	RoleManager = "manager"
	RoleViewer  = "viewer"
)

// roleRank orders the roles: a higher rank has every right of a lower one.
var roleRank = map[string]int{RoleViewer: 1, RoleManager: 2, RoleOwner: 3}

// ValidRole reports whether role is one of the member roles.
func ValidRole(role string) bool {
	_, ok := roleRank[role]
	return ok
}

// AtLeast reports whether the organizer's role has min's rights.
func (o Organizer) AtLeast(min string) bool {
	return roleRank[o.Role] >= roleRank[min] && roleRank[min] > 0
}

// OrganizerFrom returns the request's Organizer, put there by an organizer
// middleware's LoadSession; ok is false without an organizer session.
func OrganizerFrom(ctx context.Context) (Organizer, bool) {
	o, ok := ctx.Value(organizerKey).(Organizer)
	return o, ok
}

// errRoleTooLow is the answer to a member whose role can't do this.
var errRoleTooLow = apperr.Forbidden("forbidden_role", "Your role in this organization can't do this.")

// RequireRole guards a route for members with at least min's rights, after
// RequireOrganizer: 403 forbidden_role otherwise (M2).
func RequireRole(min string) func(http.Handler) http.Handler {
	if !ValidRole(min) {
		panic("auth.RequireRole: unknown role " + min) // a wiring bug
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			o, ok := OrganizerFrom(r.Context())
			if !ok {
				writeNoSession(w, r)
				return
			}
			if !o.AtLeast(min) {
				httpx.WriteError(w, r, errRoleTooLow)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
