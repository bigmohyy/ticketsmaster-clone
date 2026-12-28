// Package tracing records traces (Phase 2 step 3, build step 3c) with
// OpenTelemetry: one provider per program, passed explicitly (T4, never
// OpenTelemetry's global one), and small adapters of our own (T2) for the
// HTTP servers, the HTTP clients, pgx, go-redis and the worker's jobs. Span
// names and attributes never carry query arguments, SQL text, Redis keys,
// raw paths or error messages: only route patterns, sqlc query names,
// command names, status codes and SQLSTATEs.
package tracing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// instrumentation names the tracer of every span this package starts.
const instrumentation = "github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"

// Config is the tracing settings every program reads (T3).
type Config struct {
	// Endpoint is the OTLP/HTTP collector's base URL, such as Jaeger's
	// http://localhost:4318 (OTEL_EXPORTER_OTLP_ENDPOINT; spans go to its
	// /v1/traces, as OpenTelemetry's own variable means). Empty: tracing is
	// off, and nothing is recorded or sent.
	Endpoint string
	// SampleRatio is the share of new traces recorded, 0 to 1
	// (TRACE_SAMPLE_RATIO, default 1: every trace). A trace continued from
	// a caller follows the caller's decision.
	SampleRatio float64
}

// ReadConfig reads OTEL_EXPORTER_OTLP_ENDPOINT and TRACE_SAMPLE_RATIO
// through getenv, returning every problem. In production the endpoint must
// be https (3c fixes): spans name our routes, queries and errors, and the
// collector's credentials travel with them. The endpoint is never echoed in
// an error (a URL can hold credentials).
func ReadConfig(getenv func(string) string, production bool) (Config, []error) {
	var errs []error
	cfg := Config{Endpoint: strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_ENDPOINT")), SampleRatio: 1}
	if cfg.Endpoint != "" {
		u, err := url.Parse(cfg.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, errors.New("OTEL_EXPORTER_OTLP_ENDPOINT must be an http:// or https:// base URL without a query, like http://localhost:4318"))
		} else {
			// Every problem of a well-formed URL, reported together.
			if strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/v1/traces") {
				// New adds /v1/traces itself: the full URL would send to
				// /v1/traces/v1/traces and lose every span.
				errs = append(errs, errors.New("OTEL_EXPORTER_OTLP_ENDPOINT must be the collector's base URL, like http://localhost:4318, without /v1/traces (added by the program)"))
			}
			if production && u.Scheme != "https" {
				errs = append(errs, errors.New("OTEL_EXPORTER_OTLP_ENDPOINT must be https in production"))
			}
			if u.User != nil {
				// Credentials go in OTEL_EXPORTER_OTLP_HEADERS (read by the
				// exporter itself), so the URL, which the exporter's errors
				// quote, is never a secret.
				errs = append(errs, errors.New("OTEL_EXPORTER_OTLP_ENDPOINT must not hold credentials: put them in OTEL_EXPORTER_OTLP_HEADERS"))
			}
		}
	}
	if raw := strings.TrimSpace(getenv("TRACE_SAMPLE_RATIO")); raw != "" {
		r, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(r) || r < 0 || r > 1 {
			errs = append(errs, fmt.Errorf("TRACE_SAMPLE_RATIO must be a number from 0 to 1, got %q", raw))
		} else {
			cfg.SampleRatio = r
		}
	}
	return cfg, errs
}

// Service names the program in its spans' resource.
type Service struct {
	Name    string // service.name: ticketsmaster-api, ticketsmaster-worker, fakepay
	Version string // service.version: the git commit
	Env     string // deployment.environment.name: ENV
}

// New builds a program's provider from cfg: a no-op one when cfg.Endpoint
// is empty, else one sending batches of spans to the endpoint, sampling new
// traces at cfg.SampleRatio and following a caller's decision otherwise.
// shutdown sends the spans not sent yet and stops the provider; call it
// once, as the program ends, with a deadline. Nothing connects here: an
// unreachable collector only loses spans (reported through OpenTelemetry's
// error handler: SetErrorLogger), never stops the program.
func New(ctx context.Context, cfg Config, svc Service) (tp trace.TracerProvider, shutdown func(context.Context) error, err error) {
	if cfg.Endpoint == "" {
		return noop.NewTracerProvider(), func(context.Context) error { return nil }, nil
	}
	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(tracesURL(cfg.Endpoint)))
	if err != nil {
		return nil, nil, fmt.Errorf("create the trace exporter: %w", err)
	}
	p := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(svc.resource()),
		sdktrace.WithSampler(Sampler(cfg.SampleRatio)),
	)
	return p, p.Shutdown, nil
}

// Sampler records ratio of new traces and follows the caller's decision
// for a continued one, so a trace is kept or dropped whole across services.
func Sampler(ratio float64) sdktrace.Sampler {
	return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
}

// resource describes the program in every span it sends.
func (svc Service) resource() *resource.Resource {
	return resource.NewSchemaless(
		attribute.String("service.name", svc.Name),
		attribute.String("service.version", svc.Version),
		attribute.String("deployment.environment.name", svc.Env),
	)
}

// SetErrorLogger sends OpenTelemetry's errors (spans that couldn't be sent:
// the collector down or refusing them) to the default logger at WARN, at
// most one line a minute, with the number left out. It sets OpenTelemetry's
// global error handler, which would otherwise print to stderr on every
// failed batch, so only a program's main calls it (app.Env.DefaultLogger),
// as it sets slog's default.
func SetErrorLogger() {
	throttled := logging.NewThrottled(time.Minute, time.Now)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		throttled.Warn(context.Background(), "tracing: spans not sent", "error", err)
	}))
}

// tracesURL is the endpoint's traces path, as OpenTelemetry's own
// OTEL_EXPORTER_OTLP_ENDPOINT means it: the base URL plus /v1/traces.
func tracesURL(endpoint string) string {
	return strings.TrimRight(endpoint, "/") + "/v1/traces"
}

// ErrPanic is what a wrapper passes to a span's end function for a run
// that panicked (the panic itself goes on).
var ErrPanic = errors.New("panic")

// errorClass describes err for a span's status without its message (which
// can hold addresses, values or keys): panic, canceled, timeout, or error.
func errorClass(err error) string {
	if errors.Is(err, ErrPanic) {
		return "panic"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "error"
}
