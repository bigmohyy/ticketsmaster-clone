package tracing

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// recording returns a provider recording every span, and its recorder.
func recording(t *testing.T) (*sdktrace.TracerProvider, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return tp, rec
}

// inSpan returns ctx inside a new recorded span of tp, and the span.
func inSpan(tp trace.TracerProvider) (context.Context, trace.Span) {
	return tp.Tracer("test").Start(context.Background(), "parent")
}

func attrOf(s sdktrace.ReadOnlySpan, key attribute.Key) (attribute.Value, bool) {
	for _, kv := range s.Attributes() {
		if kv.Key == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func named(spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	for _, s := range spans {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

func TestReadConfig(t *testing.T) {
	tests := []struct {
		name       string
		env        map[string]string
		production bool
		want       Config
		wantErrs   []string
	}{
		{name: "production, https", production: true, env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otel.example.test"},
			want: Config{Endpoint: "https://otel.example.test", SampleRatio: 1}},
		{name: "production, http", production: true, env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://jaeger:4318"},
			wantErrs: []string{"OTEL_EXPORTER_OTLP_ENDPOINT must be https in production"}},
		{name: "production, off", production: true, want: Config{SampleRatio: 1}},
		{name: "nothing set: off, every trace", want: Config{SampleRatio: 1}},
		{name: "endpoint and ratio", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": " http://localhost:4318 ", "TRACE_SAMPLE_RATIO": "0.25"},
			want: Config{Endpoint: "http://localhost:4318", SampleRatio: 0.25}},
		{name: "ratio 0", env: map[string]string{"TRACE_SAMPLE_RATIO": "0"}, want: Config{SampleRatio: 0}},
		{name: "https with a path", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otel.example.test/collector"},
			want: Config{Endpoint: "https://otel.example.test/collector", SampleRatio: 1}},
		{name: "not a URL", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "localhost:4318"}, wantErrs: []string{"OTEL_EXPORTER_OTLP_ENDPOINT must be an http"}},
		{name: "grpc scheme", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "grpc://localhost:4317"}, wantErrs: []string{"OTEL_EXPORTER_OTLP_ENDPOINT must be an http"}},
		{name: "a query", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://localhost:4318/?a=b"}, wantErrs: []string{"OTEL_EXPORTER_OTLP_ENDPOINT must be an http"}},
		{name: "credentials", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://user:s3cret@localhost:4318"}, wantErrs: []string{"must not hold credentials"}},
		{name: "production, http and credentials together", production: true, env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://user:s3cret@jaeger:4318"},
			wantErrs: []string{"must be https in production", "must not hold credentials"}},
		{name: "the full traces URL", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://localhost:4318/v1/traces"},
			wantErrs: []string{"base URL, like http://localhost:4318, without /v1/traces"}},
		{name: "the full traces URL with a slash", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otel.example.test/collector/v1/traces/"},
			wantErrs: []string{"without /v1/traces"}},
		{name: "a path only like the traces one", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://localhost:4318/v1/tracesx"},
			want: Config{Endpoint: "http://localhost:4318/v1/tracesx", SampleRatio: 1}},
		{name: "ratio above 1 and a bad URL together", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "nope", "TRACE_SAMPLE_RATIO": "1.5"},
			wantErrs: []string{"OTEL_EXPORTER_OTLP_ENDPOINT", `TRACE_SAMPLE_RATIO must be a number from 0 to 1, got "1.5"`}},
		{name: "negative ratio", env: map[string]string{"TRACE_SAMPLE_RATIO": "-0.1"}, wantErrs: []string{"TRACE_SAMPLE_RATIO"}},
		{name: "NaN", env: map[string]string{"TRACE_SAMPLE_RATIO": "NaN"}, wantErrs: []string{"TRACE_SAMPLE_RATIO"}},
		{name: "words", env: map[string]string{"TRACE_SAMPLE_RATIO": "half"}, wantErrs: []string{"TRACE_SAMPLE_RATIO"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errs := ReadConfig(func(k string) string { return tt.env[k] }, tt.production)
			if len(errs) != len(tt.wantErrs) {
				t.Fatalf("errors %v, want %d matching %v", errs, len(tt.wantErrs), tt.wantErrs)
			}
			for i, want := range tt.wantErrs {
				if !strings.Contains(errs[i].Error(), want) {
					t.Errorf("error %q, want it to contain %q", errs[i], want)
				}
				if strings.Contains(errs[i].Error(), "s3cret") {
					t.Errorf("error %q echoes the URL's password", errs[i])
				}
			}
			if len(tt.wantErrs) == 0 && cfg != tt.want {
				t.Errorf("config %+v, want %+v", cfg, tt.want)
			}
		})
	}
}

func TestNew(t *testing.T) {
	t.Run("no endpoint: nothing recorded", func(t *testing.T) {
		tp, shutdown, err := New(context.Background(), Config{SampleRatio: 1}, Service{Name: "test"})
		if err != nil {
			t.Fatal(err)
		}
		_, span := tp.Tracer("test").Start(context.Background(), "x")
		if span.IsRecording() || span.SpanContext().IsValid() {
			t.Errorf("a span recorded without an endpoint")
		}
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	t.Run("an endpoint: recorded, and the batch sent to /v1/traces", func(t *testing.T) {
		got := make(chan string, 10)
		collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got <- r.Method + " " + r.URL.Path
		}))
		defer collector.Close()
		tp, shutdown, err := New(context.Background(), Config{Endpoint: collector.URL + "/", SampleRatio: 1}, Service{Name: "test", Version: "v", Env: "test"})
		if err != nil {
			t.Fatal(err)
		}
		_, span := tp.Tracer("test").Start(context.Background(), "x")
		if !span.IsRecording() {
			t.Fatal("span not recorded with ratio 1")
		}
		span.End()
		if err := shutdown(context.Background()); err != nil {
			t.Fatalf("shutdown: %v", err)
		}
		select {
		case req := <-got:
			if req != "POST /v1/traces" {
				t.Errorf("collector got %q, want POST /v1/traces", req)
			}
		default:
			t.Error("shutdown sent nothing to the collector")
		}
	})
	t.Run("ratio 0: new traces not recorded", func(t *testing.T) {
		tp, shutdown, err := New(context.Background(), Config{Endpoint: "http://127.0.0.1:1", SampleRatio: 0}, Service{Name: "test"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = shutdown(context.Background()) }()
		if _, span := tp.Tracer("test").Start(context.Background(), "x"); span.IsRecording() {
			t.Error("a span recorded with ratio 0")
		}
	})
}

// TestSamplerFollowsTheCaller: with ratio 0, a span continuing a sampled
// caller is still recorded, and one continuing an unsampled caller isn't,
// even with ratio 1: a trace is kept or dropped whole.
func TestSamplerFollowsTheCaller(t *testing.T) {
	remote := func(sampled bool) context.Context {
		flags := trace.TraceFlags(0)
		if sampled {
			flags = trace.FlagsSampled
		}
		sc := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: flags, Remote: true,
		})
		return trace.ContextWithRemoteSpanContext(context.Background(), sc)
	}
	for _, tt := range []struct {
		ratio   float64
		sampled bool
	}{{0, true}, {1, false}} {
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(Sampler(tt.ratio)))
		_, span := tp.Tracer("test").Start(remote(tt.sampled), "x")
		if span.IsRecording() != tt.sampled {
			t.Errorf("ratio %v, caller sampled %v: recorded %v", tt.ratio, tt.sampled, span.IsRecording())
		}
	}
}

