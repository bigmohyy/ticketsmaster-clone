package fakepay

import (
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func validEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":        "postgres://u:p@localhost:5433/db",
		"FAKEPAY_WEBHOOK_URL": "http://localhost:8081/api/v1/webhooks/fakepay",
		"FAKEPAY_SECRET":      testSecret,
		"FAKEPAY_API_KEY":     testAPIKey,
	}
}

// The defaults (decided 2026-12-14, (e), changed in review): port 8090;
// retries for 10 minutes, from 1 s doubling, each wait at most 2 minutes;
// a 10 s timeout; the endpoint disabled after failing for 5 minutes (second
// review); the database falls back to DATABASE_URL; the public URL
// to localhost.
func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := LoadConfig(env(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != "8090" || cfg.MetricsPort != "9093" || cfg.MetricsAddr != "127.0.0.1" || cfg.Delivery != defaultPolicy || cfg.PollInterval != 500*time.Millisecond ||
		cfg.DatabaseURL != "postgres://u:p@localhost:5433/db" || cfg.PublicURL != "http://localhost:8090" ||
		cfg.Env != "development" || cfg.LogLevel != slog.LevelInfo {
		t.Errorf("defaults: %+v", cfg)
	}
	e := validEnv()
	e["FAKEPAY_DATABASE_URL"] = "postgres://other"
	e["FAKEPAY_PUBLIC_URL"] = "https://pay.example/"
	if cfg, _ := LoadConfig(env(e)); cfg.DatabaseURL != "postgres://other" || cfg.PublicURL != "https://pay.example" {
		t.Errorf("FAKEPAY_DATABASE_URL and the public URL: %s, %s", cfg.DatabaseURL, cfg.PublicURL)
	}
}

// FAKEPAY_METRICS_PORT (Phase 2 step 3): a port number, never fakepay's
// own port.
func TestLoadConfigMetricsPort(t *testing.T) {
	e := validEnv()
	e["FAKEPAY_METRICS_PORT"] = "9193"
	if cfg, err := LoadConfig(env(e)); err != nil || cfg.MetricsPort != "9193" {
		t.Errorf("FAKEPAY_METRICS_PORT=9193: %q, %v", cfg.MetricsPort, err)
	}
	for raw, want := range map[string]string{
		"0": "FAKEPAY_METRICS_PORT must be a port number", "metrics": "FAKEPAY_METRICS_PORT must be a port number",
		"8090":  "FAKEPAY_METRICS_PORT must differ from FAKEPAY_PORT",
		"08090": "FAKEPAY_METRICS_PORT must differ from FAKEPAY_PORT",
	} {
		e := validEnv()
		e["FAKEPAY_METRICS_PORT"] = raw
		if _, err := LoadConfig(env(e)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("FAKEPAY_METRICS_PORT=%s: %v, want %q", raw, err, want)
		}
	}
	// The API's and the worker's ports, read from the shared .env when set.
	for _, key := range []string{"PORT", "METRICS_PORT", "WORKER_METRICS_PORT"} {
		e := validEnv()
		e[key] = "9093"
		want := "FAKEPAY_METRICS_PORT must differ from " + key + " (both 9093)"
		if _, err := LoadConfig(env(e)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s=9093 with the default FAKEPAY_METRICS_PORT: %v, want %q", key, err, want)
		}
		e[key] = "9193" // set, but another port
		if _, err := LoadConfig(env(e)); err != nil {
			t.Errorf("%s=9193: %v, want no error", key, err)
		}
	}
}

// Every problem is reported together, and no secret appears in the error.
func TestLoadConfigReportsEveryProblem(t *testing.T) {
	e := map[string]string{
		"FAKEPAY_SECRET":        base64.StdEncoding.EncodeToString([]byte("too short a secret")),
		"FAKEPAY_API_KEY":       "short-key",
		"FAKEPAY_PORT":          "99999",
		"FAKEPAY_RETRY_BASE":    "1m",
		"FAKEPAY_RETRY_MAX":     "1s",
		"FAKEPAY_RETRY_WINDOW":  "0s",
		"FAKEPAY_POLL_INTERVAL": "soon",
		"LOG_LEVEL":             "loud",
	}
	_, err := LoadConfig(env(e))
	if err == nil {
		t.Fatal("no error")
	}
	msg := err.Error()
	for _, want := range []string{"FAKEPAY_DATABASE_URL", "FAKEPAY_WEBHOOK_URL", "FAKEPAY_SECRET", "FAKEPAY_API_KEY", "FAKEPAY_PORT",
		"FAKEPAY_RETRY_MAX", "FAKEPAY_RETRY_WINDOW", "FAKEPAY_POLL_INTERVAL", "LOG_LEVEL"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the error doesn't name %s: %v", want, err)
		}
	}
	for _, secret := range []string{e["FAKEPAY_SECRET"], "short-key"} {
		if strings.Contains(msg, secret) {
			t.Errorf("the error contains a secret: %v", err)
		}
	}
}

