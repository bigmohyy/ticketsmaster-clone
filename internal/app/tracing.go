package app

import (
	"context"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/buildinfo"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
)

// tracingShutdownTimeout bounds sending the last spans as a program ends: a
// collector that is down never holds the exit up for longer.
const tracingShutdownTimeout = 5 * time.Second

// Tracing returns the program's tracer provider (step 3c, T4: passed to
// everything that records, never OpenTelemetry's global one): the one in
// env.TracerProvider when a test passes one (the test owns it, so stop does
// nothing), else one built from cfg for service (a no-op one when cfg has
// no endpoint). Call stop once, as Run ends, after everything that records
// has stopped: it sends the spans not sent yet. With env.DefaultLogger
// (main), OpenTelemetry's own errors go to the program's log.
func (env Env) Tracing(ctx context.Context, logger *slog.Logger, cfg tracing.Config, service, deployEnv string) (tp trace.TracerProvider, stop func(), err error) {
	if env.TracerProvider != nil {
		return env.TracerProvider, func() {}, nil
	}
	if env.DefaultLogger {
		tracing.SetErrorLogger()
	}
	tp, shutdown, err := tracing.New(ctx, cfg, tracing.Service{Name: service, Version: buildinfo.Version(), Env: deployEnv})
	if err != nil {
		return nil, nil, err
	}
	if cfg.Endpoint != "" {
		logger.Info("tracing on", "sample_ratio", cfg.SampleRatio)
	}
	return tp, func() {
		// A fresh context: Run's own has usually ended by now.
		ctx, cancel := context.WithTimeout(context.Background(), tracingShutdownTimeout)
		defer cancel()
		if err := shutdown(ctx); err != nil {
			logger.Warn("tracing: the last spans were not all sent", "error", err)
		}
	}, nil
}
