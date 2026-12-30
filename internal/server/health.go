package server

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// readyTimeout limits how long /readyz waits for the database. A health
// check that hangs is worse than one that fails: the platform calling it
// can't tell the difference between "busy" and "dead".
const readyTimeout = 2 * time.Second

// readyCacheTTL is how long one /readyz result is reused (decided
// 2026-11-26, after review). Health checks skip every limit, and each check
// takes one of the pool's few connections and pings both Redis servers, so
// a flood of /readyz could use up the pool. With the result reused, the
// dependencies are checked at most once a second, however many calls
// arrive; a status up to a second old is harmless to a load balancer. The
// better fix is to serve health checks on an internal port the public
// can't reach (docs/api-design.md "Conventions", health checks): it
// needs the probes set up on that port, so it waits for the deployment.
const readyCacheTTL = time.Second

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
//
// The result is reused for readyCacheTTL (see readiness).
func handleReadyz(db Pinger, optional map[string]Pinger) http.HandlerFunc {
	return newReadiness(db, optional, readyCacheTTL, time.Now).serve
}

// readiness runs the /readyz checks and keeps their result for ttl. When
// it has expired, the first caller starts one check and every caller
// arriving meanwhile waits for that same check, so the dependencies see one
// check at a time, never one per caller.
type readiness struct {
	db       Pinger
	optional map[string]Pinger
	ttl      time.Duration
	now      func() time.Time

	mu      sync.Mutex
	last    readyResult
	expires time.Time     // last is reused before this
	running chan struct{} // closed when the check in progress ends; nil if none
}

// readyResult is one /readyz answer.
type readyResult struct {
	status int
	body   healthResponse
}

func newReadiness(db Pinger, optional map[string]Pinger, ttl time.Duration, now func() time.Time) *readiness {
	return &readiness{db: db, optional: optional, ttl: ttl, now: now}
}

// serve answers /readyz. Its 503 is written with WriteJSON, not an error
// writer: the body is the health check's own, so the metrics count it with
// code "" (an operator tells it apart by route and status). It is an
// answer by design while a dependency is down, so its request line is WARN
// (reqctx.SetExpectedOutage), not ERROR.
func (rd *readiness) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	res, ok := rd.result(r.Context())
	if !ok {
		// This request ended (its deadline, or the client left) before the
		// check did: it gets "unavailable", while the check finishes for
		// the callers after it.
		res = readyResult{status: http.StatusServiceUnavailable, body: healthResponse{Status: "unavailable"}}
	}
	if res.status == http.StatusServiceUnavailable {
		reqctx.SetExpectedOutage(r.Context())
	}
	httpx.WriteJSON(w, r, res.status, res.body)
}

// result returns the latest result while it is fresh; otherwise it waits
// for a check, starting one if none is running. ok is false if ctx ends
// first.
//
// The check runs on its own goroutine with ctx's values but not its
// cancellation (and readyTimeout per dependency): a first caller that goes
// away must not turn the result every other caller gets into "down".
func (rd *readiness) result(ctx context.Context) (readyResult, bool) {
	rd.mu.Lock()
	if rd.now().Before(rd.expires) {
		res := rd.last
		rd.mu.Unlock()
		return res, true
	}
	if rd.running == nil {
		rd.running = make(chan struct{})
		go rd.check(context.WithoutCancel(ctx), rd.running)
	}
	done := rd.running
	rd.mu.Unlock()

	select {
	case <-done:
		rd.mu.Lock()
		defer rd.mu.Unlock()
		return rd.last, true
	case <-ctx.Done():
		return readyResult{}, false
	}
}

// check runs every check and stores the result, then closes done. The
// result is fresh for ttl from when the check started, not from when it
// ended, so it is never more than ttl old however slow the check was (found
// in review, 2026-11-27). A panic is recovered and stored as "down": this
// goroutine isn't a request's, so the Recover middleware can't catch it,
// and a panic would crash the API.
func (rd *readiness) check(ctx context.Context, done chan struct{}) {
	started := rd.now()
	res := readyResult{status: http.StatusServiceUnavailable,
		body: healthResponse{Status: "unavailable", Checks: map[string]string{"database": checkDown}}}
	defer func() {
		if v := recover(); v != nil {
			slog.ErrorContext(ctx, "readiness check panicked", "panic", v)
		}
		rd.mu.Lock()
		rd.last, rd.expires, rd.running = res, started.Add(rd.ttl), nil
		rd.mu.Unlock()
		close(done)
	}()
	res = runChecks(ctx, rd.db, rd.optional)
}

// runChecks checks every dependency at the same time, so it takes as long
// as the slowest one, not the sum of them.
func runChecks(ctx context.Context, db Pinger, optional map[string]Pinger) readyResult {
	type result struct{ name, check string }
	results := make(chan result, len(optional))
	for name, p := range optional {
		go func() {
			// A panic here would crash the whole API: the Recover
			// middleware only protects the request's own goroutine. So each
			// goroutine recovers its own panics and reports "down".
			defer func() {
				if v := recover(); v != nil {
					slog.ErrorContext(ctx, "readiness check panicked", "dependency", name, "panic", v)
					results <- result{name, checkDown}
				}
			}()
			if p == nil {
				results <- result{name, checkDisabled}
				return
			}
			results <- result{name, ping(ctx, name, p)}
		}()
	}
	dbCheck := ping(ctx, "database", db)

	body := healthResponse{Status: "ok", Checks: map[string]string{"database": dbCheck}}
	for range optional {
		res := <-results
		body.Checks[res.name] = res.check
	}
	status := http.StatusOK
	if dbCheck != checkOK {
		body.Status = "unavailable"
		status = http.StatusServiceUnavailable
	}
	return readyResult{status: status, body: body}
}

// ping checks one dependency, with its own deadline, so a slow database
// can't use up the time of the checks after it. The reason for a failure is
// logged for us, never sent to the caller.
func ping(ctx context.Context, name string, p Pinger) string {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	if err := p.Ping(ctx); err != nil {
		slog.WarnContext(ctx, "readiness check failed", "dependency", name, "error", err)
		return checkDown
	}
	return checkOK
}
