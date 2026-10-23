// Package server builds the HTTP handler for the API: the router, the
// middleware that wraps every request, and the full list of routes.
package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

// Deps holds everything the routes need. main creates each dependency once
// and passes them in here, so nothing in the server reaches for globals.
// New fields are added as features arrive (services, auth, ...).
type Deps struct {
	DB Pinger
}

// New builds the API's root handler.
func New(deps Deps) http.Handler {
	r := chi.NewRouter()

	// Global middleware is attached here, in order, before any route.
	// (Added in the middleware step.)

	// Without these, chi answers unknown routes and wrong methods in plain
	// text. Every response from this API, errors included, is JSON in the
	// same shape.
	r.NotFound(handleNotFound)
	r.MethodNotAllowed(handleMethodNotAllowed)

	registerRoutes(r, deps)

	return r
}

func handleNotFound(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, r, http.StatusNotFound, httpx.ErrorBody{Error: httpx.ErrorDetail{
		Code:    "route_not_found",
		Message: "No endpoint matches this path",
	}})
}

func handleMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, r, http.StatusMethodNotAllowed, httpx.ErrorBody{Error: httpx.ErrorDetail{
		Code:    "method_not_allowed",
		Message: "This endpoint does not support the " + r.Method + " method",
	}})
}
