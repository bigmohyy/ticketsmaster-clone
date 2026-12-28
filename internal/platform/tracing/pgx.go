package tracing

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// DBTracer records a span for every query, batch and COPY pgx runs inside
// a recorded span (a request or a job run; queries outside one, such as
// the pool's own, record nothing). A query's span is named by its sqlc name
// ("ClaimTickets", from the "-- name:" line sqlc puts first), else its
// first keyword ("BEGIN", "SET"); it never carries the SQL text or the
// arguments. A failed query's status is its SQLSTATE ("SQLSTATE 40P01"),
// never the message, which can quote a value. Set it as
// database.Options.Tracer.
type DBTracer struct {
	tracer trace.Tracer
}

// NewDBTracer returns a DBTracer recording through tp.
func NewDBTracer(tp trace.TracerProvider) *DBTracer {
	return &DBTracer{tracer: tp.Tracer(instrumentation)}
}

var (
	_ pgx.QueryTracer    = (*DBTracer)(nil)
	_ pgx.BatchTracer    = (*DBTracer)(nil)
	_ pgx.CopyFromTracer = (*DBTracer)(nil)
)

// dbSpanKey marks the context of a span DBTracer started, so the matching
// end call finds it (and never ends the caller's span instead).
type dbSpanKey struct{}

// recorded reports whether ctx's span is recorded: the start functions
// check it before working out a name, so a query outside a recorded span
// costs nothing.
func recorded(ctx context.Context) bool {
	return trace.SpanFromContext(ctx).IsRecording()
}

// start starts a span named name under ctx's span (the caller has checked
// recorded).
func (t *DBTracer) start(ctx context.Context, name string, attrs ...attribute.KeyValue) context.Context {
	attrs = append(attrs, attribute.String("db.system.name", "postgresql"))
	ctx, span := t.tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
	return context.WithValue(ctx, dbSpanKey{}, span)
}

// end ends the span start put in ctx, if any, with the result; db.rows
// only when withRows (a batch's tag is empty, not a count).
func end(ctx context.Context, tag pgconn.CommandTag, err error, withRows bool) {
	span, ok := ctx.Value(dbSpanKey{}).(trace.Span)
	if !ok {
		return
	}
	defer span.End()
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			span.SetAttributes(attribute.String("db.response.status_code", pgErr.Code))
			span.SetStatus(codes.Error, "SQLSTATE "+pgErr.Code)
			return
		}
		span.SetStatus(codes.Error, errorClass(err))
		return
	}
	if withRows {
		span.SetAttributes(attribute.Int64("db.rows", tag.RowsAffected()))
	}
}

// TraceQueryStart starts a query's span.
func (t *DBTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !recorded(ctx) {
		return ctx
	}
	return t.start(ctx, QueryName(data.SQL))
}

// TraceQueryEnd ends it.
func (t *DBTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	end(ctx, data.CommandTag, data.Err, true)
}

// TraceBatchStart starts a batch's span, "batch".
func (t *DBTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	if !recorded(ctx) {
		return ctx
	}
	n := 0
	if data.Batch != nil {
		n = data.Batch.Len()
	}
	return t.start(ctx, "batch", attribute.Int("db.operation.batch.size", n))
}

// TraceBatchQuery records each query of the batch as an event, by name.
func (t *DBTracer) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if span, ok := ctx.Value(dbSpanKey{}).(trace.Span); ok {
		span.AddEvent(QueryName(data.SQL))
	}
}

// TraceBatchEnd ends the batch's span, without db.rows (pgx gives a batch
// no count).
func (t *DBTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	end(ctx, pgconn.CommandTag{}, data.Err, false)
}

// TraceCopyFromStart starts a COPY's span, "COPY table".
func (t *DBTracer) TraceCopyFromStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceCopyFromStartData) context.Context {
	if !recorded(ctx) {
		return ctx
	}
	return t.start(ctx, "COPY "+strings.Join(data.TableName, "."))
}

// TraceCopyFromEnd ends it.
func (t *DBTracer) TraceCopyFromEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceCopyFromEndData) {
	end(ctx, data.CommandTag, data.Err, true)
}

// QueryName is a query's span name: the sqlc name from its first line
// ("-- name: GetEvent :one" → "GetEvent"), else its first keyword in upper
// case ("begin" → "BEGIN"), else "query". Only letters, digits and _ are
// kept, at most 64 of them, so no part of a value can get in.
func QueryName(sql string) string {
	s := strings.TrimSpace(sql)
	if rest, ok := strings.CutPrefix(s, "-- name:"); ok {
		line, _, _ := strings.Cut(rest, "\n")
		if name := word(strings.TrimSpace(line)); name != "" {
			return name
		}
	}
	if name := word(s); name != "" {
		return strings.ToUpper(name)
	}
	return "query"
}

// word is the leading run of letters, digits and _ in s, at most 64 long.
func word(s string) string {
	n := 0
	for n < len(s) && n < 64 {
		c := s[n]
		if c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			break
		}
		n++
	}
	return s[:n]
}
