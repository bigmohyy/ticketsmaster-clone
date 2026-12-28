package server

import (
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
	"github.com/bigmohyy/ticketsmaster-clone/internal/orders"
	"github.com/bigmohyy/ticketsmaster-clone/internal/organizer"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/metrics"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
)

// healthPaths are polled by platforms every few seconds. They are logged at
// DEBUG while healthy and never rate limited.
var healthPaths = []string{"/healthz", "/readyz"}

// webhookPath is the payment provider's webhook (Step 5 design, build
// step 4). The provider's server calls it without an Origin and from a few
// IPs, so it skips the Origin check and the rate limits (tier 0, 3.4): its
// signature proves where it comes from. It is also out of the shared
// in-progress cap, with a pool of its own in its handler
// (WEBHOOK_MAX_CONCURRENT, checkout.WebhookHandler: taken only around
// applying a signed event; follow-up of build step 4, item 1).
const webhookPath = "/api/v1/webhooks/fakepay"

// notLimited are the paths the per-client and global rate limits and the
// shared in-progress cap skip.
var notLimited = append(slices.Clone(healthPaths), webhookPath)

// Shortcut for dependencies, holding everything the route needs from
// outside, New fields are added as features arrive (services, auth, ...).
type Deps struct {
	// Metrics counts every request by route, method and status (Phase 2
	// step 3). Optional: nil records nothing (tests that don't look).
	Metrics *metrics.HTTP
	// Tracing records a span for every request but the health checks, each
	// in a new trace linked to the caller's (step 3c, T1). Optional: nil
	// records nothing.
	Tracing trace.TracerProvider
	DB      Pinger
	// Cache is checked by /readyz. Optional: leave it nil when Redis isn't
	// configured. (Never a nil pointer in a non-nil interface: see main.)
	Cache Pinger

	// RateLimitStore is the rate limit Redis, checked by /readyz. Optional:
	// nil when RATE_LIMIT_REDIS_URL isn't set (same nil rule as Cache).
	RateLimitStore Pinger

	// Limiter stores the per-client rate limit buckets: shared by every
	// instance (Redis, with a memory fallback) or in memory. Required.
	Limiter ratelimit.Limiter
	// GlobalLimiter stores the global limit's bucket. Always this server's
	// own memory: the global limit protects this server's capacity, like
	// the in-progress cap (decided 2026-11-22). Required.
	GlobalLimiter ratelimit.Limiter
	// TrustedProxies whose X-Forwarded-For is believed (empty: none).
	TrustedProxies []netip.Prefix
	// RateLimit holds the global and per-client limits.
	RateLimit config.RateLimitConfig
	// HSTS sends Strict-Transport-Security. True only in production, where
	// the API is reached over HTTPS.
	HSTS bool
	// CORS lists the browser frontends allowed to call the API (empty: none).
	CORS config.CORSConfig
	// RequestTimeout is each request's deadline. Required.
	RequestTimeout time.Duration

	// Feature handlers. Required.
	Catalog *catalog.Handler
	Auth    *auth.Handler
	Holds   *checkout.Handler
	// Payments serves POST and GET /payments (step 5).
	Payments *checkout.PaymentsHandler
	// Webhooks serves the payment provider's webhook (step 5).
	Webhooks *checkout.WebhookHandler
	// Orders serves the fan's orders and tickets (step 5, build step 6).
	Orders *orders.Handler
	// Sessions finds each request's logged-in fan (LoadSession) and guards
	// the routes that need one (RequireUser). Required.
	Sessions *auth.Middleware
	// OrgSessions finds each organizer request's signed-in member
	// (LoadSession, on the organizer routes only) and guards those routes
	// (RequireOrganizer). Required (step 6).
	OrgSessions *auth.Middleware
	// Members serves /organizer/members (step 6). Required.
	Members *organizer.MembersHandler
	// Venues and Layouts serve the organizer's venues and layouts (step 6,
	// build step 2). Required.
	Venues  *organizer.VenuesHandler
	Layouts *organizer.LayoutsHandler
	// Events and Lookups serve the organizer's events and the pickers
	// (subcategories, artists, cities) (step 6, build step 3). Required.
	Events  *organizer.EventsHandler
	Lookups *organizer.LookupsHandler
	// Releases serves the organizer's releases and seat assignment (6.7).
	Releases *organizer.ReleasesHandler
}

