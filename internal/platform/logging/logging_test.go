package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// logLine logs one message with a JSON logger and returns it decoded.
func logLine(t *testing.T, log func(l *slog.Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	log(New("production", slog.LevelInfo, &buf))

	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%s)", err, buf.String())
	}
	return line
}

func TestAddsRequestIDFromContext(t *testing.T) {
	ctx := reqctx.WithRequestID(context.Background(), "req-1")

	line := logLine(t, func(l *slog.Logger) { l.InfoContext(ctx, "hello") })

	if line["request_id"] != "req-1" {
		t.Errorf("request_id = %v, want req-1", line["request_id"])
	}
}

func TestNoRequestIDWithoutOne(t *testing.T) {
	tests := map[string]func(l *slog.Logger){
		"plain call":            func(l *slog.Logger) { l.Info("hello") },
		"context without an ID": func(l *slog.Logger) { l.InfoContext(context.Background(), "hello") },
	}
	for name, log := range tests {
		t.Run(name, func(t *testing.T) {
			line := logLine(t, log)
			if _, ok := line["request_id"]; ok {
				t.Errorf("unexpected request_id: %v", line["request_id"])
			}
		})
	}
}

func TestDerivedLoggersStillAddRequestID(t *testing.T) {
	ctx := reqctx.WithRequestID(context.Background(), "req-2")

	line := logLine(t, func(l *slog.Logger) {
		l.With("component", "worker").InfoContext(ctx, "hello")
	})

	if line["request_id"] != "req-2" {
		t.Errorf("request_id = %v, want req-2", line["request_id"])
	}
	if line["component"] != "worker" {
		t.Errorf("component = %v, want worker", line["component"])
	}
}

func TestAddsUserIDFromContext(t *testing.T) {
	ctx := reqctx.WithUserID(reqctx.WithUserSlot(context.Background()), 42)

	line := logLine(t, func(l *slog.Logger) { l.InfoContext(ctx, "hello") })

	if line["user_id"] != float64(42) {
		t.Errorf("user_id = %v, want 42", line["user_id"])
	}
}

func TestNoUserIDWithoutOne(t *testing.T) {
	tests := map[string]func(l *slog.Logger){
		"plain call":                func(l *slog.Logger) { l.Info("hello") },
		"context without a slot":    func(l *slog.Logger) { l.InfoContext(context.Background(), "hello") },
		"an empty slot (anonymous)": func(l *slog.Logger) { l.InfoContext(reqctx.WithUserSlot(context.Background()), "hello") },
	}
	for name, log := range tests {
		t.Run(name, func(t *testing.T) {
			line := logLine(t, log)
			if _, ok := line["user_id"]; ok {
				t.Errorf("unexpected user_id: %v", line["user_id"])
			}
		})
	}
}

// A call that passes user_id itself keeps only its own: the JSON line must
// not hold the key twice (encoding/json would silently keep the last one,
// so the raw text is checked).
func TestUserIDIsNeverWrittenTwice(t *testing.T) {
	ctx := reqctx.WithUserID(context.Background(), 42)
	tests := map[string]func(l *slog.Logger){
		"in the call":        func(l *slog.Logger) { l.InfoContext(ctx, "hello", "user_id", int64(7)) },
		"in logger.With":     func(l *slog.Logger) { l.With("user_id", int64(7)).InfoContext(ctx, "hello") },
		"With, then a group": func(l *slog.Logger) { l.With("user_id", int64(7)).WithGroup("g").InfoContext(ctx, "hello", "x", 1) },
	}
	for name, log := range tests {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			log(New("production", slog.LevelInfo, &buf))
			if n := strings.Count(buf.String(), `"user_id"`); n != 1 {
				t.Errorf("user_id written %d times, want once: %s", n, buf.String())
			}
			if !strings.Contains(buf.String(), `"user_id":7`) {
				t.Errorf("the call's own user_id was replaced: %s", buf.String())
			}
		})
	}
}

func TestFormatPerEnvironment(t *testing.T) {
	var dev, prod bytes.Buffer
	New("development", slog.LevelInfo, &dev).Info("hi")
	New("production", slog.LevelInfo, &prod).Info("hi")

	if !strings.Contains(dev.String(), "msg=hi") {
		t.Errorf("development should log text, got %q", dev.String())
	}
	if !strings.HasPrefix(prod.String(), "{") {
		t.Errorf("production should log JSON, got %q", prod.String())
	}
}

