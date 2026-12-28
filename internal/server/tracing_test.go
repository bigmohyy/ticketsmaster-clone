package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/metrics"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// Through the real router (step 3c): with tracing and metrics both on, a
// request the per-client limit refuses before routing gets a span named by
// the route it was for, with its status and error code, and is still
// counted; a path no route matches is "unmatched"; the health checks get
// no span; and a caller's traceparent is only linked.
func TestTracingNamesRequestsByRoute(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	deps := testDeps(fakePinger{})
	deps.Tracing = tp
	reg := prometheus.NewRegistry()
	deps.Metrics = metrics.NewHTTP(reg)
	deps.CORS.AllowedOrigins = []string{"http://localhost:5173"}
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 1, Per: time.Hour}
	h := New(deps)
	send := func(method, path, traceparent string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Origin", "http://localhost:5173")
		if traceparent != "" {
			req.Header.Set("traceparent", traceparent)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}

	send(http.MethodGet, "/healthz", "")
	send(http.MethodGet, "/readyz", "")
	send(http.MethodGet, "/api/v1/events/1", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if code := send(http.MethodGet, "/api/v1/events/1", ""); code != http.StatusTooManyRequests {
		t.Fatalf("2nd request: %d, want 429", code)
	}
	send(http.MethodGet, "/api/v1/no/such/thing", "")

	spans := rec.Ended()
	var names []string
	for _, s := range spans {
		names = append(names, s.Name())
	}
	want := []string{"GET /api/v1/events/{event_id}", "GET /api/v1/events/{event_id}", "GET unmatched"}
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("spans %q, want %q", names, want)
	}
	if first := spans[0]; first.Parent().IsValid() || len(first.Links()) != 1 {
		t.Errorf("first span: parent %v, links %v; want a new trace linked to the caller's", first.Parent(), first.Links())
	}
	values := map[attribute.Key]string{}
	for _, kv := range spans[1].Attributes() {
		values[kv.Key] = kv.Value.String()
	}
	if values["http.response.status_code"] != "429" || values["error.code"] != "rate_limited" || values["request_id"] == "" {
		t.Errorf("refused request's span attributes %v", values)
	}
	if got := metricSeries(t, reg, "GET", "/api/v1/events/{event_id}", "429"); got != 1 {
		t.Errorf("the 429 counted %v times, want 1", got)
	}
}