// seen is the span context /context's handler last saw.
var seen trace.SpanContext

// serve runs one request through the middleware around a chi router with
// a few routes, and returns the response's status.
func serve(t *testing.T, mw func(http.Handler) http.Handler, method, path string, header http.Header) int {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {})
	r.Get("/events/{event_id}", func(w http.ResponseWriter, r *http.Request) {})
	r.Post("/holds", func(w http.ResponseWriter, r *http.Request) {
		reqctx.SetErrorCode(r.Context(), "tickets_unavailable")
		w.WriteHeader(http.StatusConflict)
	})
	r.Get("/boom", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	r.Get("/panic", func(w http.ResponseWriter, r *http.Request) { panic("bug") })
	r.Get("/context", func(w http.ResponseWriter, r *http.Request) {
		seen = trace.SpanContextFromContext(r.Context())
	})
	req := httptest.NewRequest(method, path, nil)
	for k, v := range header {
		req.Header[k] = v
	}
	req = req.WithContext(reqctx.WithRequestID(req.Context(), "req-1"))
	w := httptest.NewRecorder()
	mw(r).ServeHTTP(w, req)
	return w.Code
}

func TestMiddleware(t *testing.T) {
	const callerTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	callerHeader := http.Header{"Traceparent": {"00-" + callerTrace + "-00f067aa0ba902b7-01"}}

	t.Run("named by route, with status, request ID and error code", func(t *testing.T) {
		tp, rec := recording(t)
		mw := Middleware(tp, Always(LinkIncoming), "/healthz")
		serve(t, mw, "GET", "/events/42", nil)
		serve(t, mw, "POST", "/holds", nil)
		serve(t, mw, "GET", "/no/such/7", nil)
		serve(t, mw, "DELETE", "/events/42", nil)
		serve(t, mw, "BREW", "/events/42", nil)
		serve(t, mw, "GET", "/boom", nil)
		serve(t, mw, "GET", "/healthz", nil)

		spans := rec.Ended()
		var names []string
		for _, s := range spans {
			names = append(names, s.Name())
		}
		want := []string{"GET /events/{event_id}", "POST /holds", "GET unmatched", "DELETE unmatched", "other unmatched", "GET /boom"}
		if strings.Join(names, "|") != strings.Join(want, "|") {
			t.Fatalf("spans %q, want %q (the health check left out)", names, want)
		}
		page := spans[0]
		if page.SpanKind() != trace.SpanKindServer || page.Status().Code == codes.Error {
			t.Errorf("page span: kind %v, status %v", page.SpanKind(), page.Status())
		}
		for key, want := range map[attribute.Key]string{
			"http.request.method": "GET", "http.route": "/events/{event_id}", "http.response.status_code": "200", "request_id": "req-1",
		} {
			if v, _ := attrOf(page, key); v.String() != want {
				t.Errorf("page span %s = %q, want %q", key, v.String(), want)
			}
		}
		if _, ok := attrOf(page, "error.code"); ok {
			t.Errorf("a success carries error.code")
		}
		if v, _ := attrOf(spans[1], "error.code"); v.String() != "tickets_unavailable" {
			t.Errorf("hold span error.code = %q, want tickets_unavailable", v.String())
		}
		if spans[1].Status().Code == codes.Error {
			t.Errorf("a 409 marked the span failed")
		}
		if boom := spans[5]; boom.Status().Code != codes.Error {
			t.Errorf("a 503 left the span %v, want failed", boom.Status())
		}
	})

	t.Run("LinkIncoming: a new trace, the caller linked", func(t *testing.T) {
		tp, rec := recording(t)
		serve(t, Middleware(tp, Always(LinkIncoming)), "GET", "/events/1", callerHeader)
		s := rec.Ended()[0]
		if s.Parent().IsValid() || s.SpanContext().TraceID().String() == callerTrace {
			t.Errorf("span parent %v, trace %v: the caller's trace was continued", s.Parent(), s.SpanContext().TraceID())
		}
		if len(s.Links()) != 1 || s.Links()[0].SpanContext.TraceID().String() != callerTrace {
			t.Errorf("links %v, want the caller's", s.Links())
		}
	})

	t.Run("LinkIncoming without a caller: no link", func(t *testing.T) {
		tp, rec := recording(t)
		serve(t, Middleware(tp, Always(LinkIncoming)), "GET", "/events/1", nil)
		if s := rec.Ended()[0]; len(s.Links()) != 0 || s.Parent().IsValid() {
			t.Errorf("links %v, parent %v", s.Links(), s.Parent())
		}
	})

	t.Run("ContinueIncoming: the caller's trace", func(t *testing.T) {
		tp, rec := recording(t)
		serve(t, Middleware(tp, Always(ContinueIncoming)), "GET", "/events/1", callerHeader)
		s := rec.Ended()[0]
		if s.SpanContext().TraceID().String() != callerTrace || s.Parent().SpanID().String() != "00f067aa0ba902b7" || len(s.Links()) != 0 {
			t.Errorf("span trace %v, parent %v, links %v: want the caller's trace continued", s.SpanContext().TraceID(), s.Parent(), s.Links())
		}
	})

	t.Run("a caller's tracestate is never linked", func(t *testing.T) {
		tp, rec := recording(t)
		var members []string
		for i := range 32 {
			members = append(members, fmt.Sprintf("vendor%d=%s", i, strings.Repeat("x", 200)))
		}
		header := http.Header{"Traceparent": callerHeader["Traceparent"], "Tracestate": {strings.Join(members, ",")}}
		serve(t, Middleware(tp, Always(LinkIncoming)), "GET", "/events/1", header)
		links := rec.Ended()[0].Links()
		if len(links) != 1 || links[0].SpanContext.TraceID().String() != callerTrace {
			t.Fatalf("links %v, want the caller's", links)
		}
		if n := links[0].SpanContext.TraceState().Len(); n != 0 {
			t.Errorf("the link carries %d tracestate members, want none", n)
		}
	})

	t.Run("a panic: named, a 500, failed, and raised again", func(t *testing.T) {
		tp, rec := recording(t)
		func() {
			defer func() {
				if recover() == nil {
					t.Error("the panic didn't reach the caller")
				}
			}()
			serve(t, Middleware(tp, Always(LinkIncoming)), "GET", "/panic", nil)
		}()
		s := rec.Ended()[0]
		status, _ := attrOf(s, "http.response.status_code")
		code, _ := attrOf(s, "error.code")
		if s.Name() != "GET /panic" || status.String() != "500" || code.String() != "internal_error" || s.Status().Code != codes.Error {
			t.Errorf("span %q, status %s, code %s, %v", s.Name(), status.String(), code.String(), s.Status())
		}
	})

	t.Run("an unsampled request's decision reaches what it calls", func(t *testing.T) {
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(Sampler(0)))
		seen = trace.SpanContext{}
		serve(t, Middleware(tp, Always(LinkIncoming)), "GET", "/context", nil)
		if !seen.IsValid() || seen.IsSampled() {
			t.Errorf("handler saw %v: want a valid, unsampled span context", seen)
		}
		// And a call made with it says so (Transport injects it).
		var sent *http.Request
		req, _ := http.NewRequestWithContext(trace.ContextWithSpanContext(context.Background(), seen), "GET", "http://x.test/", nil)
		resp, err := Transport(tp, "x", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent = r
			return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, nil
		})).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if want := "00-" + seen.TraceID().String(); !strings.HasPrefix(sent.Header.Get("traceparent"), want) || !strings.HasSuffix(sent.Header.Get("traceparent"), "-00") {
			t.Errorf("traceparent %q, want the request's trace, unsampled", sent.Header.Get("traceparent"))
		}
	})

	t.Run("a request not sampled is still served", func(t *testing.T) {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(Sampler(0)), sdktrace.WithSpanProcessor(rec))
		if code := serve(t, Middleware(tp, Always(LinkIncoming)), "POST", "/holds", nil); code != http.StatusConflict {
			t.Errorf("status %d, want 409", code)
		}
		if n := len(rec.Ended()); n != 0 {
			t.Errorf("%d spans recorded at ratio 0", n)
		}
	})
}

