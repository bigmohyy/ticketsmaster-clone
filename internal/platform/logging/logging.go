// Package logging creates the application's logger.
package logging

import (
	"context"
	"io"
	"log/slog"
	"slices"

	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// New returns a logger that writes lines of at least the given level to out:
//   - development: readable text lines;
//   - anything else: JSON, one object per line, so log tools can search and
//     filter by field.
//
// Every log call made with a context (slog.InfoContext and friends) adds the
// request ID from that context, if there is one, as "request_id", the
// trace and span IDs of a recorded span in it as "trace_id" and "span_id",
// and the logged-in user's ID, if there is one, as "user_id".
func New(env string, level slog.Level, out io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}

	var h slog.Handler
	if env == "development" {
		h = slog.NewTextHandler(out, opts)
	} else {
		h = slog.NewJSONHandler(out, opts)
	}
	return slog.New(contextHandler{Handler: h})
}

// userIDKey is the attribute the logged-in user's ID is logged under.
const userIDKey = "user_id"

// contextHandler wraps another slog handler and adds values stored in the
// context (see package reqctx) to every record before passing it on.
//
// Only calls that pass a context (InfoContext etc.) can be enriched: the
// context carries the request ID, plain slog.Info(...) cannot.
//
// request_id and user_id always go at the top level of the line, also from
// a logger with an open group (logger.WithGroup("g")): nested as
// g.request_id they would be missed by anyone searching for a request, and
// a grouped call passing its own user_id would leave the line without a
// top-level one (found in review). So once a group is opened, the handler
// keeps the groups and the attributes added after them (pending) and only
// applies them when a record is written, after the context values have
// gone in at the top level. Loggers without groups, the only kind used
// today, pay nothing for this.
type contextHandler struct {
	// Handler has every attribute added before the first group applied.
	slog.Handler
	// pending are the groups (and the attributes added inside them), in
	// order, applied to Handler at each Handle.
	pending []handlerOp
	// hasUserID is true once logger.With(...) has added a top-level
	// user_id itself: the one from the context is then left out, never
	// written twice.
	hasUserID bool
}

// handlerOp is one WithGroup (group != "") or WithAttrs (attrs) call made
// after the first group was opened.
type handlerOp struct {
	group string
	attrs []slog.Attr
}

// Handle adds the request ID and the user ID at the top level, then lets
// the wrapped handler write the record. A user_id already at the top level
// (from logger.With, or the call itself when no group is open) is kept
// alone.
func (h contextHandler) Handle(ctx context.Context, rec slog.Record) error {
	var top []slog.Attr
	if id := reqctx.RequestID(ctx); id != "" {
		top = append(top, slog.String("request_id", id))
	}
	// The trace the line belongs to (step 3c), only while its span is being
	// recorded here: the ID of a trace that was not sampled, or of a
	// caller's span this program only carries (never recorded by us),
	// would lead nowhere.
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		sc := span.SpanContext()
		top = append(top, slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	// The user first: without one (most log calls outside a logged-in
	// request), the record's attributes needn't be searched at all. Inside a
	// group, the call's own attributes are nested, so they can't clash with
	// a top-level user_id.
	if id, ok := reqctx.UserID(ctx); ok && !h.hasUserID && (len(h.pending) > 0 || !hasAttr(rec, userIDKey)) {
		top = append(top, slog.Int64(userIDKey, id))
	}

	if len(h.pending) == 0 {
		rec.AddAttrs(top...)
		return h.Handler.Handle(ctx, rec)
	}
	out := h.Handler
	if len(top) > 0 {
		out = out.WithAttrs(top)
	}
	for _, op := range h.pending {
		if op.group != "" {
			out = out.WithGroup(op.group)
		} else {
			out = out.WithAttrs(op.attrs)
		}
	}
	return out.Handle(ctx, rec)
}

// hasAttr reports whether rec has an attribute named key (at the record's
// own level).
func hasAttr(rec slog.Record, key string) bool {
	found := false
	rec.Attrs(func(a slog.Attr) bool {
		found = a.Key == key
		return !found // stop at the first match
	})
	return found
}

// WithAttrs and WithGroup must return a contextHandler again. Otherwise a
// logger made with logger.With(...) would silently stop adding request IDs.

// WithAttrs returns a handler that also adds attrs to every record.
func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	if len(h.pending) > 0 {
		h.pending = append(slices.Clip(h.pending), handlerOp{attrs: attrs})
		return h
	}
	hasUserID := h.hasUserID
	for _, a := range attrs {
		hasUserID = hasUserID || a.Key == userIDKey
	}
	return contextHandler{Handler: h.Handler.WithAttrs(attrs), hasUserID: hasUserID}
}

// WithGroup returns a handler that nests later attributes under name. The
// group is applied at Handle, after the context values (see contextHandler).
func (h contextHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h // slog: an empty group name changes nothing
	}
	h.pending = append(slices.Clip(h.pending), handlerOp{group: name})
	return h
}
