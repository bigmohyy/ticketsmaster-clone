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
// minimal: these endpoints are public, so each check says only "ok",
// "down" or "disabled", never an error message or an address.
type healthResponse struct {
	Status string `json:"status"`
	// Checks has one entry per dependency (/readyz only).
	Checks map[string]string `json:"checks,omitempty"`
}

// The values of a check in healthResponse.Checks.
const (
	checkOK       = "ok"
	checkDown     = "down"
	checkDisabled = "disabled" // not configured, e.g. no REDIS_URL
)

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

// handleReadyz answers "can this instance serve requests right now?".
// Platforms stop sending traffic while it fails, and resume when it passes
// again, without restarting anything.
//
// It checks every dependency and lists each one in "checks", but only the
// database decides the status code: the API can't work without it. The
// optional ones (the cache Redis, the rate limit Redis) each have a
// fallback, so the API works while they are down: they show as "down" in
// the body while the status stays 200, which still makes a silent fallback
// visible. A nil Pinger means not configured ("disabled").
func handleReadyz(db Pinger, optional map[string]Pinger) http.HandlerFunc {
	type result struct{ name, check string }
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")

		// Every check runs at the same time, so the probe takes as long as
		// the slowest one, not the sum of them.
		results := make(chan result, len(optional))
		for name, p := range optional {
			go func() {
				// A panic here would crash the whole API: the Recover
				// middleware only protects the request's own goroutine. So
				// each goroutine recovers its own panics and reports "down".
				defer func() {
					if v := recover(); v != nil {
						slog.ErrorContext(r.Context(), "readiness check panicked", "dependency", name, "panic", v)
						results <- result{name, checkDown}
					}
				}()
				if p == nil {
					results <- result{name, checkDisabled}
					return
				}
				results <- result{name, ping(r, name, p)}
			}()
		}
		dbCheck := ping(r, "database", db)

		resp := healthResponse{Status: "ok", Checks: map[string]string{"database": dbCheck}}
		for range optional {
			res := <-results
			resp.Checks[res.name] = res.check
		}
		status := http.StatusOK
		if dbCheck != checkOK {
			resp.Status = "unavailable"
			status = http.StatusServiceUnavailable
		}
		httpx.WriteJSON(w, r, status, resp)
	}
}

// ping checks one dependency, with its own deadline, so a slow database
// can't use up the time of the checks after it. The reason for a failure is
// logged for us, never sent to the caller.
func ping(r *http.Request, name string, p Pinger) string {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()

	if err := p.Ping(ctx); err != nil {
		slog.WarnContext(r.Context(), "readiness check failed", "dependency", name, "error", err)
		return checkDown
	}
	return checkOK
}
