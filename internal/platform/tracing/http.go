package tracing

import (
	"net/http"
	"slices"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/routing"
)

// Incoming says what a server does with the trace context (traceparent) a
// request carries.
type Incoming int

const (
	// LinkIncoming starts a new trace for the request, with our IDs and our
	// sampling decision, and records the caller's context, if any, as a
	// link (T1): for every request anyone can send (the public API,
	// fakepay's routes a fan's browser calls), so no one can choose our
	// trace IDs or force their requests to be recorded. fakepay's webhook
	// still connects: the API's span links to the delivery.
	LinkIncoming Incoming = iota
	// ContinueIncoming joins the caller's trace (and its sampling
	// decision): only for requests only our own services send (fakepay's
	// routes behind the API key).
	ContinueIncoming
)

// IncomingPolicy decides, before routing, what one request's trace
// context is worth.
type IncomingPolicy func(*http.Request) Incoming

// Always is the policy deciding the same for every request.
func Always(in Incoming) IncomingPolicy {
	return func(*http.Request) Incoming { return in }
}

// propagator reads and writes the W3C traceparent header; never
// OpenTelemetry's global one.
var propagator = propagation.TraceContext{}

// Middleware records a span for every request but those to skip (exact
// paths: the health checks, polled every few seconds), named by method and
// route ("POST /api/v1/holds", routing.Pattern: a request refused before
// routing still gets its route), with the method, route, status, request ID
// and API error code. A 5xx marks it failed; so does a panic nothing below
// recovered, recorded as the 500 it becomes and raised again. Put it after
// RequestID (so its spans carry the ID) and before LogRequests (so the log
// line carries the trace). Its order with the metrics middleware doesn't
// matter: whichever runs first creates the outcome slot
// (reqctx.WithOutcomeSlot) and the other reuses it, so both read the same
// error code.
func Middleware(tp trace.TracerProvider, policy IncomingPolicy, skip ...string) func(http.Handler) http.Handler {
	tracer := tp.Tracer(instrumentation)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slices.Contains(skip, r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			ctx := r.Context()
			remote := trace.SpanContextFromContext(propagator.Extract(ctx, propagation.HeaderCarrier(r.Header)))
			opts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}
			parent := ctx
			switch {
			case !remote.IsValid():
				opts = append(opts, trace.WithNewRoot())
			case policy(r) == ContinueIncoming:
				parent = trace.ContextWithRemoteSpanContext(ctx, remote)
			default:
				// Only the IDs: a tracestate is the caller's text (up to
				// 32 members), never copied into our span.
				opts = append(opts, trace.WithNewRoot(),
					trace.WithLinks(trace.Link{SpanContext: remote.WithTraceState(trace.TraceState{})}))
			}
			// The name is set once the route is known (below).
			ctx, span := tracer.Start(parent, "HTTP", opts...)
			defer span.End()
			if !span.IsRecording() {
				// Not sampled: the context still carries the decision to
				// whatever this request calls.
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			r, rctx := routing.WithRouteContext(r.WithContext(reqctx.WithOutcomeSlot(ctx)))
			rec := routing.NewStatusRecorder(w)
			defer func() {
				p := recover()
				status := rec.Status()
				if p != nil {
					status = http.StatusInternalServerError
				}
				method, route := routing.Method(r.Method), routing.Pattern(rctx, r)
				span.SetName(method + " " + route)
				span.SetAttributes(
					attribute.String("http.request.method", method),
					attribute.String("http.route", route),
					attribute.Int("http.response.status_code", status),
				)
				if id := reqctx.RequestID(r.Context()); id != "" {
					span.SetAttributes(attribute.String("request_id", id))
				}
				code, _ := reqctx.Outcome(r.Context())
				if p != nil {
					code = "internal_error"
				}
				if code != "" {
					span.SetAttributes(attribute.String("error.code", code))
				}
				if status >= http.StatusInternalServerError {
					span.SetStatus(codes.Error, http.StatusText(status))
				}
				if p != nil {
					panic(p)
				}
			}()
			next.ServeHTTP(rec, r)
		})
	}
}

// Transport records a client span around every request base sends (nil:
// http.DefaultTransport), named by method and peer ("POST fakepay"), and
// puts the trace context in its traceparent header, so the server called
// can continue or link it. Without a span in the request's context (fakepay
// delivering a webhook), the span starts a trace of its own. A 4xx or 5xx
// answer marks it failed. The span ends when the response's headers arrive.
func Transport(tp trace.TracerProvider, peer string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{tracer: tp.Tracer(instrumentation), peer: peer, base: base}
}

type transport struct {
	tracer trace.Tracer
	peer   string
	base   http.RoundTripper
}

// RoundTrip sends req through the base transport inside a client span.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	method := routing.Method(req.Method)
	ctx, span := t.tracer.Start(req.Context(), method+" "+t.peer,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("http.request.method", method),
			attribute.String("server.address", req.URL.Hostname()),
		))
	defer span.End()
	if span.SpanContext().IsValid() {
		// A RoundTripper must not change the request it was given.
		req = req.Clone(ctx)
		propagator.Inject(ctx, propagation.HeaderCarrier(req.Header))
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		span.SetStatus(codes.Error, errorClass(err))
		return resp, err
	}
	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	// A refusal is a failure of the call, from the caller's side (3c
	// fixes): a 409 from the provider is as much an error as a 500.
	if resp.StatusCode >= http.StatusBadRequest {
		span.SetStatus(codes.Error, http.StatusText(resp.StatusCode))
	}
	return resp, nil
}
