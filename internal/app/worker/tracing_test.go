package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// Each job run is a trace of its own (step 3c), ended with the run's
// result, a panic included (which still reaches the caller), and counted
// by the metrics as before.
func TestJobWrappersTraceEachRun(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	reg := prometheus.NewRegistry()
	w := jobWrappers{m: newWorkerMetrics(reg, "job"), tp: tp}

	var insideRecorded bool
	_ = w.every("job", func(ctx context.Context) error {
		insideRecorded = trace.SpanFromContext(ctx).IsRecording()
		return nil
	})(context.Background())
	_ = w.every("job", func(context.Context) error { return errors.New("database down") })(context.Background())
	_, _ = w.scheduled("job", func(context.Context) (time.Duration, error) { return time.Second, context.DeadlineExceeded })(context.Background())
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic didn't reach the caller")
			}
		}()
		_ = w.every("job", func(context.Context) error { panic("bug") })(context.Background())
	}()

	if !insideRecorded {
		t.Error("the run's context isn't inside its span")
	}
	var got []string
	for _, s := range rec.Ended() {
		if s.Name() != "job job" || s.Parent().IsValid() {
			t.Errorf("span %q, parent %v: want a root named \"job job\"", s.Name(), s.Parent())
		}
		got = append(got, s.Status().Description)
	}
	// The third returned a deadline error without reaching its deadline:
	// an error, as the metrics count it.
	want := []string{"", "error", "error", "panic"}
	if len(got) != len(want) {
		t.Fatalf("statuses %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("run %d status %q, want %q", i, got[i], want[i])
		}
	}
	if n, _ := value(t, reg, "worker_job_runs_total", map[string]string{"job_name": "job", "result": runPanic}); n != 1 {
		t.Errorf("panics counted %v, want 1", n)
	}
}
