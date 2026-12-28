package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/routing"
)

// series returns the sum of the series of the metric whose labels include
// every pair in labels (counters' and gauges' values, histograms' sample
// counts), and whether any exists. A test naming only some labels gets
// every series they match, not the first one.
func series(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	found := false
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if !sameLabels(m.GetLabel(), labels) {
				continue
			}
			found = true
			switch {
			case m.Counter != nil:
				sum += m.Counter.GetValue()
			case m.Gauge != nil:
				sum += m.Gauge.GetValue()
			case m.Histogram != nil:
				sum += float64(m.Histogram.GetSampleCount())
			}
		}
	}
	return sum, found
}

// total is the sum of every series of the counter name in reg.
func total(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	for _, f := range families {
		if f.GetName() == name {
			for _, m := range f.GetMetric() {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}

func sameLabels(got []*dto.LabelPair, want map[string]string) bool {
	have := map[string]string{}
	for _, l := range got {
		have[l.GetName()] = l.GetValue()
	}
	for name, value := range want {
		if v, ok := have[name]; !ok || v != value {
			return false
		}
	}
	return true
}

// testRouter is a chi router with the middleware Use'd, as the API wires it.
func testRouter(m *HTTP) http.Handler {
	r := chi.NewRouter()
	r.Use(m.Middleware)
	r.Get("/holds/{hold_id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGone) })
	r.Post("/holds", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}") })
	r.Get("/empty", func(http.ResponseWriter, *http.Request) {})
	return r
}

// Each request is counted under its route pattern, never its path, with
// its method and status; the duration under the status class.
func TestMiddlewareLabels(t *testing.T) {
	for name, tt := range map[string]struct {
		method, path       string
		route, status, cls string
	}{
		"a pattern with an ID":         {"GET", "/holds/42", "/holds/{hold_id}", "410", "4xx"},
		"a body without a status":      {"POST", "/holds", "/holds", "200", "2xx"},
		"nothing written":              {"GET", "/empty", "/empty", "200", "2xx"},
		"no route":                     {"GET", "/no/such/path/123", unmatchedRoute, "404", "4xx"},
		"a method the route lacks":     {"DELETE", "/holds", unmatchedRoute, "405", "4xx"},
		"a method outside the set":     {"BREW", "/holds", unmatchedRoute, "405", "4xx"},
		"another ID, the same pattern": {"GET", "/holds/7", "/holds/{hold_id}", "410", "4xx"},
	} {
		t.Run(name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			h := testRouter(NewHTTP(reg))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))

			method := routing.Method(tt.method)
			if got, ok := series(t, reg, "http_requests_total", map[string]string{"method": method, "route": tt.route, "status": tt.status}); !ok || got != 1 {
				t.Errorf("http_requests_total{%s %s %s} = %v (exists %v), want 1", method, tt.route, tt.status, got, ok)
			}
			if got, ok := series(t, reg, "http_request_duration_seconds", map[string]string{"method": method, "route": tt.route, "status_class": tt.cls}); !ok || got != 1 {
				t.Errorf("duration samples{%s %s %s} = %v (exists %v), want 1", method, tt.route, tt.cls, got, ok)
			}
			if got, _ := series(t, reg, "http_requests_in_flight", map[string]string{}); got != 0 {
				t.Errorf("in flight after the request: %v, want 0", got)
			}
		})
	}
}

// A request refused by middleware before the router matched it (the API's
// rate limits run first) is labelled with the route it was for, looked up
// in the router: at the top level (no pattern yet) and inside a mounted
// subrouter (only the mount's "/api/v1/*" so far). A path or method no
// route matches stays unmatched.
func TestMiddlewareRefusedBeforeRouting(t *testing.T) {
	refuse := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Refuse") != "" {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	reg := prometheus.NewRegistry()
	r := chi.NewRouter()
	r.Use(NewHTTP(reg).Middleware)
	r.Use(refuse)
	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/holds/{hold_id}", func(w http.ResponseWriter, _ *http.Request) {})
		r.Route("/organizer", func(r chi.Router) {
			r.Use(refuse)
			r.Get("/events/{event_id}", func(w http.ResponseWriter, _ *http.Request) {})
		})
	})
	for _, tt := range []struct {
		method, path, route, status string
	}{
		{"GET", "/api/v1/holds/42", "/api/v1/holds/{hold_id}", "429"},
		{"GET", "/api/v1/organizer/events/7", "/api/v1/organizer/events/{event_id}", "429"},
		{"GET", "/api/v1/nothing/here", unmatchedRoute, "429"},
		{"POST", "/api/v1/holds/42", unmatchedRoute, "429"},
	} {
		req := httptest.NewRequest(tt.method, tt.path, nil)
		req.Header.Set("Refuse", "yes")
		r.ServeHTTP(httptest.NewRecorder(), req)
		if got, ok := series(t, reg, "http_requests_total", map[string]string{"method": tt.method, "route": tt.route, "status": tt.status}); !ok || got < 1 {
			t.Errorf("%s %s refused: no series under route %q (got %v)", tt.method, tt.path, tt.route, got)
		}
	}
	// Inside the subrouter's own middleware: refused there, after the mount.
	sub := httptest.NewRequest("GET", "/api/v1/organizer/events/8", nil)
	r.ServeHTTP(httptest.NewRecorder(), sub)
	if got, _ := series(t, reg, "http_requests_total", map[string]string{"method": "GET", "route": "/api/v1/organizer/events/{event_id}", "status": "200"}); got != 1 {
		t.Errorf("an answered request under the mount: %v, want 1", got)
	}
}

