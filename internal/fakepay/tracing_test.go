package fakepay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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

// Only a merchant route with the API key continues a caller's trace: the
// routes a fan's browser calls, paths no route matches, and a merchant
// route without the key (or with a wrong one) link it.
func TestTraceIncoming(t *testing.T) {
	policy := traceIncoming(NewRouter(nil, testAPIKey, pinger{}, noop.NewTracerProvider()).(chi.Routes), testAPIKey)
	const key, wrong = "Bearer " + testAPIKey, "Bearer not-the-key-but-just-as-long-as-it-00"
	for _, tt := range []struct {
		method, path, auth string
		want               tracing.Incoming
	}{
		{"POST", "/sessions", key, tracing.ContinueIncoming},
		{"POST", "/sessions", "bearer " + testAPIKey, tracing.ContinueIncoming},
		{"POST", "/sessions/cs_1/refund", key, tracing.ContinueIncoming},
		{"POST", "/endpoint/enable", key, tracing.ContinueIncoming},
		{"POST", "/events/evt_1/resend", key, tracing.ContinueIncoming},
		{"POST", "/sessions", "", tracing.LinkIncoming},
		{"POST", "/sessions", wrong, tracing.LinkIncoming},
		{"POST", "/sessions", testAPIKey, tracing.LinkIncoming},
		{"POST", "/events/evt_1/resend", "Basic " + testAPIKey, tracing.LinkIncoming},
		{"GET", "/sessions/cs_1", key, tracing.LinkIncoming},
		{"POST", "/sessions/cs_1/complete", key, tracing.LinkIncoming},
		{"GET", "/sessions/cs_1", "", tracing.LinkIncoming},
		{"GET", "/sessions", key, tracing.LinkIncoming},
		{"POST", "/nothing", key, tracing.LinkIncoming},
	} {
		req := httptest.NewRequest(tt.method, tt.path, nil)
		if tt.auth != "" {
			req.Header.Set("Authorization", tt.auth)
		}
		if got := policy(req); got != tt.want {
			t.Errorf("%s %s (Authorization %q): %v, want %v", tt.method, tt.path, tt.auth, got, tt.want)
		}
	}
}

// callerTrace is the sampled trace a caller sends in TestRouterSpans.
const (
	callerTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	callerSpanID  = "00f067aa0ba902b7"
)

// TestRouterSpans sends requests carrying a caller's sampled traceparent
// through fakepay's router and checks the spans it records: request_id on
// them (RequestID runs outside the tracing middleware), the caller's trace
// continued only with the API key, a new trace with one link to the
// caller's span otherwise (a merchant route without the key, the browser
// routes), and fakepay's own sampling ratio deciding a new trace.
func TestRouterSpans(t *testing.T) {
	send := func(t *testing.T, ratio float64, method, path, auth, body string) []sdktrace.ReadOnlySpan {
		t.Helper()
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(tracing.Sampler(ratio)), sdktrace.WithSpanProcessor(rec))
		router := NewRouter(NewService(noRowsConn{}, 1, "http://fakepay.test", time.Hour), testAPIKey, pinger{}, tp)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-ID", "req-fakepay-1")
		req.Header.Set("traceparent", "00-"+callerTraceID+"-"+callerSpanID+"-01")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
		return rec.Ended()
	}
	requestID := func(s sdktrace.ReadOnlySpan) string {
		for _, kv := range s.Attributes() {
			if kv.Key == "request_id" {
				return kv.Value.String()
			}
		}
		return ""
	}
	// linkedOnly checks the one span is a new trace linking the caller's.
	linkedOnly := func(t *testing.T, spans []sdktrace.ReadOnlySpan, name string) {
		t.Helper()
		if len(spans) != 1 {
			t.Fatalf("%d spans, want 1 (no health check)", len(spans))
		}
		s := spans[0]
		if s.Name() != name || requestID(s) != "req-fakepay-1" {
			t.Errorf("span %q, request_id %q", s.Name(), requestID(s))
		}
		if s.SpanContext().TraceID().String() == callerTraceID || s.Parent().IsValid() {
			t.Errorf("the caller's trace continued: trace %v, parent %v", s.SpanContext().TraceID(), s.Parent())
		}
		if len(s.Links()) != 1 || s.Links()[0].SpanContext.TraceID().String() != callerTraceID || s.Links()[0].SpanContext.SpanID().String() != callerSpanID {
			t.Errorf("links %+v, want one to the caller's span", s.Links())
		}
	}

	t.Run("a merchant route with the key continues the trace", func(t *testing.T) {
		spans := send(t, 1, "POST", "/sessions", "Bearer "+testAPIKey, "{")
		if len(spans) != 1 {
			t.Fatalf("%d spans, want 1 (no health check)", len(spans))
		}
		s := spans[0]
		if s.Name() != "POST /sessions" || requestID(s) != "req-fakepay-1" || s.SpanContext().TraceID().String() != callerTraceID ||
			s.Parent().SpanID().String() != callerSpanID || len(s.Links()) != 0 {
			t.Errorf("span %q, request_id %q, trace %v, parent %v, links %d", s.Name(), requestID(s), s.SpanContext().TraceID(), s.Parent().SpanID(), len(s.Links()))
		}
	})
	// The caller's sampled flag is followed only when continued: even at
	// ratio 0 the API's request is recorded.
	t.Run("with the key, the caller's sampling is followed", func(t *testing.T) {
		if spans := send(t, 0, "POST", "/sessions", "Bearer "+testAPIKey, "{"); len(spans) != 1 {
			t.Errorf("%d spans, want 1", len(spans))
		}
	})
	t.Run("a merchant route without the key only links it", func(t *testing.T) {
		linkedOnly(t, send(t, 1, "POST", "/sessions", "", ""), "POST /sessions")
	})
	t.Run("a merchant route with a wrong key only links it", func(t *testing.T) {
		linkedOnly(t, send(t, 1, "POST", "/sessions/x/refund", "Bearer not-the-key-but-just-as-long-as-it-00", ""), "POST /sessions/{id}/refund")
	})
	// Without the key, fakepay's own ratio decides: a caller's sampled
	// flag can't force a span.
	t.Run("without the key, fakepay's ratio decides", func(t *testing.T) {
		if spans := send(t, 0, "POST", "/sessions", "", ""); len(spans) != 0 {
			t.Errorf("%d spans recorded at ratio 0, want 0", len(spans))
		}
	})
	t.Run("the payment page's read only links it", func(t *testing.T) {
		linkedOnly(t, send(t, 1, "GET", "/sessions/x", "", ""), "GET /sessions/{id}")
	})
	t.Run("the payment page's complete only links it", func(t *testing.T) {
		linkedOnly(t, send(t, 1, "POST", "/sessions/x/complete", "", `{"outcome":"nope"}`), "POST /sessions/{id}/complete")
	})
	t.Run("a browser route with the key still only links it", func(t *testing.T) {
		linkedOnly(t, send(t, 1, "GET", "/sessions/x", "Bearer "+testAPIKey, ""), "GET /sessions/{id}")
	})
}

// noRowsConn is a database where no session exists: enough for the
// browser routes to answer 404 without Postgres.
type noRowsConn struct{}

func (noRowsConn) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("noRowsConn: no writes")
}

func (noRowsConn) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("noRowsConn: no queries")
}

func (noRowsConn) QueryRow(context.Context, string, ...any) pgx.Row { return noRow{} }

func (noRowsConn) Begin(context.Context) (pgx.Tx, error) {
	return nil, errors.New("noRowsConn: no transactions")
}

type noRow struct{}

func (noRow) Scan(...any) error { return pgx.ErrNoRows }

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
