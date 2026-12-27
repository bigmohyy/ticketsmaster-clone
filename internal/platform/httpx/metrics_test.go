package httpx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/metrics"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// measured returns a router with the real metrics middleware first, then
// mw, as the API wires them (server.New), and handler on GET /x; and the
// registry its metrics go to.
func measured(handler http.HandlerFunc, mw ...func(http.Handler) http.Handler) (http.Handler, *prometheus.Registry) {
	reg := prometheus.NewRegistry()
	r := chi.NewRouter()
	r.Use(metrics.NewHTTP(reg).Middleware)
	for _, m := range mw {
		r.Use(m)
	}
	r.Get("/x", handler)
	return r, reg
}

// get sends GET /x from ip (as RealIP would have set it) and returns the
// status.
func get(h http.Handler, ip string) int {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req = req.WithContext(reqctx.WithClientIP(req.Context(), netip.MustParseAddr(ip)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// metricSum is the sum of the series of name whose labels include labels
// (every series of name for none).
func metricSum(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
	series:
		for _, m := range f.GetMetric() {
			have := map[string]string{}
			for _, l := range m.GetLabel() {
				have[l.GetName()] = l.GetValue()
			}
			for k, v := range labels {
				if have[k] != v {
					continue series
				}
			}
			sum += m.GetCounter().GetValue()
		}
	}
	return sum
}

// Each limiter that refuses a request records its rule for
// rate_limit_refusals_total, and its error code reaches the request's
// series, through the real metrics middleware: the per-action and
// per-client limits (limitBy), the global limit and the in-progress cap.
// Requests let through record no rule.
func TestLimitersRecordTheirRule(t *testing.T) {
	captureLogs(t)
	onePerHour := func(name string) ratelimit.Rule { return ratelimit.Rule{Name: name, Limit: 1, Per: time.Hour} }
	for _, c := range []struct {
		name, rule, code string
		limiter          func(http.Handler) http.Handler
	}{
		{"RateLimit", "signup", "rate_limited", RateLimit(ratelimit.NewMemory(100), onePerHour("signup"), ByIP)},
		{"ClientLimit", "anonymous", "rate_limited", ClientLimit(ratelimit.NewMemory(100), onePerHour("anonymous"), onePerHour("user"))},
		{"GlobalLimit", "global", "challenge_required", GlobalLimit(ratelimit.NewMemory(100), onePerHour("global"))},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, reg := measured(func(http.ResponseWriter, *http.Request) {}, c.limiter)
			if got := get(h, "203.0.113.7"); got != http.StatusOK {
				t.Fatalf("first request: %d, want 200", got)
			}
			if got := get(h, "203.0.113.7"); got != http.StatusTooManyRequests {
				t.Fatalf("second request: %d, want 429", got)
			}
			if got := metricSum(t, reg, "rate_limit_refusals_total", map[string]string{"rule": c.rule}); got != 1 {
				t.Errorf("rate_limit_refusals_total{rule=%s} = %v, want 1", c.rule, got)
			}
			if got := metricSum(t, reg, "rate_limit_refusals_total", nil); got != 1 {
				t.Errorf("refusals under every rule = %v, want 1", got)
			}
			if got := metricSum(t, reg, "http_requests_total", map[string]string{"route": "/x", "status": "429", "code": c.code}); got != 1 {
				t.Errorf("http_requests_total{/x 429 %s} = %v, want 1", c.code, got)
			}
			if got := metricSum(t, reg, "http_requests_total", map[string]string{"route": "/x", "status": "200", "code": ""}); got != 1 {
				t.Errorf("http_requests_total{/x 200, no code} = %v, want 1", got)
			}
		})
	}

	t.Run("ConcurrencyLimit", func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{})
		// The first request blocks; a second that got through the cap by
		// mistake returns at once (sync.Once would make it wait for the
		// first, hanging the test instead of failing it).
		var first atomic.Bool
		h, reg := measured(func(http.ResponseWriter, *http.Request) {
			if first.CompareAndSwap(false, true) {
				close(started)
				<-release
			}
		}, ConcurrencyLimit(1))
		done := make(chan int)
		go func() { done <- get(h, "203.0.113.1") }()
		<-started
		if got := get(h, "203.0.113.2"); got != http.StatusTooManyRequests {
			t.Errorf("second request in progress: %d, want 429", got)
		}
		close(release)
		if got := <-done; got != http.StatusOK {
			t.Errorf("first request: %d, want 200", got)
		}
		if got := metricSum(t, reg, "rate_limit_refusals_total", map[string]string{"rule": ConcurrencyRuleName}); got != 1 {
			t.Errorf("rate_limit_refusals_total{rule=concurrency} = %v, want 1", got)
		}
		if got := metricSum(t, reg, "rate_limit_refusals_total", nil); got != 1 {
			t.Errorf("refusals under every rule = %v, want 1", got)
		}
		if got := metricSum(t, reg, "http_requests_total", map[string]string{"status": "429", "code": "challenge_required"}); got != 1 {
			t.Errorf("http_requests_total{429 challenge_required} = %v, want 1", got)
		}
	})
}

// An internal error, whether WriteError's (an error that isn't an apperr)
// or Recover's (a panic), reaches the request's series as internal_error,
// with no rule.
func TestInternalErrorsRecordTheirCode(t *testing.T) {
	captureLogs(t)
	for _, c := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"WriteError", func(w http.ResponseWriter, r *http.Request) { WriteError(w, r, errors.New("database down")) }},
		{"Recover", func(http.ResponseWriter, *http.Request) { panic("bug") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, reg := measured(c.handler, Recover)
			if got := get(h, "203.0.113.7"); got != http.StatusInternalServerError {
				t.Fatalf("status %d, want 500", got)
			}
			if got := metricSum(t, reg, "http_requests_total", map[string]string{"route": "/x", "status": "500", "code": "internal_error"}); got != 1 {
				t.Errorf("http_requests_total{/x 500 internal_error} = %v, want 1", got)
			}
			if got := metricSum(t, reg, "rate_limit_refusals_total", nil); got != 0 {
				t.Errorf("refusals = %v, want none", got)
			}
		})
	}
}
