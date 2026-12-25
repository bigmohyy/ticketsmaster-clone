package server

import (
	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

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

		// Fan auth (docs/api-design.md 3.1). Signup and login have their
		// own per-IP limits on top of the per-client one: every attempt
		// counts, successful or not.
		r.Route("/auth", func(r chi.Router) {
			r.With(httpx.RateLimit(deps.Limiter, deps.RateLimit.Signup, httpx.ByIP)).Post("/signup", deps.Auth.Signup)
			r.With(httpx.RateLimit(deps.Limiter, deps.RateLimit.Login, httpx.ByIP)).Post("/login", deps.Auth.Login)
			// Public: logging out is always safe, with or without a session.
			r.Post("/logout", deps.Auth.Logout)

			// Logged in only: 401 without a session, 503 if it couldn't be
			// checked.
			r.Group(func(r chi.Router) {
				r.Use(deps.Sessions.RequireUser)
				r.Post("/logout-all", deps.Auth.LogoutAll)
			})
		})

		// The organizer side (docs/api-design.md "Step 6 design"). Its own
		// cookie and sessions (loadSessionByPath); login has the fan login's
		// per-IP limit, and shares its lockout counts (D4).
		r.Route("/organizer", func(r chi.Router) {
			r.With(httpx.RateLimit(deps.Limiter, deps.RateLimit.Login, httpx.ByIP)).Post("/auth/login", deps.Auth.OrgLogin)
			r.Post("/auth/logout", deps.Auth.OrgLogout)

			r.Group(func(r chi.Router) {
				r.Use(deps.OrgSessions.RequireOrganizer)
				r.Get("/me", deps.Auth.OrgMe)
				r.Get("/members", deps.Members.List)
				// Venues (shared) and layouts (the organization's own):
				// every member reads (6.5).
				r.Get("/venues", deps.Venues.List)
				r.Get("/venues/{venue_id}", deps.Venues.Get)
				r.Get("/venues/{venue_id}/layouts", deps.Layouts.ListForVenue)
				r.Get("/layouts/{layout_id}", deps.Layouts.Get)
				// Events (the organization's own) and the pickers for the
				// IDs they name (6.6).
				r.Get("/events", deps.Events.List)
				r.Get("/events/{event_id}", deps.Events.Get)
				r.Get("/subcategories", deps.Lookups.Subcategories)
				r.Get("/artists", deps.Lookups.Artists)
				r.Get("/cities", deps.Lookups.Cities)
				r.Get("/teams", deps.Lookups.Teams) // the matches picker (6.9 G6)
				// Releases and their windows (6.7); presale codes only
				// for owners and managers (R9).
				r.Get("/events/{event_id}/releases", deps.Releases.List)
				r.Get("/releases/{release_id}", deps.Releases.Get)
				// Managers and owners change them (M2). Creating and
				// replacing a layout, up to 100,000 seats each, share one
				// per-user bucket (RATE_LIMIT_LAYOUTS, 6.5 decision 6).
				r.Group(func(r chi.Router) {
					r.Use(auth.RequireRole(auth.RoleManager))
					layoutWrites := httpx.RateLimit(deps.Limiter, deps.RateLimit.Layouts, httpx.ByUser)
					r.Post("/venues", deps.Venues.Create)
					r.Patch("/venues/{venue_id}", deps.Venues.Update)
					r.With(layoutWrites).Post("/venues/{venue_id}/layouts", deps.Layouts.Create)
					r.Patch("/layouts/{layout_id}", deps.Layouts.Update)
					r.With(layoutWrites).Put("/layouts/{layout_id}/sections", deps.Layouts.ReplaceSections)
					r.Delete("/layouts/{layout_id}", deps.Layouts.Delete)
					r.Post("/events", deps.Events.Create)
					r.Patch("/events/{event_id}", deps.Events.Update)
					r.Delete("/events/{event_id}", deps.Events.Delete)
					r.Post("/events/{event_id}/publish", deps.Events.Publish)
					r.Post("/events/{event_id}/unpublish", deps.Events.Unpublish)
					// Matches (6.9); read with their event (G7).
					r.Post("/events/{event_id}/matches", deps.Events.AddMatch)
					r.Patch("/matches/{match_id}", deps.Events.UpdateMatch)
					r.Delete("/matches/{match_id}", deps.Events.DeleteMatch)
					r.Post("/events/{event_id}/releases", deps.Releases.Create)
					r.Patch("/releases/{release_id}", deps.Releases.Update)
					r.Delete("/releases/{release_id}", deps.Releases.Delete)
					r.Post("/releases/{release_id}/windows", deps.Releases.AddWindow)
					r.Delete("/windows/{window_id}", deps.Releases.DeleteWindow)
					// Up to 20,000 seats a request (R3): the layouts'
					// bucket, the other bulk seat write.
					r.With(layoutWrites).Post("/releases/{release_id}/tickets", deps.Releases.Assign)
				})
				// Members are managed by owners only (M2).
				r.Group(func(r chi.Router) {
					r.Use(auth.RequireRole(auth.RoleOwner))
					r.Post("/members", deps.Members.Add)
					r.Patch("/members/{user_id}", deps.Members.ChangeRole)
					r.Delete("/members/{user_id}", deps.Members.Remove)
				})
			})
		})

		// The logged-in fan's own account (docs/api-design.md 3.1): 401
		// without a session. Identity comes from the session, never the URL.
		r.Group(func(r chi.Router) {
			r.Use(deps.Sessions.RequireUser)
			r.Get("/me", deps.Auth.Me)
			r.Patch("/me", deps.Auth.UpdateMe)
		})

		// Holds (docs/api-design.md, Step 4 design 4.5): the logged-in
		// fan's own; another fan's hold answers 404. Making and changing a
		// hold share one per-user bucket (RATE_LIMIT_HOLDS), on top of the
		// per-client limit; reading and releasing one don't count.
		r.Group(func(r chi.Router) {
			r.Use(deps.Sessions.RequireUser)
			holdChanges := httpx.RateLimit(deps.Limiter, deps.RateLimit.Holds, httpx.ByUser)
			r.With(holdChanges).Post("/holds", deps.Holds.CreateHold)
			r.Get("/holds/{hold_id}", deps.Holds.GetHold)
			r.With(holdChanges).Patch("/holds/{hold_id}", deps.Holds.UpdateHold)
			r.Delete("/holds/{hold_id}", deps.Holds.ReleaseHold)
		})

		// Payments (docs/api-design.md, Step 5 design): the logged-in fan's
		// own; another fan's payment answers 404. POST /payments has a
		// per-user bucket (RATE_LIMIT_PAYMENTS, D13, build step 7) on top of
		// the per-client limit; GET /payments/{id} (the app polls it) only
		// the per-client limit.
		r.Group(func(r chi.Router) {
			r.Use(deps.Sessions.RequireUser)
			r.With(httpx.RateLimit(deps.Limiter, deps.RateLimit.Payments, httpx.ByUser)).Post("/payments", deps.Payments.StartPayment)
			r.Get("/payments/{payment_id}", deps.Payments.GetPayment)
		})

		// Orders and tickets (step 5, build step 6; 5.5e): the logged-in
		// fan's own, read-only; another fan's answers 404.
		r.Group(func(r chi.Router) {
			r.Use(deps.Sessions.RequireUser)
			r.Get("/orders", deps.Orders.ListOrders)
			r.Get("/orders/{order_id}", deps.Orders.GetOrder)
			r.Get("/orders/{order_id}/tickets", deps.Orders.ListOrderTickets)
			r.Get("/tickets", deps.Orders.ListTickets)
			r.Get("/tickets/{ticket_id}", deps.Orders.GetTicket)
		})

		// The payment provider's webhook (Step 5 design D3, D16): called by
		// fakepay's server, no session; it skips the Origin check, the rate
		// limits and the shared in-progress cap (webhookPath, server.go)
		// and proves itself with its signature. Its own in-progress cap,
		// WEBHOOK_MAX_CONCURRENT, lives in the handler and is taken only
		// around applying a signed event (follow-up of build step 4, item
		// 1): a burst of events can't take the fans' database connections,
		// and a slow or forged request holds no slot.
		r.Post("/webhooks/fakepay", deps.Webhooks.Receive)
	})
}
