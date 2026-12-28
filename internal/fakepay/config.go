package fakepay

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/webhooksig"
)

// Config is fakepay's settings, from the environment (cmd/fakepay; its own,
// never the API's: it plays a separate company).
type Config struct {
	Env      string
	LogLevel slog.Level
	Port     string
	// MetricsPort is the metrics server's port, /metrics only (Phase 2
	// step 3) (FAKEPAY_METRICS_PORT, default 9093).
	MetricsPort string
	// MetricsAddr is the interface the metrics server listens on, an IP
	// address (FAKEPAY_METRICS_ADDR, default 127.0.0.1, this machine only;
	// 0.0.0.0 for every interface; step 3d, S2 B).
	MetricsAddr string
	// DatabaseURL is FAKEPAY_DATABASE_URL, else DATABASE_URL (the same
	// Postgres in development; fakepay's tables are in its own schema).
	DatabaseURL string
	// PublicURL is where fans reach fakepay: a session's checkout URL is
	// PublicURL/sessions/{id}.
	PublicURL string
	// WebhookURL is where events are sent (our API's webhook).
	WebhookURL string
	// WebhookSecret is the shared signing secret (FAKEPAY_SECRET, the same
	// value as the API's PAYMENT_WEBHOOK_SECRET), as configured: base64 of
	// at least 32 random bytes. Never logged.
	WebhookSecret string
	// APIKey is what our API must send to create sessions and refund
	// (FAKEPAY_API_KEY, decided 2026-12-14: a secret of its own, apart from
	// the webhook secret). Never logged.
	APIKey string
	// PollInterval is how often the delivery worker looks for due events.
	PollInterval time.Duration
	Delivery     DeliveryPolicy
	// Tracing is the same two settings the API reads
	// (OTEL_EXPORTER_OTLP_ENDPOINT, TRACE_SAMPLE_RATIO; step 3c).
	Tracing tracing.Config
}

// minAPIKeyLength bounds FAKEPAY_API_KEY: a key anyone could guess
// protects nothing.
const minAPIKeyLength = 32

