package tracing

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/jobs"
)

// StartJob starts the root span of one run of a background job ("job
// hold-expiry"), and returns the context to run it in and the function that
// ends the span with the run's error (nil: success). A failed run's status
// says why, as the worker's metrics judge it (3c fixes): "canceled" when
// the shutdown cancelled ctx and the error is that cancellation
// (jobs.CancellationError: a query cut mid-write included), "timeout" when
// the run reached its own deadline and returned it, "panic" for ErrPanic,
// else "error".
func StartJob(ctx context.Context, tp trace.TracerProvider, job string) (context.Context, func(error)) {
	runCtx := ctx
	ctx, span := tp.Tracer(instrumentation).Start(ctx, "job "+job,
		trace.WithNewRoot(),
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attribute.String("job.name", job)))
	return ctx, func(err error) {
		if err != nil {
			span.SetStatus(codes.Error, jobErrorClass(runCtx, err))
		}
		span.End()
	}
}

// jobErrorClass is a failed run's status, by the rules of the worker's
// job metrics (internal/app/worker/metrics.go: stopped, timeout, panic,
// error).
func jobErrorClass(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, ErrPanic):
		return "panic"
	case errors.Is(ctx.Err(), context.Canceled) && jobs.CancellationError(err):
		return "canceled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "error"
}
