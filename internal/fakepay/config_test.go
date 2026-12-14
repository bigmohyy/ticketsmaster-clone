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
		"FAKEPAY_WEBHOOK_URL": "http://localhost:8081/api/v1/webhooks/payments",
		"FAKEPAY_SECRET":      testSecret,
		"FAKEPAY_API_KEY":     testAPIKey,
	}
}

// The defaults (decided 2026-12-14, (e), changed in review): port 8090;
// retries for 10 minutes, from 1 s doubling, each wait at most 2 minutes;
// a 10 s timeout; the database falls back to DATABASE_URL; the public URL
// to localhost.
func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := LoadConfig(env(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	want := DeliveryPolicy{RetryWindow: 10 * time.Minute, RetryBase: time.Second, RetryMax: 2 * time.Minute, Timeout: 10 * time.Second}
	if cfg.Port != "8090" || cfg.Delivery != want || cfg.PollInterval != 500*time.Millisecond ||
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
