package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
)

// Config holds every setting the server needs.
type Config struct {
	Env         string // "development", "production" or "test"
	Port        int    // port the HTTP server listens on
	DatabaseURL string // Postgres connection string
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

	// DATABASE_URL: required.
	if cfg.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}

	if len(errs) > 0 {
		return Config{}, fmt.Errorf("invalid configuration:\n%w", errors.Join(errs...))
	}
	return cfg, nil
}

// getEnv returns the value of an environment variable, or fallback if it
// is unset or empty.
func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}