// TestMiddlewareSharesTheOutcomeSlot: the slot the tracing middleware
// creates is the one an inner middleware (metrics) reads, so the error
// code reaches both.
func TestMiddlewareSharesTheOutcomeSlot(t *testing.T) {
	tp, rec := recording(t)
	var inner string
	metricsLike := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r = r.WithContext(reqctx.WithOutcomeSlot(r.Context()))
			next.ServeHTTP(w, r)
			inner, _ = reqctx.Outcome(r.Context())
		})
	}
	serve(t, func(h http.Handler) http.Handler { return Middleware(tp, Always(LinkIncoming))(metricsLike(h)) }, "POST", "/holds", nil)
	outer, _ := attrOf(rec.Ended()[0], "error.code")
	if inner != "tickets_unavailable" || outer.String() != "tickets_unavailable" {
		t.Errorf("inner middleware read %q, span %q; want the code in both", inner, outer.String())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransport(t *testing.T) {
	var sent *http.Request
	answer := func(status int, err error) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sent = r
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: status, Body: http.NoBody, Request: r}, nil
		})
	}

	t.Run("a child of the caller's span, its context sent", func(t *testing.T) {
		tp, rec := recording(t)
		ctx, parent := inSpan(tp)
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://fakepay.test:8090/sessions?x=1", nil)
		resp, err := Transport(tp, "fakepay", answer(201, nil)).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		parent.End()
		if req.Header.Get("traceparent") != "" {
			t.Error("the caller's request was changed")
		}
		s := named(rec.Ended(), "POST fakepay")
		if s == nil || s.Parent().SpanID() != parent.SpanContext().SpanID() || s.SpanKind() != trace.SpanKindClient {
			t.Fatalf("client span %v: want a client child of the caller's span", s)
		}
		want := "00-" + s.SpanContext().TraceID().String() + "-" + s.SpanContext().SpanID().String() + "-01"
		if got := sent.Header.Get("traceparent"); got != want {
			t.Errorf("traceparent sent %q, want %q", got, want)
		}
		if v, _ := attrOf(s, "server.address"); v.String() != "fakepay.test" {
			t.Errorf("server.address = %q", v.String())
		}
		if v, _ := attrOf(s, "http.response.status_code"); v.String() != "201" {
			t.Errorf("status attribute = %q", v.String())
		}
	})

	t.Run("no caller span: a trace of its own", func(t *testing.T) {
		tp, rec := recording(t)
		req, _ := http.NewRequest("POST", "http://api.test/webhooks", nil)
		resp, err := Transport(tp, "webhook", answer(500, nil)).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		s := named(rec.Ended(), "POST webhook")
		if s == nil || s.Parent().IsValid() || s.Status().Code != codes.Error {
			t.Fatalf("span %v: want a root marked failed for a 500", s)
		}
		if sent.Header.Get("traceparent") == "" {
			t.Error("no traceparent sent")
		}
	})

	t.Run("a 4xx answer: failed", func(t *testing.T) {
		tp, rec := recording(t)
		ctx, parent := inSpan(tp)
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://fakepay.test/sessions", nil)
		resp, err := Transport(tp, "fakepay", answer(409, nil)).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		parent.End()
		if s := named(rec.Ended(), "POST fakepay"); s == nil || s.Status().Code != codes.Error || s.Status().Description != "Conflict" {
			t.Errorf("span %v: want failed with Conflict", s)
		}
	})

	t.Run("a failed send: the class, not the message", func(t *testing.T) {
		tp, rec := recording(t)
		req, _ := http.NewRequest("GET", "http://api.test/x", nil)
		if _, err := Transport(tp, "x", answer(0, context.DeadlineExceeded)).RoundTrip(req); err == nil {
			t.Fatal("no error")
		}
		if s := rec.Ended()[0]; s.Status().Code != codes.Error || s.Status().Description != "timeout" {
			t.Errorf("status %v, want error \"timeout\"", s.Status())
		}
	})

	t.Run("not recorded: no span, the request untouched", func(t *testing.T) {
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))
		req, _ := http.NewRequest("GET", "http://api.test/x", nil)
		resp, err := Transport(tp, "x", answer(200, nil)).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		// An unsampled root still has a valid context, sent so the server
		// called follows the decision.
		if got := sent.Header.Get("traceparent"); !strings.HasSuffix(got, "-00") {
			t.Errorf("traceparent %q, want the unsampled flag", got)
		}
	})
}

