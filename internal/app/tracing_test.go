package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
)

// A provider a test passes in is the program's, and stop leaves it alone
// (the test owns it): a span after stop is still recorded.
func TestTracingUsesTheInjectedProvider(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	injected := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	env := Env{TracerProvider: injected}
	tp, stop, err := env.Tracing(context.Background(), slog.New(slog.DiscardHandler), tracing.Config{Endpoint: "http://127.0.0.1:1", SampleRatio: 1}, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	if tp != injected {
		t.Fatal("not the injected provider")
	}
	stop()
	_, span := tp.Tracer("t").Start(context.Background(), "after stop")
	span.End()
	if n := len(rec.Ended()); n != 1 {
		t.Errorf("%d spans after stop, want 1: stop shut the test's provider down", n)
	}
}

// A provider built from the settings sends the spans not sent yet when
// stop is called: a span ended just before stop reaches the collector,
// within stop.
func TestTracingStopSendsTheLastSpans(t *testing.T) {
	var exports atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/traces" {
			exports.Add(1)
		}
	}))
	defer collector.Close()
	tp, stop, err := Env{}.Tracing(context.Background(), slog.New(slog.DiscardHandler), tracing.Config{Endpoint: collector.URL, SampleRatio: 1}, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	_, span := tp.Tracer("t").Start(context.Background(), "last")
	span.End()
	if exports.Load() != 0 {
		t.Fatal("sent before stop: the batch's delay is 5 s, so this test proves nothing")
	}
	stop()
	if exports.Load() == 0 {
		t.Error("stop didn't send the last span")
	}
}