// LoadConfig reads the settings through getenv (os.Getenv, or a map in
// tests), reporting every problem together. Secrets are never put in an
// error.
func LoadConfig(getenv func(string) string) (Config, error) {
	var errs []error
	get := func(key, fallback string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return fallback
	}
	duration := func(key, fallback string, lowest, highest time.Duration) time.Duration {
		raw := get(key, fallback)
		d, err := time.ParseDuration(raw)
		if err != nil || d < lowest || d > highest {
			errs = append(errs, fmt.Errorf("%s must be a duration from %s to %s, got %q", key, lowest, highest, raw))
		}
		return d
	}

	cfg := Config{Env: get("ENV", "development")}
	switch level := strings.ToLower(get("LOG_LEVEL", "info")); level {
	case "debug":
		cfg.LogLevel = slog.LevelDebug
	case "info":
		cfg.LogLevel = slog.LevelInfo
	case "warn":
		cfg.LogLevel = slog.LevelWarn
	case "error":
		cfg.LogLevel = slog.LevelError
	default:
		errs = append(errs, fmt.Errorf("LOG_LEVEL must be debug, info, warn or error, got %q", level))
	}

	cfg.Port = get("FAKEPAY_PORT", "8090")
	if p, err := strconv.Atoi(cfg.Port); err != nil || p < 1 || p > 65535 {
		errs = append(errs, fmt.Errorf("FAKEPAY_PORT must be a port number, got %q", cfg.Port))
	}
	cfg.MetricsPort = get("FAKEPAY_METRICS_PORT", "9093")
	// Compared as numbers: "08090" is port 8090.
	if p, err := strconv.Atoi(cfg.MetricsPort); err != nil || p < 1 || p > 65535 {
		errs = append(errs, fmt.Errorf("FAKEPAY_METRICS_PORT must be a port number, got %q", cfg.MetricsPort))
	} else {
		if own, err := strconv.Atoi(cfg.Port); err == nil && own == p {
			errs = append(errs, fmt.Errorf("FAKEPAY_METRICS_PORT must differ from FAKEPAY_PORT (both %d)", p))
		}
		// fakepay shares .env with the API and the worker in development:
		// its metrics port must differ from their ports too, when they are
		// set (read here only to compare; their own problems are theirs to
		// report). 3b final fixes, item 5.
		for _, key := range []string{"PORT", "METRICS_PORT", "WORKER_METRICS_PORT"} {
			if other, err := strconv.Atoi(strings.TrimSpace(getenv(key))); err == nil && other == p {
				errs = append(errs, fmt.Errorf("FAKEPAY_METRICS_PORT must differ from %s (both %d)", key, p))
			}
		}
	}
	cfg.MetricsAddr = get("FAKEPAY_METRICS_ADDR", "127.0.0.1")
	if net.ParseIP(cfg.MetricsAddr) == nil {
		errs = append(errs, fmt.Errorf("FAKEPAY_METRICS_ADDR must be an IP address (127.0.0.1 for this machine only, 0.0.0.0 for every interface), got %q", cfg.MetricsAddr))
	}
	cfg.DatabaseURL = get("FAKEPAY_DATABASE_URL", get("DATABASE_URL", ""))
	if cfg.DatabaseURL == "" {
		errs = append(errs, errors.New("FAKEPAY_DATABASE_URL (or DATABASE_URL) is required"))
	}
	cfg.PublicURL = strings.TrimRight(get("FAKEPAY_PUBLIC_URL", "http://localhost:"+cfg.Port), "/")
	if !httpURL(cfg.PublicURL) {
		errs = append(errs, fmt.Errorf("FAKEPAY_PUBLIC_URL must be an http or https URL, got %q", cfg.PublicURL))
	}
	cfg.WebhookURL = get("FAKEPAY_WEBHOOK_URL", "")
	if !httpURL(cfg.WebhookURL) {
		errs = append(errs, errors.New("FAKEPAY_WEBHOOK_URL is required: our API's payment webhook, an http or https URL"))
	}
	cfg.WebhookSecret = get("FAKEPAY_SECRET", "")
	if _, err := webhooksig.DecodeSecret(cfg.WebhookSecret); err != nil {
		errs = append(errs, fmt.Errorf("FAKEPAY_SECRET %w", err))
	}
	cfg.APIKey = get("FAKEPAY_API_KEY", "")
	if len(cfg.APIKey) < minAPIKeyLength {
		errs = append(errs, fmt.Errorf("FAKEPAY_API_KEY is required: at least %d characters", minAPIKeyLength))
	}

	cfg.PollInterval = duration("FAKEPAY_POLL_INTERVAL", "500ms", 10*time.Millisecond, time.Minute)
	cfg.Delivery = DeliveryPolicy{
		RetryWindow:  duration("FAKEPAY_RETRY_WINDOW", "10m", 10*time.Millisecond, 72*time.Hour),
		RetryBase:    duration("FAKEPAY_RETRY_BASE", "1s", time.Millisecond, time.Hour),
		RetryMax:     duration("FAKEPAY_RETRY_MAX", "2m", time.Millisecond, time.Hour),
		Timeout:      duration("FAKEPAY_DELIVERY_TIMEOUT", "10s", 10*time.Millisecond, time.Minute),
		DisableAfter: duration("FAKEPAY_DISABLE_AFTER", "5m", 10*time.Millisecond, 72*time.Hour),
	}
	if cfg.Delivery.RetryMax < cfg.Delivery.RetryBase {
		errs = append(errs, errors.New("FAKEPAY_RETRY_MAX must be at least FAKEPAY_RETRY_BASE"))
	}
	// A failing event retries until its window ends, so with the disable
	// time inside the window it always reaches it: a failing run ends in a
	// success (failing_since cleared) or a disable, never a leftover count.
	// At least one longest wait (RetryMax) before the window's end, so the
	// disable doesn't hang on the window's very last attempt.
	if latest := cfg.Delivery.RetryWindow - cfg.Delivery.RetryMax; cfg.Delivery.DisableAfter > latest {
		errs = append(errs, fmt.Errorf("FAKEPAY_DISABLE_AFTER (%s) must be at most FAKEPAY_RETRY_WINDOW (%s) minus FAKEPAY_RETRY_MAX (%s)",
			cfg.Delivery.DisableAfter, cfg.Delivery.RetryWindow, cfg.Delivery.RetryMax))
	}
	tracingCfg, tracingErrs := tracing.ReadConfig(getenv, cfg.Env == "production")
	cfg.Tracing = tracingCfg
	errs = append(errs, tracingErrs...)
	if len(errs) > 0 {
		return Config{}, fmt.Errorf("invalid configuration:\n%w", errors.Join(errs...))
	}
	return cfg, nil
}

// httpURL reports whether raw is an absolute http or https URL.
func httpURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