func TestQueryName(t *testing.T) {
	for sql, want := range map[string]string{
		"-- name: GetEvent :one\nSELECT 1":          "GetEvent",
		"  -- name:   ClaimTickets :many\nUPDATE x": "ClaimTickets",
		"begin":                            "BEGIN",
		"SET LOCAL lock_timeout = '500ms'": "SET",
		"select * from users where email = 'a@b'": "SELECT",
		"-- a comment\nSELECT 1":                  "query",
		"":                                        "query",
		"(SELECT 1)":                              "query",
		strings.Repeat("a", 100):                  strings.Repeat("A", 64),
		"-- name: \nSELECT 1":                     "query",
	} {
		if got := QueryName(sql); got != want {
			t.Errorf("QueryName(%q) = %q, want %q", sql, got, want)
		}
	}
}

func TestDBTracer(t *testing.T) {
	t.Run("inside a recorded span: named, rows, never the SQL or the arguments", func(t *testing.T) {
		tp, rec := recording(t)
		tr := NewDBTracer(tp)
		ctx, parent := inSpan(tp)
		qctx := tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "-- name: ClaimTickets :many\nUPDATE tickets", Args: []any{"secret@example.test"}})
		tr.TraceQueryEnd(qctx, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("UPDATE 3")})
		qctx = tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "INSERT INTO users"})
		tr.TraceQueryEnd(qctx, nil, pgx.TraceQueryEndData{Err: &pgconn.PgError{Code: "23505", Message: `duplicate key: Key (email)=(secret@example.test)`}})
		qctx = tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
		tr.TraceQueryEnd(qctx, nil, pgx.TraceQueryEndData{Err: context.Canceled})
		parent.End()

		spans := rec.Ended()
		claim, insert, sel := named(spans, "ClaimTickets"), named(spans, "INSERT"), named(spans, "SELECT")
		if claim == nil || insert == nil || sel == nil {
			t.Fatalf("spans %v", spans)
		}
		if claim.Parent().SpanID() != parent.SpanContext().SpanID() || claim.SpanKind() != trace.SpanKindClient {
			t.Errorf("claim span not a client child of the caller's")
		}
		if v, _ := attrOf(claim, "db.rows"); v.AsInt64() != 3 {
			t.Errorf("db.rows = %v, want 3", v.String())
		}
		if insert.Status().Code != codes.Error || insert.Status().Description != "SQLSTATE 23505" {
			t.Errorf("insert status %v", insert.Status())
		}
		if v, _ := attrOf(insert, "db.response.status_code"); v.String() != "23505" {
			t.Errorf("db.response.status_code = %q", v.String())
		}
		if sel.Status().Description != "canceled" {
			t.Errorf("cancelled query status %v", sel.Status())
		}
		for _, s := range spans {
			for _, kv := range s.Attributes() {
				if strings.Contains(kv.Value.String(), "secret") || strings.Contains(kv.Value.String(), "UPDATE") {
					t.Errorf("span %q carries %s = %q", s.Name(), kv.Key, kv.Value.String())
				}
			}
			if strings.Contains(s.Status().Description, "secret") {
				t.Errorf("span %q's status quotes the message", s.Name())
			}
		}
	})

	t.Run("outside a recorded span: nothing, the caller's span left alone", func(t *testing.T) {
		tp, rec := recording(t)
		tr := NewDBTracer(tp)
		qctx := tr.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
		tr.TraceQueryEnd(qctx, nil, pgx.TraceQueryEndData{})
		unsampled := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))
		ctx, span := unsampled.Tracer("t").Start(context.Background(), "x")
		qctx = tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
		tr.TraceQueryEnd(qctx, nil, pgx.TraceQueryEndData{})
		span.End()
		if n := len(rec.Ended()); n != 0 {
			t.Errorf("%d spans recorded", n)
		}
	})

	t.Run("batch and COPY", func(t *testing.T) {
		tp, rec := recording(t)
		tr := NewDBTracer(tp)
		ctx, parent := inSpan(tp)
		b := &pgx.Batch{}
		b.Queue("-- name: A :exec\nSELECT 1")
		b.Queue("-- name: B :exec\nSELECT 2")
		bctx := tr.TraceBatchStart(ctx, nil, pgx.TraceBatchStartData{Batch: b})
		tr.TraceBatchQuery(bctx, nil, pgx.TraceBatchQueryData{SQL: "-- name: A :exec\nSELECT 1"})
		tr.TraceBatchQuery(bctx, nil, pgx.TraceBatchQueryData{SQL: "-- name: B :exec\nSELECT 2"})
		tr.TraceBatchEnd(bctx, nil, pgx.TraceBatchEndData{Err: errors.New("x")})
		cctx := tr.TraceCopyFromStart(ctx, nil, pgx.TraceCopyFromStartData{TableName: pgx.Identifier{"seats"}})
		tr.TraceCopyFromEnd(cctx, nil, pgx.TraceCopyFromEndData{CommandTag: pgconn.NewCommandTag("COPY 5")})
		parent.End()

		batch := named(rec.Ended(), "batch")
		if batch == nil || len(batch.Events()) != 2 || batch.Events()[1].Name != "B" || batch.Status().Description != "error" {
			t.Errorf("batch span %+v", batch)
		}
		if v, _ := attrOf(batch, "db.operation.batch.size"); v.AsInt64() != 2 {
			t.Errorf("batch size %v", v.String())
		}
		cp := named(rec.Ended(), "COPY seats")
		if v, _ := attrOf(cp, "db.rows"); cp == nil || v.AsInt64() != 5 {
			t.Errorf("COPY span %+v", cp)
		}
	})

	// pgx gives a batch no row count: a batch that succeeds carries no
	// db.rows (an empty tag would read as 0 rows).
	t.Run("a batch has no db.rows", func(t *testing.T) {
		tp, rec := recording(t)
		tr := NewDBTracer(tp)
		ctx, parent := inSpan(tp)
		bctx := tr.TraceBatchStart(ctx, nil, pgx.TraceBatchStartData{Batch: &pgx.Batch{}})
		tr.TraceBatchEnd(bctx, nil, pgx.TraceBatchEndData{})
		parent.End()
		batch := named(rec.Ended(), "batch")
		if batch == nil || batch.Status().Code != codes.Unset {
			t.Fatalf("batch span %+v", batch)
		}
		if _, ok := attrOf(batch, "db.rows"); ok {
			t.Errorf("a batch span carries db.rows")
		}
	})
}

