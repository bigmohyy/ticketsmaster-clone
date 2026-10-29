package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

const validURL = "postgres://user:pass@localhost:5433/db?sslmode=disable"

// setEnv sets the given variables for one test and clears the others Load
// reads, so the developer's own environment can't leak into the test.
func setEnv(t *testing.T, vars map[string]string) {
	t.Helper()
	for _, key := range []string{
		"ENV", "PORT", "DATABASE_URL", "LOG_LEVEL", "TRUSTED_PROXIES",
		"RATE_LIMIT_GLOBAL", "RATE_LIMIT_GLOBAL_CONCURRENCY", "RATE_LIMIT_ANONYMOUS", "RATE_LIMIT_MAX_KEYS",
	} {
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

func TestLoadTrustedProxies(t *testing.T) {
	setEnv(t, map[string]string{
		"DATABASE_URL":    validURL,
		"TRUSTED_PROXIES": " 10.0.0.0/8, 172.70.1.9 ,2001:db8::/32, 10.1.2.3/8",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"10.0.0.0/8", "172.70.1.9/32", "2001:db8::/32", "10.0.0.0/8"}
	if len(cfg.TrustedProxies) != len(want) {
		t.Fatalf("TrustedProxies = %v, want %v", cfg.TrustedProxies, want)
	}
	for i, p := range cfg.TrustedProxies {
		if p.String() != want[i] {
			t.Errorf("TrustedProxies[%d] = %s, want %s", i, p, want[i])
		}
	}
}

func TestLoadNoTrustedProxiesByDefault(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.TrustedProxies) != 0 {
		t.Errorf("TrustedProxies = %v, want none", cfg.TrustedProxies)
	}
}

func TestLoadRateLimits(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	rl := cfg.RateLimit
	if rl.Global.Name != "global" || rl.Global.Limit != 1000 || rl.Global.Per != time.Second {
		t.Errorf("default Global = %+v, want global 1000/1s", rl.Global)
	}
	if rl.Anonymous.Name != "client_anonymous" || rl.Anonymous.Limit != 600 || rl.Anonymous.Per != time.Minute {
		t.Errorf("default Anonymous = %+v, want client_anonymous 600/1m", rl.Anonymous)
	}
	if rl.GlobalConcurrency != 500 || rl.MaxKeys != 100_000 {
		t.Errorf("defaults: concurrency %d, max keys %d; want 500, 100000", rl.GlobalConcurrency, rl.MaxKeys)
	}

	setEnv(t, map[string]string{
		"DATABASE_URL":                  validURL,
		"RATE_LIMIT_GLOBAL":             "50/s",
		"RATE_LIMIT_ANONYMOUS":          "10/1h",
		"RATE_LIMIT_GLOBAL_CONCURRENCY": "20",
		"RATE_LIMIT_MAX_KEYS":           "1000",
	})
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	rl = cfg.RateLimit
	if rl.Global.Limit != 50 || rl.Global.Per != time.Second || rl.Anonymous.Limit != 10 || rl.Anonymous.Per != time.Hour {
		t.Errorf("overrides not applied: %+v", rl)
	}
	if rl.GlobalConcurrency != 20 || rl.MaxKeys != 1000 {
		t.Errorf("overrides not applied: %+v", rl)
	}
}

func TestLoadRejectsBadNetworkSettings(t *testing.T) {
	setEnv(t, map[string]string{
		"DATABASE_URL":                  validURL,
		"TRUSTED_PROXIES":               "10.0.0.0/8, nginx",
		"RATE_LIMIT_GLOBAL":             "lots",
		"RATE_LIMIT_ANONYMOUS":          "0/1m",
		"RATE_LIMIT_GLOBAL_CONCURRENCY": "0",
		"RATE_LIMIT_MAX_KEYS":           "many",
	})

	_, err := Load()
	if err == nil {
		t.Fatal("Load succeeded, want an error")
	}
	for _, want := range []string{
		"TRUSTED_PROXIES", "RATE_LIMIT_GLOBAL ", "RATE_LIMIT_ANONYMOUS",
		"RATE_LIMIT_GLOBAL_CONCURRENCY", "RATE_LIMIT_MAX_KEYS",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got:\n%v", want, err)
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
