package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

// Shortcut for dependencies, holding everything the route needs from
// outside, New fields are added as features arrive (services, auth, ...).
type Deps struct {
	DB Pinger
}

func New(deps Deps) http.Handler {
	r := chi.NewRouter()

	// Global middleware wraps every request, including 404s and 405s.
	// chi requires it before any route. Order matters: each one runs inside
	// the ones above it.
	r.Use(httpx.RequestID) // first, so everything after can use the ID
	// One line per request. Health checks are polled every few seconds, so
	// they are logged at DEBUG unless they fail.
	r.Use(httpx.LogRequests("/healthz", "/readyz"))
	// Inside logging, so a panic becomes a 500 that logging records.
	r.Use(httpx.Recover)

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