// TestDBTracerWithPostgres: a pool with the tracer runs a sqlc-style query
// inside a span; checks the span is named by its sqlc name. Skips without
// DATABASE_URL.
func TestDBTracerWithPostgres(t *testing.T) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set")
	}
	tp, rec := recording(t)
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tracer = NewDBTracer(tp)
	ctx, parent := inSpan(tp)
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var n int
	if err := conn.QueryRow(ctx, "-- name: ProbeTracing :one\nSELECT $1::int", 7).Scan(&n); err != nil || n != 7 {
		t.Fatalf("query: %v, %d", err, n)
	}
	_, err = conn.Exec(ctx, "SELECT 1/0")
	if err == nil {
		t.Fatal("division by zero succeeded")
	}
	parent.End()
	if s := named(rec.Ended(), "ProbeTracing"); s == nil || s.Parent().SpanID() != parent.SpanContext().SpanID() {
		t.Errorf("no ProbeTracing span under the caller's: %v", rec.Ended())
	}
	if s := named(rec.Ended(), "SELECT"); s == nil || s.Status().Description != "SQLSTATE 22012" {
		t.Errorf("failed query's span %v", s)
	}
}

// replyError is a Redis error reply, as go-redis returns them.
type replyError string

func (e replyError) Error() string { return string(e) }
func (replyError) RedisError()     {}