// The code label is the API error code a layer below recorded (httpx's
// error writers), "" for a success; a refusal by a limit also counts under
// its rule. A panic is labelled internal_error.
func TestMiddlewareCodeAndRule(t *testing.T) {
	reg := prometheus.NewRegistry()
	r := chi.NewRouter()
	r.Use(NewHTTP(reg).Middleware)
	r.Post("/holds", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Limit") != "" {
			reqctx.SetLimitRule(r.Context(), "holds")
			reqctx.SetErrorCode(r.Context(), "rate_limited")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		reqctx.SetErrorCode(r.Context(), "tickets_unavailable")
		w.WriteHeader(http.StatusConflict)
	})
	r.Get("/ok", func(w http.ResponseWriter, _ *http.Request) {})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/holds", nil))
	limited := httptest.NewRequest("POST", "/holds", nil)
	limited.Header.Set("Limit", "yes")
	r.ServeHTTP(httptest.NewRecorder(), limited)
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/ok", nil))

	for _, c := range []map[string]string{
		{"method": "POST", "route": "/holds", "status": "409", "code": "tickets_unavailable"},
		{"method": "POST", "route": "/holds", "status": "429", "code": "rate_limited"},
		{"method": "GET", "route": "/ok", "status": "200", "code": ""},
	} {
		if got, ok := series(t, reg, "http_requests_total", c); !ok || got != 1 {
			t.Errorf("http_requests_total%v = %v (exists %v), want 1", c, got, ok)
		}
	}
	if got, ok := series(t, reg, "rate_limit_refusals_total", map[string]string{"rule": "holds"}); !ok || got != 1 {
		t.Errorf("rate_limit_refusals_total{holds} = %v (exists %v), want 1", got, ok)
	}
	if got := total(t, reg, "rate_limit_refusals_total"); got != 1 {
		t.Errorf("refusals under every rule = %v, want 1: counted for requests no limit refused", got)
	}
}

// Wrapped around a router (as fakepay's is), the middleware still learns
// the route pattern: it hands the router a route context to fill.
func TestMiddlewareAroundARouter(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewHTTP(reg)
	r := chi.NewRouter()
	r.Post("/sessions/{session_id}/complete", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := m.Middleware(r)
	for range 2 {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/sessions/cs_1/complete", nil))
	}
	if got, ok := series(t, reg, "http_requests_total", map[string]string{"method": "POST", "route": "/sessions/{session_id}/complete", "status": "200"}); !ok || got != 2 {
		t.Errorf("count = %v (exists %v), want 2 under the pattern", got, ok)
	}
}

// The in-flight gauge counts a request while it runs.
func TestMiddlewareInFlight(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewHTTP(reg)
	var during float64
	h := m.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		during, _ = series(t, reg, "http_requests_in_flight", map[string]string{})
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if during != 1 {
		t.Errorf("in flight during the request: %v, want 1", during)
	}
	if after, _ := series(t, reg, "http_requests_in_flight", map[string]string{}); after != 0 {
		t.Errorf("in flight after: %v, want 0", after)
	}
}

// A panic nothing recovered is counted as a 500 and raised again, and the
// in-flight gauge goes back down.
func TestMiddlewarePanic(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewHTTP(reg)
	h := m.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	func() {
		defer func() {
			if p := recover(); p != "boom" {
				t.Errorf("recovered %v, want the handler's panic raised again", p)
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
	}()
	if got, ok := series(t, reg, "http_requests_total", map[string]string{"method": "GET", "route": unmatchedRoute, "status": "500", "code": "internal_error"}); !ok || got != 1 {
		t.Errorf("count of the 500 = %v (exists %v), want 1", got, ok)
	}
	if after, _ := series(t, reg, "http_requests_in_flight", map[string]string{}); after != 0 {
		t.Errorf("in flight after the panic: %v, want 0", after)
	}
}

// The handler serves the registry's metrics in the text format, with the
// Go runtime and process metrics NewRegistry adds.
func TestHandler(t *testing.T) {
	reg := NewRegistry()
	NewHTTP(reg)
	rec := httptest.NewRecorder()
	Handler(reg).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"go_goroutines ", "process_start_time_seconds", "http_requests_in_flight 0", "promhttp_metric_handler_requests_total"} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
}

func TestStatusClass(t *testing.T) {
	for status, want := range map[int]string{101: "other", 200: "2xx", 299: "2xx", 304: "3xx", 404: "4xx", 499: "4xx", 500: "5xx", 503: "5xx", 600: "other"} {
		if got := statusClass(status); got != want {
			t.Errorf("statusClass(%d) = %q, want %q", status, got, want)
		}
	}
}
