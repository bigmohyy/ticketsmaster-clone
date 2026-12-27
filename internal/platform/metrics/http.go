package metrics

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// unmatchedRoute is the route label of a request no route matched (a 404
// or a scan of made-up paths): one series for all of them, never the path.
const unmatchedRoute = "unmatched"

// HTTP counts a server's requests: how many, how long they took, and how
// many are in progress. Labels: the route pattern (chi's, e.g.
// /api/v1/holds/{hold_id}), the method, the status code (the duration:
// its class, 2xx to 5xx) and the API error code. It also counts the
// requests each rate limit rule refused.
type HTTP struct {
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	inFlight prometheus.Gauge
	refusals *prometheus.CounterVec
}

// NewHTTP registers the HTTP metrics in reg:
//   - http_requests_total{method, route, status, code}: code is the API
//     error code the request was answered with (tickets_unavailable,
//     rate_limited, ...; "" for a success), from httpx's error writers
//     through the request's outcome slot (build step 3b, the owner's
//     choice A): every refusal by its reason, with no code in the
//     features. The codes are a fixed set (the API contract), so the
//     series stay few. "" is any answer not written by those writers: a
//     success, and /readyz's 503, whose body is the health check's own
//     ({"status":"unavailable"}), not an API error.
//   - http_request_duration_seconds{method, route, status_class}: from the
//     first middleware to the last byte written; buckets from 5 ms to 10 s
//     (REQUEST_TIMEOUT's default)
//   - http_requests_in_flight
//   - rate_limit_refusals_total{rule}: the requests a limit refused, by
//     its rule's name (client_anonymous, client_user, global, signup,
//     holds, ..., concurrency for the in-progress cap): two limits share
//     one error code (challenge_required: the global limit and the
//     in-progress cap), so the code label alone can't tell them apart.
//     Only the limits in the middleware and the session reads cap are
//     here; the limits the services enforce (the login lockout and
//     challenge ceiling, the presale code lockout, the password change
//     limits, hold_limit, webhook_busy) are counted by their code only.
func NewHTTP(reg prometheus.Registerer) *HTTP {
	m := &HTTP{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "HTTP requests answered, by method, route pattern, status code and API error code (\"\" for a success, and for /readyz's 503).",
		}, []string{"method", "route", "status", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "Time to answer an HTTP request, by method, route pattern and status class.",
			Buckets: prometheus.DefBuckets, // 5 ms to 10 s
		}, []string{"method", "route", "status_class"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "http_requests_in_flight",
			Help: "HTTP requests being answered now.",
		}),
		refusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rate_limit_refusals_total",
			Help: "Requests refused by a middleware rate limit, the in-progress cap or the session reads cap, by rule; service-level limits are counted by code only (http_requests_total).",
		}, []string{"rule"}),
	}
	reg.MustRegister(m.requests, m.duration, m.inFlight, m.refusals)
	return m
}

// Middleware records every request that passes through it. It works
// inside a chi router (Use) or around one: outside, it gives the router a
// route context to fill, so the pattern is known once the request is
// answered.
func (m *HTTP) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rctx := chi.RouteContext(r.Context())
		if rctx == nil {
			// A router finding a route context in the request uses it
			// rather than one from its pool (which it would reset after
			// serving, before this reads the pattern).
			rctx = chi.NewRouteContext()
			r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
		}
		// The slot every later layer records its refusal in.
		r = r.WithContext(reqctx.WithOutcomeSlot(r.Context()))
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		m.inFlight.Inc()
		defer func() {
			// A panic nothing below recovered (the API's Recover is
			// inside this) is counted as the 500 it becomes, then raised
			// again for net/http.
			p := recover()
			m.inFlight.Dec()
			status := rec.Status()
			if p != nil {
				status = http.StatusInternalServerError
			}
			route := routeLabel(rctx, r)
			method := methodLabel(r.Method)
			code, rule := reqctx.Outcome(r.Context())
			if p != nil {
				code = "internal_error"
			}
			m.requests.WithLabelValues(method, route, strconv.Itoa(status), code).Inc()
			if rule != "" {
				m.refusals.WithLabelValues(rule).Inc()
			}
			m.duration.WithLabelValues(method, route, statusClass(status)).Observe(time.Since(start).Seconds())
			if p != nil {
				panic(p)
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

// routeLabel is the request's route pattern, or unmatchedRoute. A request
// answered by middleware before the router matched it (the API's rate
// limits, the Origin check and the in-progress cap run first, so a 429 or
// 403 never reaches its route) has no pattern yet, or only a mount's
// ("/api/v1/*"): its route is then looked up in the router the request
// went through (the owner's decision (a), review of build step 3a), so the
// refusals count under the route they were for. A path no route matches,
// or a method the route lacks (404, 405), is unmatched. Around a router
// (fakepay) there is no router to ask, and none is needed: nothing there
// answers before routing.
func routeLabel(rctx *chi.Context, r *http.Request) string {
	route := rctx.RoutePattern()
	if (route == "" || strings.HasSuffix(route, "/*")) && rctx.Routes != nil {
		path := r.URL.RawPath
		if path == "" {
			path = r.URL.Path
		}
		route = rctx.Routes.Find(chi.NewRouteContext(), r.Method, path)
	}
	if route == "" || strings.HasSuffix(route, "/*") {
		return unmatchedRoute
	}
	return route
}

// methodLabel is the method, or "other" for one outside the standard set
// (a client can send any word: never a label value).
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	}
	return "other"
}

// statusClass is "2xx", "3xx", "4xx" or "5xx" (anything else: "other").
func statusClass(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500 && status < 600:
		return "5xx"
	}
	return "other"
}

// statusRecorder remembers the status code a handler wrote. It implements
// only Write and WriteHeader, plus Unwrap: a handler needing the
// connection's other features (Phase 3's live seat updates over SSE flush
// as they go) must reach them through http.ResponseController, which finds
// the real writer through Unwrap, never with a type assertion such as
// w.(http.Flusher), which fails on this wrapper.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

// WriteHeader records the first status written.
func (r *statusRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

// Write records 200 when the handler wrote a body without a status.
func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap gives http.ResponseController the real writer (flushing, the
// per-request deadlines).
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// Status is the status written, 200 when the handler wrote nothing (what
// Go's server sends then).
func (r *statusRecorder) Status() int {
	if r.status == 0 {
		return http.StatusOK
	}
	return r.status
}