func TestRedisHook(t *testing.T) {
	tp, rec := recording(t)
	h := NewRedisHook(tp, "cache")
	ctx, parent := inSpan(tp)
	call := func(err error, args ...any) {
		_ = h.ProcessHook(func(context.Context, redis.Cmder) error { return err })(ctx, redis.NewStringCmd(ctx, args...))
	}
	call(nil, "get", "catalog:layout:v2:1")
	call(redis.Nil, "get", "missing")
	call(replyError("WRONGTYPE Operation against a key holding the wrong kind of value"), "incr", "k")
	call(context.DeadlineExceeded, "set", "k", "v")
	cmds := []redis.Cmder{redis.NewStringCmd(ctx, "get", "a"), redis.NewStringCmd(ctx, "get", "b")}
	cmds[0].SetErr(redis.Nil)
	_ = h.ProcessPipelineHook(func(context.Context, []redis.Cmder) error { return nil })(ctx, cmds)
	failing := []redis.Cmder{redis.NewStringCmd(ctx, "get", "a")}
	failing[0].SetErr(replyError("NOSCRIPT No matching script"))
	_ = h.ProcessPipelineHook(func(context.Context, []redis.Cmder) error { return nil })(ctx, failing)
	// Outside a recorded span: nothing.
	_ = h.ProcessHook(func(context.Context, redis.Cmder) error { return nil })(context.Background(), redis.NewStringCmd(ctx, "get", "x"))
	parent.End()

	var got []string
	for _, s := range rec.Ended() {
		if s.Name() == "parent" {
			continue
		}
		got = append(got, s.Name()+"="+s.Status().Description)
		if s.Parent().SpanID() != parent.SpanContext().SpanID() {
			t.Errorf("%s: not a child of the caller's span", s.Name())
		}
		for _, kv := range s.Attributes() {
			if strings.Contains(kv.Value.String(), "catalog") {
				t.Errorf("%s carries the key: %s", s.Name(), kv.Key)
			}
		}
	}
	want := []string{"cache GET=", "cache GET=", "cache INCR=WRONGTYPE", "cache SET=timeout", "cache pipeline=", "cache pipeline=NOSCRIPT"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("spans %q, want %q", got, want)
	}
}

