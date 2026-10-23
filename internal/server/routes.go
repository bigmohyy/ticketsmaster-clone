package server

import "github.com/go-chi/chi/v5"

// registerRoutes lists every route in the API, so the whole surface can be
// read in one place. Each feature adds its routes here as it is built.
func registerRoutes(r chi.Router, deps Deps) {
	// Infrastructure: called by Docker, load balancers and monitoring.
	// Kept outside /api/v1, because they are not part of the versioned API.
	r.Get("/healthz", handleHealthz())
	r.Get("/readyz", handleReadyz(deps.DB))

	// The versioned API goes here, as features are built:
	//
	//	r.Route("/api/v1", func(r chi.Router) {
	//		r.Get("/events/{event_id}", ...)
	//	})
	//
	// It is left commented out for now because chi panics when a request
	// reaches a route group that has no routes in it yet.
}
