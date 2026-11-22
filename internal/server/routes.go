package server

import "github.com/go-chi/chi/v5"

// registerRoutes lists every route in the API, so the whole surface can be
// read in one place. Each feature adds its routes here as it is built.
func registerRoutes(r chi.Router, deps Deps) {
	// Infrastructure: called by Docker, load balancers and monitoring.
	// Kept outside /api/v1, because they are not part of the versioned API.
	r.Get("/healthz", handleHealthz())
	r.Get("/readyz", handleReadyz(deps.DB, map[string]Pinger{
		"redis":        deps.Cache,
		"redis_limits": deps.RateLimitStore,
	}))

	// The versioned API. Paths follow docs/api-design.md.
	r.Route("/api/v1", func(r chi.Router) {
		// Catalog: public reads, no login.
		r.Get("/events/{event_id}", deps.Catalog.GetEvent)
		r.Get("/events/{event_id}/sections", deps.Catalog.ListSections)
		r.Get("/events/{event_id}/sections/{section_id}", deps.Catalog.GetSection)
		r.Get("/events/{event_id}/tickets", deps.Catalog.ListTickets)
		r.Get("/layouts/{layout_id}", deps.Catalog.GetLayout)
	})
}
