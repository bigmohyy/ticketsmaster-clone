package httpx

import (
	"net/http"
	"time"

	"github.com/go-chi/cors"
)

// CORS returns middleware that lets browser pages on allowedOrigins call the
// API and read its responses. Pages on any other origin are refused by the
// browser. CORS doesn't affect non-browser clients (curl, Postman, servers),
// so it protects users, not the server: auth and rate limits still apply.
//
// allowedOrigins must already be normalised (see config.CORSConfig) and are
// compared exactly. Empty means no origin is allowed.
//
// Credentials are allowed (Access-Control-Allow-Credentials: true), for the
// allowed origins only: fans log in with a session cookie (decided
// 2026-11-22), and a browser only sends cookies on a cross-origin request,
// and lets the page read the answer, when this header says so. The cookie
// is SameSite=Strict and every state-changing request needs an allowed
// Origin (CheckOrigin), so this lets in our own frontends, nobody else.
//
// Preflight requests (the OPTIONS request a browser sends before a
// non-simple request) get their CORS headers here and are then passed on,
// so the rate limiters see them too. EndPreflight, placed after the rate
// limiters, ends them. The order in the router must therefore be:
//
//	CORS → ConcurrencyLimit → LoadSession → ClientLimit → GlobalLimit →
//	EndPreflight
//
// CORS runs before the rate limiters so that a 429 carries CORS headers.
// Without them the browser hides the 429 from the frontend, which then
// can't read Retry-After or show the right message.
//
// maxAge is how long a browser may reuse a preflight answer; 0 sends no
// Access-Control-Max-Age, so browsers ask again (almost) every time.
func CORS(allowedOrigins []string, maxAge time.Duration) func(http.Handler) http.Handler {
	allowed := make(map[string]bool, len(allowedOrigins))
	for _, o := range allowedOrigins {
		allowed[o] = true
	}

	return cors.Handler(cors.Options{
		// Origins are checked by this exact match, never through the
		// library's AllowedOrigins: there, an empty list means "allow every
		// origin", the opposite of what an empty CORS_ALLOWED_ORIGINS means.
		AllowOriginFunc: func(_ *http.Request, origin string) bool {
			return allowed[origin]
		},

		AllowedMethods: []string{
			http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		},
		// JSON bodies. No Authorization: the session travels in a cookie,
		// never in a header (decided 2026-11-22).
		AllowedHeaders: []string{"Content-Type"},

		// Page JavaScript can only read a few basic response headers unless
		// they are listed here.
		ExposedHeaders: []string{
			RequestIDHeader, // quoted in bug reports
			"Retry-After",   // "try again in 30 seconds"
			"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset",
		},

		// The session cookie (see above). The library sends it only with
		// an allowed origin, and never pairs it with "*".
		AllowCredentials: true,

		MaxAge: int(maxAge / time.Second),

		// Hand preflights on to the rate limiters instead of answering them
		// here; EndPreflight answers them after the limits are checked.
		OptionsPassthrough: true,
	})
}

// EndPreflight is middleware that answers CORS preflight requests with
// 204 No Content and passes every other request on.
//
// CORS has already added the preflight's headers (or none, if the origin is
// not allowed, which makes the browser refuse the real request). It must run
// after the rate limiters, so preflights are rate limited like any request,
// and before routing, which has no OPTIONS routes and would answer 405.
func EndPreflight(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPreflight(r) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isPreflight reports whether r is a CORS preflight request: OPTIONS, with
// an Origin and an Access-Control-Request-Method header. This is the same
// test the cors library uses, so both agree on which requests are preflights.
func isPreflight(r *http.Request) bool {
	_, hasOrigin := r.Header["Origin"]
	return r.Method == http.MethodOptions && hasOrigin &&
		r.Header.Get("Access-Control-Request-Method") != ""
}
