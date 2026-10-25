// Package config reads the application's settings from environment
// variables and checks them.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Config holds every setting the API needs, already checked.
type Config struct {
	Env         string     // "development", "production" or "test"
	Port        int        // port the HTTP server listens on
	DatabaseURL string     // Postgres connection string
	LogLevel    slog.Level // lowest level that is logged
}

// Addr returns the address for the HTTP server to listen on, e.g. ":8080".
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

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}
