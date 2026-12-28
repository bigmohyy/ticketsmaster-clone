package fakepay

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
)

// The router's routes are the merchant routes, each refusing a request
// without the API key, plus the open ones named here: a new route must be
// added to one list or the other.
func TestMerchantRoutesNeedTheKey(t *testing.T) {
	router := NewRouter(nil, testAPIKey, pinger{}, noop.NewTracerProvider()).(chi.Routes)
	open := []string{"GET /healthz", "GET /readyz", "GET /sessions/{id}", "POST /sessions/{id}/complete"}
	var all []string
	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		all = append(all, method+" "+route)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(open), merchantRoutes...)
	sort.Strings(all)
	sort.Strings(want)
	if !slices.Equal(all, want) {
		t.Fatalf("routes %q, want %q", all, want)
	}
	for _, route := range merchantRoutes {
		method, pattern, _ := strings.Cut(route, " ")
		req := httptest.NewRequest(method, chiPath(pattern), nil)
		w := httptest.NewRecorder()
		router.(http.Handler).ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s without the key: %d, want 401", route, w.Code)
		}
	}
}

// Only the merchant routes continue a caller's trace; the routes a fan's
// browser calls, and paths no route matches, link it.
func TestTraceIncoming(t *testing.T) {
	policy := traceIncoming(NewRouter(nil, testAPIKey, pinger{}, noop.NewTracerProvider()).(chi.Routes))
	for _, tt := range []struct {
		method, path string
		want         tracing.Incoming
	}{
		{"POST", "/sessions", tracing.ContinueIncoming},
		{"POST", "/sessions/cs_1/refund", tracing.ContinueIncoming},
		{"POST", "/endpoint/enable", tracing.ContinueIncoming},
		{"POST", "/events/evt_1/resend", tracing.ContinueIncoming},
		{"GET", "/sessions/cs_1", tracing.LinkIncoming},
		{"POST", "/sessions/cs_1/complete", tracing.LinkIncoming},
		{"GET", "/sessions", tracing.LinkIncoming},
		{"POST", "/nothing", tracing.LinkIncoming},
	} {
		if got := policy(httptest.NewRequest(tt.method, tt.path, nil)); got != tt.want {
			t.Errorf("%s %s: %v, want %v", tt.method, tt.path, got, tt.want)
		}
	}
}

// fakepay's spans carry the request ID (RequestID runs outside the tracing
// middleware), and a merchant route continues the caller's trace.
func TestRouterSpans(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	router := NewRouter(nil, testAPIKey, pinger{}, tp)
	req := httptest.NewRequest("POST", "/sessions", nil)
	req.Header.Set("X-Request-ID", "req-fakepay-1")
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	router.ServeHTTP(httptest.NewRecorder(), req)
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("%d spans, want 1 (no health check)", len(spans))
	}
	s := spans[0]
	var requestID string
	for _, kv := range s.Attributes() {
		if kv.Key == "request_id" {
			requestID = kv.Value.String()
		}
	}
	if s.Name() != "POST /sessions" || requestID != "req-fakepay-1" || s.SpanContext().TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("span %q, request_id %q, trace %v", s.Name(), requestID, s.SpanContext().TraceID())
	}
}

// chiPath fills a pattern's parameters ("/sessions/{id}" → "/sessions/x").
func chiPath(pattern string) string {
	out := []byte{}
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '{' {
			for i < len(pattern) && pattern[i] != '}' {
				i++
			}
			out = append(out, 'x')
			continue
		}
		out = append(out, pattern[i])
	}
	return string(out)
}
