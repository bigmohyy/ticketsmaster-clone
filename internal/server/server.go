package server

import (
	"net/http"
	"net/netip"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// healthPaths are polled by platforms every few seconds. They are logged at
// DEBUG while healthy and never rate limited.
var healthPaths = []string{"/healthz", "/readyz"}

// Shortcut for dependencies, holding everything the route needs from
// outside, New fields are added as features arrive (services, auth, ...).
type Deps struct {
	DB Pinger

	// Limiter stores rate limit buckets. Required.
	Limiter ratelimit.Limiter
	// TrustedProxies whose X-Forwarded-For is believed (empty: none).
	TrustedProxies []netip.Prefix
	// RateLimit holds the global and per-client limits.
	RateLimit config.RateLimitConfig
	// HSTS sends Strict-Transport-Security. True only in production, where
	// the API is reached over HTTPS.
	HSTS bool
}

func New(deps Deps) http.Handler {
	if deps.Limiter == nil {
		panic("server.New: Deps.Limiter is required") // a wiring bug in main
	}
	rl := deps.RateLimit
	r := chi.NewRouter()

	// Global middleware wraps every request, including 404s and 405s.
	// chi requires it before any route. Order matters: each one runs inside
	// the ones above it.
	r.Use(httpx.RequestID) // first, so everything after can use the ID
	// Before logging and rate limiting, which both need the client IP.
	r.Use(httpx.RealIP(deps.TrustedProxies))
	// One line per request. Health checks are polled every few seconds, so
	// they are logged at DEBUG unless they fail.
	r.Use(httpx.LogRequests(healthPaths...))
	// Inside logging, so a panic becomes a 500 that logging records.
	r.Use(httpx.Recover)
	// Set before anything can answer, so every response carries them,
	// 429s and Recover's 500s included.
	r.Use(httpx.SecurityHeaders(deps.HSTS))
	// CORS (#6) goes here.
	// Whole-server protection first, then each client's own limit.
	r.Use(httpx.GlobalLimit(deps.Limiter, rl.Global, rl.GlobalConcurrency, healthPaths...))
	// Step 3 (auth): switch to ByClient, keying logged-in users by user ID
	// with their own RATE_LIMIT_USER rule; anonymous requests stay by IP.
	r.Use(httpx.RateLimit(deps.Limiter, rl.Anonymous, httpx.ByIP, healthPaths...))

	registerRoutes(r, deps)

	// Without these, chi answers unknown routes and wrong methods in plain
	// text. Every response from this API, errors included, is JSON in the
	// same shape.
	r.NotFound(handleNotFound)
	r.MethodNotAllowed(handleMethodNotAllowed)

	return r
}

func handleNotFound(w http.ResponseWriter, r *http.Request) {
	httpx.WriteErrorStatus(w, r, http.StatusNotFound,
		"route_not_found", "No endpoint matches this path")
}

func handleMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	httpx.WriteErrorStatus(w, r, http.StatusMethodNotAllowed,
		"method_not_allowed", "This endpoint does not support the "+r.Method+" method")
}