// FAKEPAY_DISABLE_AFTER must be at most FAKEPAY_RETRY_WINDOW minus FAKEPAY_RETRY_MAX (second
// review, call 1): a failing event retries until its window ends, so it
// always reaches the disable time, and a failing run always ends in a
// success or a disable.
func TestLoadConfigDisableAfterInsideTheWindow(t *testing.T) {
	for _, tc := range []struct {
		disableAfter, window string
		ok                   bool
	}{
		// The window minus RETRY_MAX (2m by default).
		{"5m", "10m", true},
		{"8m", "10m", true},
		{"8m1s", "10m", false},
		{"10m", "10m", false},
		{"11m", "10m", false},
		{"1h", "", false}, // against the default window
	} {
		e := validEnv()
		e["FAKEPAY_DISABLE_AFTER"], e["FAKEPAY_RETRY_WINDOW"] = tc.disableAfter, tc.window
		cfg, err := LoadConfig(env(e))
		want, _ := time.ParseDuration(tc.disableAfter)
		if tc.ok && (err != nil || cfg.Delivery.DisableAfter != want) {
			t.Errorf("DISABLE_AFTER %s, window %q: %+v, %v; want accepted", tc.disableAfter, tc.window, cfg.Delivery, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "FAKEPAY_DISABLE_AFTER") || !strings.Contains(err.Error(), "at most FAKEPAY_RETRY_WINDOW (") || !strings.Contains(err.Error(), "minus FAKEPAY_RETRY_MAX")) {
			t.Errorf("DISABLE_AFTER %s, window %q: %v; want refused, naming both", tc.disableAfter, tc.window, err)
		}
	}
}

// Tracing (step 3c): the API's two settings, off by default, their
// problems reported with the rest.
func TestLoadConfigTracing(t *testing.T) {
	cfg, err := LoadConfig(env(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tracing.Endpoint != "" || cfg.Tracing.SampleRatio != 1 {
		t.Errorf("default tracing %+v", cfg.Tracing)
	}
	e := validEnv()
	e["OTEL_EXPORTER_OTLP_ENDPOINT"] = "http://jaeger:4318"
	e["TRACE_SAMPLE_RATIO"] = "0.5"
	if cfg, err := LoadConfig(env(e)); err != nil || cfg.Tracing.Endpoint != "http://jaeger:4318" || cfg.Tracing.SampleRatio != 0.5 {
		t.Errorf("tracing %+v, %v", cfg.Tracing, err)
	}
	prod := validEnv()
	prod["ENV"] = "production"
	prod["OTEL_EXPORTER_OTLP_ENDPOINT"] = "http://jaeger:4318"
	if _, err := LoadConfig(env(prod)); err == nil || !strings.Contains(err.Error(), "must be https in production") {
		t.Errorf("production with an http endpoint: %v", err)
	}
	e["TRACE_SAMPLE_RATIO"] = "lots"
	e["FAKEPAY_API_KEY"] = ""
	_, err = LoadConfig(env(e))
	for _, want := range []string{"TRACE_SAMPLE_RATIO", "FAKEPAY_API_KEY"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %s reported", err, want)
		}
	}
}

// FAKEPAY_METRICS_ADDR (step 3d, S2 B): an IP address, 127.0.0.1 unless
// set.
func TestLoadConfigMetricsAddr(t *testing.T) {
	for _, raw := range []string{"0.0.0.0", "::1"} {
		e := validEnv()
		e["FAKEPAY_METRICS_ADDR"] = raw
		if cfg, err := LoadConfig(env(e)); err != nil || cfg.MetricsAddr != raw {
			t.Errorf("FAKEPAY_METRICS_ADDR=%s: %q, %v", raw, cfg.MetricsAddr, err)
		}
	}
	for _, raw := range []string{"localhost", "0.0.0.0:9093", "x"} {
		e := validEnv()
		e["FAKEPAY_METRICS_ADDR"] = raw
		if _, err := LoadConfig(env(e)); err == nil || !strings.Contains(err.Error(), "FAKEPAY_METRICS_ADDR must be an IP address") {
			t.Errorf("FAKEPAY_METRICS_ADDR=%s: %v, want refused", raw, err)
		}
	}
}
