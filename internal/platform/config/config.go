// Package config reads the application's settings from environment
// variables and checks them.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// Config holds every setting the API needs, already checked.
type Config struct {
	Env         string     // "development", "production" or "test"
	Port        int        // port the HTTP server listens on
	DatabaseURL string     // Postgres connection string
	LogLevel    slog.Level // lowest level that is logged

	// TrustedProxies are the proxies in front of the API whose
	// X-Forwarded-For header is believed. Empty means none: the client IP
	// is always the connection's own address.
	TrustedProxies []netip.Prefix

	RateLimit RateLimitConfig
}

// RateLimitConfig holds the rate limit numbers. Each rule is written in env
// as "LIMIT/PERIOD", e.g. "600/1m".
type RateLimitConfig struct {
	Global            ratelimit.Rule // all clients together            (RATE_LIMIT_GLOBAL)
	GlobalConcurrency int            // max requests in progress at once (RATE_LIMIT_GLOBAL_CONCURRENCY)
	Anonymous         ratelimit.Rule // per client IP, not logged in     (RATE_LIMIT_ANONYMOUS)
	MaxKeys           int            // max buckets kept in memory      (RATE_LIMIT_MAX_KEYS)
}

// Addr returns the address for the HTTP server to listen on, e.g. ":8081".
func (c Config) Addr() string {
	return fmt.Sprintf(":%d", c.Port)
}

// Load reads the configuration from environment variables.
// Every problem is collected and reported together, so they can all be
// fixed in one go instead of one restart at a time.
func Load() (Config, error) {
	var errs []error

	cfg := Config{
		Env:         getEnv("ENV", "development"),
		DatabaseURL: os.Getenv("DATABASE_URL"),
	}

	// ENV: optional, but must be a known value.
	switch cfg.Env {
	case "development", "production", "test":
	default:
		errs = append(errs, fmt.Errorf("ENV must be development, production or test, got %q", cfg.Env))
	}

	// PORT: optional, defaults to 8080, must be a valid port number.
	rawPort := getEnv("PORT", "8080")
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		errs = append(errs, fmt.Errorf("PORT must be a number between 1 and 65535, got %q", rawPort))
	}
	cfg.Port = port

	if cfg.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	} else if _, err := pgx.ParseConfig(cfg.DatabaseURL); err != nil {
		errs = append(errs, fmt.Errorf("DATABASE_URL is invalid: %w", err))
	}

	// LOG_LEVEL: optional. Defaults to debug in development, info elsewhere.
	level, err := parseLogLevel(os.Getenv("LOG_LEVEL"), cfg.Env)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.LogLevel = level

	// TRUSTED_PROXIES: optional, comma-separated IPs or CIDR ranges.
	proxies, err := parseProxies(os.Getenv("TRUSTED_PROXIES"))
	if err != nil {
		errs = append(errs, err)
	}
	cfg.TrustedProxies = proxies

	// Rate limits: optional, with defaults meant for a single small server.
	// Tune them with load tests (Phase 2).
	cfg.RateLimit.Global = getRule(&errs, "RATE_LIMIT_GLOBAL", "global", "1000/1s")
	cfg.RateLimit.Anonymous = getRule(&errs, "RATE_LIMIT_ANONYMOUS", "client_anonymous", "600/1m")
	cfg.RateLimit.GlobalConcurrency = getPositiveInt(&errs, "RATE_LIMIT_GLOBAL_CONCURRENCY", 500)
	cfg.RateLimit.MaxKeys = getPositiveInt(&errs, "RATE_LIMIT_MAX_KEYS", 100_000)

	if len(errs) > 0 {
		return Config{}, fmt.Errorf("invalid configuration:\n%w", errors.Join(errs...))
	}
	return cfg, nil
}

// parseLogLevel turns LOG_LEVEL into a slog level. There is deliberately no
// "fatal": ending the program is main's job, not the logger's.
func parseLogLevel(raw, env string) (slog.Level, error) {
	switch strings.ToLower(raw) {
	case "":
		if env == "development" {
			return slog.LevelDebug, nil
		}
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("LOG_LEVEL must be debug, info, warn or error, got %q", raw)
	}
}

// parseProxies reads a comma-separated list of IPs ("10.0.0.5") and CIDR
// ranges ("10.0.0.0/8"). A single IP becomes a range holding just that IP.
func parseProxies(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			out = append(out, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(part); err == nil {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		return nil, fmt.Errorf("TRUSTED_PROXIES must be IPs or CIDR ranges like 10.0.0.0/8, got %q", part)
	}
	return out, nil
}

// getRule reads a rate limit rule, or uses fallback if the variable is unset.
func getRule(errs *[]error, key, name, fallback string) ratelimit.Rule {
	raw := getEnv(key, fallback)
	r, err := ratelimit.ParseRule(name, raw)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s %w", key, err))
	}
	return r
}

// getPositiveInt reads a whole number of at least 1, or uses fallback.
func getPositiveInt(errs *[]error, key string, fallback int) int {
	raw := getEnv(key, strconv.Itoa(fallback))
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		*errs = append(*errs, fmt.Errorf("%s must be a whole number of at least 1, got %q", key, raw))
	}
	return n
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}
