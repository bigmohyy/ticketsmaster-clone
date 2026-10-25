package config

import (
	"log/slog"
	"strings"
	"testing"
)

const validURL = "postgres://user:pass@localhost:5433/db?sslmode=disable"

// setEnv sets the given variables for one test and clears the others Load
// reads, so the developer's own environment can't leak into the test.
func setEnv(t *testing.T, vars map[string]string) {
	t.Helper()
	for _, key := range []string{"ENV", "PORT", "DATABASE_URL", "LOG_LEVEL"} {
		t.Setenv(key, vars[key])
	}
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Env != "development" {
		t.Errorf("Env = %q, want development", cfg.Env)
	}
	if cfg.Port != 8080 {
		t.Errorf("Port = %d, want 8080", cfg.Port)
	}
	if cfg.Addr() != ":8080" {
		t.Errorf("Addr = %q, want :8080", cfg.Addr())
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %v, want DEBUG in development", cfg.LogLevel)
	}
}

func TestLoadLogLevel(t *testing.T) {
	tests := []struct {
		env, raw string
		want     slog.Level
	}{
		{"development", "", slog.LevelDebug},
		{"production", "", slog.LevelInfo},
		{"test", "", slog.LevelInfo},
		{"production", "debug", slog.LevelDebug},
		{"development", "info", slog.LevelInfo},
		{"development", "WARN", slog.LevelWarn},
		{"development", "error", slog.LevelError},
	}
	for _, tt := range tests {
		setEnv(t, map[string]string{"ENV": tt.env, "LOG_LEVEL": tt.raw, "DATABASE_URL": validURL})

		cfg, err := Load()
		if err != nil {
			t.Fatalf("ENV=%s LOG_LEVEL=%q: %v", tt.env, tt.raw, err)
		}
		if cfg.LogLevel != tt.want {
			t.Errorf("ENV=%s LOG_LEVEL=%q: LogLevel = %v, want %v", tt.env, tt.raw, cfg.LogLevel, tt.want)
		}
	}
}

func TestLoadReportsEveryProblemTogether(t *testing.T) {
	setEnv(t, map[string]string{
		"ENV":       "staging",
		"PORT":      "99999",
		"LOG_LEVEL": "fatal",
		// DATABASE_URL missing
	})

	_, err := Load()
	if err == nil {
		t.Fatal("Load succeeded, want an error")
	}
	for _, want := range []string{"ENV", "PORT", "DATABASE_URL is required", "LOG_LEVEL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %s, got:\n%v", want, err)
		}
	}
}

func TestLoadRejectsInvalidDatabaseURL(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": "not a url ::"})

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "DATABASE_URL is invalid") {
		t.Errorf("err = %v, want DATABASE_URL is invalid", err)
	}
}
