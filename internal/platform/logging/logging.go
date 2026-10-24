// Package logging creates the application's logger.
package logging

import (
	"context"
	"io"
	"log/slog"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// New returns a logger suited to the environment:
//   - development: readable text lines, including debug messages;
//   - anything else: JSON, one object per line, from info level up, so log
//     tools can search and filter by field.
//
// Every log call made with a context (slog.InfoContext and friends) adds the
// request ID from that context, if there is one, as "request_id".
func New(env string, out io.Writer) *slog.Logger {
	var h slog.Handler
	if env == "development" {
		h = slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})
	} else {
		h = slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelInfo})
	}
	return slog.New(contextHandler{h})
}

// contextHandler wraps another slog handler and adds values stored in the
// context (see package reqctx) to every record before passing it on.
//
// Only calls that pass a context benefit: slog.InfoContext(ctx, ...) adds
// the request ID, plain slog.Info(...) cannot.
type contextHandler struct {
	slog.Handler
}

// Handle adds the request ID, then lets the wrapped handler write the record.
func (h contextHandler) Handle(ctx context.Context, rec slog.Record) error {
	if id := reqctx.RequestID(ctx); id != "" {
		rec.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, rec)
}

// WithAttrs and WithGroup must return a contextHandler again. Otherwise a
// logger made with logger.With(...) would silently stop adding request IDs.

// WithAttrs returns a handler that also adds attrs to every record.
func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return contextHandler{h.Handler.WithAttrs(attrs)}
}

// WithGroup returns a handler that nests later attributes under name.
// The request ID is added at the time of logging, so it is nested too.
func (h contextHandler) WithGroup(name string) slog.Handler {
	return contextHandler{h.Handler.WithGroup(name)}
}
