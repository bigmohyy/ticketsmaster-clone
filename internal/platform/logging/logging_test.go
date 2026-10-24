package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// logLine logs one message with a JSON logger and returns it decoded.
func logLine(t *testing.T, log func(l *slog.Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	log(New("production", &buf))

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

func TestLevelsAndFormatPerEnvironment(t *testing.T) {
	var dev, prod bytes.Buffer
	New("development", &dev).Debug("dbg")
	New("production", &prod).Debug("dbg")

	if !strings.Contains(dev.String(), "msg=dbg") {
		t.Errorf("development should log debug as text, got %q", dev.String())
	}
	if prod.Len() != 0 {
		t.Errorf("production should skip debug, got %q", prod.String())
	}
}
