package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

// readyTimeout limits how long /readyz waits for the database. A health
// check that hangs is worse than one that fails: the platform calling it
// can't tell the difference between "busy" and "dead".
const readyTimeout = 2 * time.Second

// Pinger is anything that can check it is reachable. *pgxpool.Pool
// satisfies it, and tests can pass a fake.
type Pinger interface {
	Ping(ctx context.Context) error
}

// healthResponse is the body of both health endpoints. It is deliberately
// minimal: these endpoints are public, so they reveal nothing else.
type healthResponse struct {
	Status string `json:"status"`
}

// handleHealthz answers "is the process alive?". It checks nothing else:
// if this handler runs, the process is alive. Platforms restart the
// container when it fails, so it must not depend on the database: a
// database outage can't be fixed by restarting the API.
func handleHealthz() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		httpx.WriteJSON(w, r, http.StatusOK, healthResponse{Status: "ok"})
	}
}

// handleReadyz answers "can this instance serve requests right now?" by
// checking the database. Platforms stop sending traffic while it fails,
// and resume when it passes again, without restarting anything.
func handleReadyz(db Pinger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")

		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		defer cancel()

		if err := db.Ping(ctx); err != nil {
			// The reason is logged for us, never sent to the caller.
			slog.WarnContext(r.Context(), "readiness check failed", "error", err)
			httpx.WriteJSON(w, r, http.StatusServiceUnavailable, healthResponse{Status: "unavailable"})
			return
		}

		httpx.WriteJSON(w, r, http.StatusOK, healthResponse{Status: "ok"})
	}
}
