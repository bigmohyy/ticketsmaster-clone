package tracing

import (
	"context"
	"errors"
	"strings"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// RedisHook is a go-redis hook recording a span for every command (and
// pipeline) sent inside a recorded span, named by the client and the
// command ("cache GET", "limits EVALSHA"); never the keys or values. A miss
// (redis.Nil) is no failure. Calls a breaker skips never reach the client,
// so they record nothing (the metrics count them).
type RedisHook struct {
	tracer trace.Tracer
	client string
}

// NewRedisHook returns a hook recording through tp, its spans named after
// client ("cache", "limits").
func NewRedisHook(tp trace.TracerProvider, client string) RedisHook {
	return RedisHook{tracer: tp.Tracer(instrumentation), client: client}
}

var _ redis.Hook = RedisHook{}

// DialHook leaves dials alone: a dial happens inside a command's span.
func (h RedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

// ProcessHook records one command.
func (h RedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if !trace.SpanFromContext(ctx).IsRecording() {
			return next(ctx, cmd)
		}
		ctx, span := h.start(ctx, strings.ToUpper(cmd.Name()))
		defer span.End()
		err := next(ctx, cmd)
		setRedisStatus(span, err)
		return err
	}
}

// ProcessPipelineHook records a pipeline (or MULTI/EXEC) as one span,
// "cache pipeline", with its number of commands.
func (h RedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if !trace.SpanFromContext(ctx).IsRecording() {
			return next(ctx, cmds)
		}
		ctx, span := h.start(ctx, "pipeline", attribute.Int("db.operation.batch.size", len(cmds)))
		defer span.End()
		err := next(ctx, cmds)
		if err == nil {
			for _, cmd := range cmds {
				if cmd.Err() != nil && !errors.Is(cmd.Err(), redis.Nil) {
					err = cmd.Err()
					break
				}
			}
		}
		setRedisStatus(span, err)
		return err
	}
}

func (h RedisHook) start(ctx context.Context, op string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	attrs = append(attrs, attribute.String("db.system.name", "redis"))
	return h.tracer.Start(ctx, h.client+" "+op, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
}

// setRedisStatus marks span failed for err, but for a miss. A reply error
// (WRONGTYPE, NOSCRIPT...) shows only its first word.
func setRedisStatus(span trace.Span, err error) {
	if err == nil || errors.Is(err, redis.Nil) {
		return
	}
	var reply redis.Error
	if errors.As(err, &reply) {
		prefix, _, _ := strings.Cut(reply.Error(), " ")
		span.SetStatus(codes.Error, word(prefix))
		return
	}
	span.SetStatus(codes.Error, errorClass(err))
}