func TestStartJob(t *testing.T) {
	tp, rec := recording(t)
	ctx, parent := inSpan(tp)
	_, end := StartJob(ctx, tp, "hold-expiry")
	end(nil)
	parent.End()
	ok := named(rec.Ended(), "job hold-expiry")
	if ok == nil || ok.Parent().IsValid() || ok.Status().Code == codes.Error {
		t.Errorf("job span %v: want a root, not failed", ok)
	}
	if v, _ := attrOf(ok, "job.name"); v.String() != "hold-expiry" {
		t.Errorf("job.name = %q", v.String())
	}

	// A failed run's status, as the worker's metrics judge it.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithTimeout(context.Background(), 0)
	defer cancel2()
	<-expired.Done()
	writeTimeout := fmt.Errorf("write failed: %w", &net.OpError{Op: "write", Err: os.ErrDeadlineExceeded})
	for _, tt := range []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{"stopped by the shutdown", cancelled, context.Canceled, "canceled"},
		{"a query cut mid-write by the shutdown", cancelled, writeTimeout, "canceled"},
		{"a real error during the shutdown", cancelled, errors.New("database down"), "error"},
		{"a cancellation while still running", context.Background(), context.Canceled, "error"},
		{"its own deadline", expired, context.DeadlineExceeded, "timeout"},
		{"another error past its deadline", expired, errors.New("database down"), "error"},
		{"a deadline error before its deadline", context.Background(), context.DeadlineExceeded, "error"},
		{"a panic", context.Background(), ErrPanic, "panic"},
	} {
		tp, rec := recording(t)
		_, end := StartJob(tt.ctx, tp, "job")
		end(tt.err)
		if s := rec.Ended()[0]; s.Status().Code != codes.Error || s.Status().Description != tt.want {
			t.Errorf("%s: status %v, want error %q", tt.name, s.Status(), tt.want)
		}
	}
}
