package worker

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
)

// jobWrappers wraps each job's function twice: in its metrics (3b) and,
// inside them, in a trace per run (3c), "job hold-expiry", which every
// query, Redis call and provider call of that run belongs to.
type jobWrappers struct {
	m  *workerMetrics
	tp trace.TracerProvider
}

// every wraps a RunEvery job's function.
func (w jobWrappers) every(job string, fn func(context.Context) error) func(context.Context) error {
	return w.m.every(job, func(ctx context.Context) (err error) {
		ctx, end := tracing.StartJob(ctx, w.tp, job)
		defer endJobSpan(end, &err)
		return fn(ctx)
	})
}

// scheduled wraps a RunScheduled job's function.
func (w jobWrappers) scheduled(job string, fn func(context.Context) (time.Duration, error)) func(context.Context) (time.Duration, error) {
	return w.m.scheduled(job, func(ctx context.Context) (wait time.Duration, err error) {
		ctx, end := tracing.StartJob(ctx, w.tp, job)
		defer endJobSpan(end, &err)
		return fn(ctx)
	})
}

// endJobSpan ends a run's span with its error, or tracing.ErrPanic when
// the run panicked, and lets the panic go on (to the metrics, then to jobs,
// which log it).
func endJobSpan(end func(error), err *error) {
	if p := recover(); p != nil {
		end(tracing.ErrPanic)
		panic(p)
	}
	end(*err)
}