func New(deps Deps) http.Handler {
	if deps.Limiter == nil || deps.GlobalLimiter == nil {
		panic("server.New: Deps.Limiter and Deps.GlobalLimiter are required") // a wiring bug in main
	}
	if deps.RequestTimeout <= 0 {
		// A zero deadline would cancel every request at once.
		panic("server.New: Deps.RequestTimeout is required") // a wiring bug in main
	}
	if deps.Catalog == nil || deps.Auth == nil || deps.Holds == nil || deps.Payments == nil || deps.Webhooks == nil || deps.Orders == nil || deps.Sessions == nil {
		panic("server.New: Deps.Catalog, Deps.Auth, Deps.Holds, Deps.Payments, Deps.Webhooks, Deps.Orders and Deps.Sessions are required") // a wiring bug in main
	}
	if deps.OrgSessions == nil || deps.Members == nil || deps.Venues == nil || deps.Layouts == nil || deps.Events == nil || deps.Lookups == nil || deps.Releases == nil {
		panic("server.New: Deps.OrgSessions, Deps.Members, Deps.Venues, Deps.Layouts, Deps.Events, Deps.Lookups and Deps.Releases are required") // a wiring bug in main
	}
	rl := deps.RateLimit
	r := chi.NewRouter()

	// Global middleware wraps every request, including 404s and 405s.
	// chi requires it before any route. Order matters: each one runs inside
	// the ones above it.
	r.Use(httpx.RequestID) // first, so everything after can use the ID
	// Then the request's span, around everything else, so the logs, the
	// queries and the calls inside it belong to its trace. A caller's trace
	// is only linked: the API is public (T1).
	if deps.Tracing != nil {
		r.Use(tracing.Middleware(deps.Tracing, tracing.Always(tracing.LinkIncoming), healthPaths...))
	}
	// Right after: every answer is counted, 429s, timeouts and Recover's
	// 500s included, under its route pattern.
	if deps.Metrics != nil {
		r.Use(deps.Metrics.Middleware)
	}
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
	// Before the rate limiters, so a 429 carries CORS headers and the
	// browser lets the frontend read it. Preflights pass through it and the
	// limiters, and are answered by EndPreflight below.
	r.Use(httpx.CORS(deps.CORS.AllowedOrigins, deps.CORS.MaxAge))
	// CSRF protection: every POST, PUT, PATCH and DELETE must come from an
	// allowed origin, before any other work is done for it (decided
	// 2026-11-22, docs/api-design.md 3.4). After CORS, so its 403 carries
	// CORS headers and the frontend can read it. The payment webhook is
	// the one exception (signature-checked instead).
	r.Use(httpx.CheckOrigin(deps.CORS.AllowedOrigins, webhookPath))
	// At most RATE_LIMIT_GLOBAL_CONCURRENCY requests in progress, before any
	// lookup: it bounds the work this server does at once, the session
	// lookups below included. The webhook has its own pool (its handler).
	r.Use(httpx.ConcurrencyLimit(rl.GlobalConcurrency, notLimited...))
	// The logged-in fan, if any. A cookie this server didn't sign, or one
	// past its own expiry, costs one HMAC and no read. With the cache Redis
	// up, a signed one is answered from it (the session, or the "no
	// session" marker): about one Postgres read per token per 5 minutes.
	// Without it (unset or down), every lookup reads Postgres, so each
	// user's reads, across all their tokens, are capped at RATE_LIMIT_USER
	// (auth.SessionReadLimit); past that, the request goes on as anonymous
	// and protected routes answer 429. It runs before the global rate
	// (decided 2026-11-26, after review), so session reads are bounded by
	// the concurrency cap, the per-user read cap and the pool, not by
	// RATE_LIMIT_GLOBAL. It never sets a cookie and never rejects:
	// RequireUser rejects on protected routes. Before the request timeout:
	// the lookup has its own 2s deadline.
	//
	// The organizer routes read the organizer cookie instead (step 6, D2
	// A): one loader per request, chosen by the path, so a fan cookie is
	// never read on an organizer route nor an organizer cookie on a fan
	// route, and the user slot is filled once either way.
	r.Use(loadSessionByPath(deps.Sessions, deps.OrgSessions))
	// After LoadSession: logged-in fans are limited per user
	// (RATE_LIMIT_USER), everyone else per IP (RATE_LIMIT_ANONYMOUS).
	r.Use(httpx.ClientLimit(deps.Limiter, rl.Anonymous, rl.User, notLimited...))
	// The whole server's rate, after each client's own limit (decided
	// 2026-11-26, after review): a request ClientLimit refused never takes
	// a global token, so one client flooding the server can't empty the
	// global bucket for every other fan. It counts admitted work only.
	r.Use(httpx.GlobalLimit(deps.GlobalLimiter, rl.Global, notLimited...))
	// Last: preflights have now been rate limited, so answer them (204)
	// before routing, which has no OPTIONS routes.
	r.Use(httpx.EndPreflight)
	// Last, so the clock covers the real work, and the timeout response
	// still passes back through logging, CORS and the security headers.
	r.Use(httpx.Timeout(deps.RequestTimeout))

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

// organizerPrefix starts every organizer route.
const organizerPrefix = "/api/v1/organizer"

// loadSessionByPath runs org's LoadSession on the organizer routes and
// fan's on every other path.
func loadSessionByPath(fan, org *auth.Middleware) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		fanNext, orgNext := fan.LoadSession(next), org.LoadSession(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p := r.URL.Path; p == organizerPrefix || strings.HasPrefix(p, organizerPrefix+"/") {
				orgNext.ServeHTTP(w, r)
				return
			}
			fanNext.ServeHTTP(w, r)
		})
	}
}