func TestLevelFiltersLowerLevels(t *testing.T) {
	var buf bytes.Buffer
	l := New("production", slog.LevelWarn, &buf)

	l.Info("dropped")
	l.Warn("kept")

	if strings.Contains(buf.String(), "dropped") {
		t.Errorf("INFO should be dropped at level WARN, got %q", buf.String())
	}
	if !strings.Contains(buf.String(), "kept") {
		t.Errorf("WARN should be kept at level WARN, got %q", buf.String())
	}
}

// From a logger with an open group, the context values still go at the top
// level, where searches look for them, and the call's own attributes (a
// user_id of its own included) stay inside the group.
func TestContextValuesStayTopLevelInsideGroups(t *testing.T) {
	ctx := reqctx.WithUserID(reqctx.WithRequestID(context.Background(), "req-g"), 42)
	line := logLine(t, func(l *slog.Logger) {
		l.With("svc", "api").WithGroup("g").With("a", 1).WithGroup("h").InfoContext(ctx, "hello", "user_id", int64(7))
	})
	if line["request_id"] != "req-g" || line["user_id"] != float64(42) || line["svc"] != "api" {
		t.Errorf("top level = %v; want request_id req-g, user_id 42, svc api", line)
	}
	g, _ := line["g"].(map[string]any)
	h, _ := g["h"].(map[string]any)
	if g["a"] != float64(1) || h["user_id"] != float64(7) {
		t.Errorf("groups = %v; want g.a = 1 and g.h.user_id = 7", line["g"])
	}
}

// Loggers derived from one grouped logger don't share their groups.
func TestSiblingGroupedLoggersAreIndependent(t *testing.T) {
	var buf bytes.Buffer
	base := New("production", slog.LevelInfo, &buf).WithGroup("g")
	first, second := base.With("first", 1), base.With("second", 2)
	first.Info("one")
	second.Info("two")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 || strings.Contains(lines[0], "second") || strings.Contains(lines[1], "first") {
		t.Errorf("the siblings' attributes leaked into each other:\n%s", buf.String())
	}
}

// A line logged inside a recorded span carries its trace and span IDs
// (step 3c); inside one not sampled, or none, neither.
func TestAddsTraceIDsFromContext(t *testing.T) {
	recorded := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	ctx, span := recorded.Tracer("test").Start(context.Background(), "op")
	defer span.End()
	sc := span.SpanContext()
	line := logLine(t, func(l *slog.Logger) { l.InfoContext(ctx, "hello") })
	if line["trace_id"] != sc.TraceID().String() || line["span_id"] != sc.SpanID().String() {
		t.Errorf("trace_id %v, span_id %v, want %v %v", line["trace_id"], line["span_id"], sc.TraceID(), sc.SpanID())
	}
	// Inside a group, still at the top level.
	line = logLine(t, func(l *slog.Logger) { l.WithGroup("g").InfoContext(ctx, "hello", "a", 1) })
	if line["trace_id"] == nil {
		t.Errorf("trace_id missing at the top level inside a group: %v", line)
	}

	// No IDs unless the span is being recorded here: a caller's sampled
	// span this program only carries, an unsampled span, an ended one.
	remote := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{0x4b, 0xf9, 1}, SpanID: trace.SpanID{0x0a, 2}, TraceFlags: trace.FlagsSampled, Remote: true,
	}))
	unsampledCtx, unsampled := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample())).Tracer("test").Start(context.Background(), "op")
	defer unsampled.End()
	endedCtx, ended := recorded.Tracer("test").Start(context.Background(), "op")
	ended.End()
	for name, ctx := range map[string]context.Context{
		"a caller's sampled span": remote,
		"not sampled":             unsampledCtx,
		"ended":                   endedCtx,
		"no span":                 context.Background(),
	} {
		line := logLine(t, func(l *slog.Logger) { l.InfoContext(ctx, "hello") })
		if _, ok := line["trace_id"]; ok {
			t.Errorf("%s: trace_id %v", name, line["trace_id"])
		}
		if _, ok := line["span_id"]; ok {
			t.Errorf("%s: span_id %v", name, line["span_id"])
		}
	}
}
