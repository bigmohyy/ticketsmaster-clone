package config

import (
	"log/slog"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const validURL = "postgres://user:pass@localhost:5433/db?sslmode=disable"

// testKeySecret is 32 bytes in base64, a valid RATE_LIMIT_KEY_SECRET.
const testKeySecret = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

// setEnv sets the given variables for one test and clears the others Load
// reads, so the developer's own environment can't leak into the test.
func setEnv(t *testing.T, vars map[string]string) {
	t.Helper()
	for _, key := range []string{
		"ENV", "PORT", "DATABASE_URL", "REDIS_URL", "LOG_LEVEL", "TRUSTED_PROXIES",
		"RATE_LIMIT_GLOBAL", "RATE_LIMIT_GLOBAL_CONCURRENCY", "RATE_LIMIT_ANONYMOUS", "RATE_LIMIT_MAX_KEYS",
		"RATE_LIMIT_REDIS_URL", "RATE_LIMIT_SIGNUP", "RATE_LIMIT_LOGIN", "RATE_LIMIT_PASSWORD_CHANGE", "RATE_LIMIT_KEY_SECRET", "RATE_LIMIT_HOLDS",
		"RATE_LIMIT_USER", "SESSION_TOKEN_SECRET",
		"SESSION_IDLE_TIMEOUT", "SESSION_ABSOLUTE_TIMEOUT", "PASSWORD_HASH_CONCURRENCY",
		"LOGIN_LOCKOUT_FAILURES", "LOGIN_LOCKOUT_DURATION", "LOGIN_CHALLENGE_FAILURES", "LOGIN_CHALLENGE_WINDOW",
		"CORS_ALLOWED_ORIGINS", "CORS_MAX_AGE", "REQUEST_TIMEOUT", "SESSION_CLEANUP_INTERVAL",
		"HOLD_DURATION", "HOLD_DURATION_RUSH", "HOLD_RUSH_RATE", "HOLD_RUSH_PERIOD", "HOLD_SPIN_LIMIT",
		"PAYMENT_PROVIDER_URL", "PAYMENT_PROVIDER_API_KEY", "PAYMENT_WEBHOOK_SECRET", "HOLD_PAYMENT_EXTENSION", "HOLD_MAX_LIFETIME", "PAYMENT_MAX_ATTEMPTS_PER_HOLD",
		"PAYMENT_MAX_ROWS_PER_HOLD", "WEBHOOK_MAX_CONCURRENT", "DB_MAX_CONNS",
		"PAYMENT_EXPIRY_GRACE", "REFUND_RETRY_MIN", "REFUND_RETRY_MAX", "REFUND_ALERT_AFTER",
		"METRICS_PORT", "WORKER_METRICS_PORT", "METRICS_ADDR", "OTEL_EXPORTER_OTLP_ENDPOINT", "TRACE_SAMPLE_RATIO",
	} {
		t.Setenv(key, vars[key])
	}
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})

	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Env != "development" {
		t.Errorf("Env = %q, want development", cfg.Env)
	}
	if cfg.Port != 8081 {
		t.Errorf("Port = %d, want 8081", cfg.Port)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %v, want DEBUG in development", cfg.LogLevel)
	}
	if cfg.RedisURL != "" {
		t.Errorf("RedisURL = %q, want empty (no cache) by default", cfg.RedisURL)
	}
}

// The metrics ports (step 3): defaults, a value, bad values, and the API's
// never the same as its public port. The worker has a key of its own.
func TestLoadMetricsPort(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	if cfg, err := Load(os.Getenv); err != nil || cfg.MetricsPort != 9091 {
		t.Errorf("default METRICS_PORT: %d, %v; want 9091", cfg.MetricsPort, err)
	}
	if cfg, err := LoadWorker(os.Getenv); err != nil || cfg.MetricsPort != 9092 {
		t.Errorf("default WORKER_METRICS_PORT: %d, %v; want 9092", cfg.MetricsPort, err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "METRICS_PORT": "9191", "WORKER_METRICS_PORT": "9192"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.MetricsPort != 9191 {
		t.Errorf("METRICS_PORT=9191: %d, %v", cfg.MetricsPort, err)
	}
	if cfg, err := LoadWorker(os.Getenv); err != nil || cfg.MetricsPort != 9192 {
		t.Errorf("WORKER_METRICS_PORT=9192: %d, %v", cfg.MetricsPort, err)
	}
	for _, raw := range []string{"0", "65536", "-1", "metrics"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "METRICS_PORT": raw, "WORKER_METRICS_PORT": raw})
		if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "METRICS_PORT must be a number") {
			t.Errorf("METRICS_PORT=%s: %v, want refused", raw, err)
		}
		if _, err := LoadWorker(os.Getenv); err == nil || !strings.Contains(err.Error(), "WORKER_METRICS_PORT must be a number") {
			t.Errorf("WORKER_METRICS_PORT=%s: %v, want refused", raw, err)
		}
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PORT": "9091"})
	if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "METRICS_PORT must differ from PORT") {
		t.Errorf("PORT equal to the default METRICS_PORT: %v, want refused", err)
	}

	// The worker's port never equals either of the API's, set or default
	// (they share .env and a machine); the API's own bad values are left
	// to the API.
	for _, vars := range []map[string]string{
		{"WORKER_METRICS_PORT": "8081"},
		{"WORKER_METRICS_PORT": "9091"},
		{"WORKER_METRICS_PORT": "7000", "PORT": "7000"},
		{"WORKER_METRICS_PORT": "7001", "METRICS_PORT": "7001"},
	} {
		vars["DATABASE_URL"] = validURL
		setEnv(t, vars)
		if _, err := LoadWorker(os.Getenv); err == nil || !strings.Contains(err.Error(), "WORKER_METRICS_PORT must differ from the API's") {
			t.Errorf("%v: %v, want refused", vars, err)
		}
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PORT": "not-a-port", "METRICS_PORT": "x"})
	if _, err := LoadWorker(os.Getenv); err != nil {
		t.Errorf("the API's bad ports: the worker reported %v, want nothing (the API's to report)", err)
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
		// A production config needs the session token secret and the
		// payment provider.
		setEnv(t, map[string]string{"ENV": tt.env, "LOG_LEVEL": tt.raw, "DATABASE_URL": validURL, "SESSION_TOKEN_SECRET": testKeySecret,
			"PAYMENT_WEBHOOK_SECRET": testKeySecret, "PAYMENT_PROVIDER_URL": "https://pay.example", "PAYMENT_PROVIDER_API_KEY": "k"})

		cfg, err := Load(os.Getenv)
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

	_, err := Load(os.Getenv)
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

	cfg, err := Load(os.Getenv)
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

	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.TrustedProxies) != 0 {
		t.Errorf("TrustedProxies = %v, want none", cfg.TrustedProxies)
	}
}

func TestLoadRateLimits(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	cfg, err := Load(os.Getenv)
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
	if rl.GlobalConcurrency != 500 || rl.MaxKeys != 100_000 || rl.WebhookConcurrency != 3 {
		t.Errorf("defaults: concurrency %d, max keys %d, webhook %d; want 500, 100000, 3", rl.GlobalConcurrency, rl.MaxKeys, rl.WebhookConcurrency)
	}
	if rl.User.Name != "client_user" || rl.User.Limit != 1200 || rl.User.Per != time.Minute {
		t.Errorf("default User = %+v, want client_user 1200/1m", rl.User)
	}
	if rl.PasswordChange.Name != "password_change" || rl.PasswordChange.Limit != 20 || rl.PasswordChange.Per != time.Hour {
		t.Errorf("default PasswordChange = %+v, want password_change 20/1h", rl.PasswordChange)
	}

	setEnv(t, map[string]string{
		"DATABASE_URL":                  validURL,
		"RATE_LIMIT_GLOBAL":             "50/s",
		"RATE_LIMIT_ANONYMOUS":          "10/1h",
		"RATE_LIMIT_USER":               "20/1h",
		"RATE_LIMIT_PASSWORD_CHANGE":    "3/2h",
		"RATE_LIMIT_GLOBAL_CONCURRENCY": "20",
		"RATE_LIMIT_MAX_KEYS":           "1000",
		"WEBHOOK_MAX_CONCURRENT":        "5",
	})
	cfg, err = Load(os.Getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	rl = cfg.RateLimit
	if rl.Global.Limit != 50 || rl.Global.Per != time.Second || rl.Anonymous.Limit != 10 || rl.Anonymous.Per != time.Hour {
		t.Errorf("overrides not applied: %+v", rl)
	}
	if rl.GlobalConcurrency != 20 || rl.MaxKeys != 1000 || rl.WebhookConcurrency != 5 {
		t.Errorf("overrides not applied: %+v", rl)
	}
	// Below the database pool's connections (10): 9 is the most.
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "WEBHOOK_MAX_CONCURRENT": "9"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.RateLimit.WebhookConcurrency != 9 {
		t.Errorf("WEBHOOK_MAX_CONCURRENT=9: %v; want it accepted", err)
	}
	for _, bad := range []string{"0", "10", "11", "1001", "-1", "ten"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "WEBHOOK_MAX_CONCURRENT": bad})
		if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "WEBHOOK_MAX_CONCURRENT") {
			t.Errorf("WEBHOOK_MAX_CONCURRENT=%s: %v; want it refused", bad, err)
		}
	}

	if rl.User.Limit != 20 || rl.User.Per != time.Hour {
		t.Errorf("overrides not applied: user %+v", rl.User)
	}
	if rl.PasswordChange.Limit != 3 || rl.PasswordChange.Per != 2*time.Hour {
		t.Errorf("overrides not applied: password change %+v", rl.PasswordChange)
	}
}

func TestLoadRejectsBadNetworkSettings(t *testing.T) {
	setEnv(t, map[string]string{
		"DATABASE_URL":                  validURL,
		"TRUSTED_PROXIES":               "10.0.0.0/8, nginx",
		"RATE_LIMIT_GLOBAL":             "lots",
		"RATE_LIMIT_ANONYMOUS":          "0/1m",
		"RATE_LIMIT_USER":               "1200",
		"RATE_LIMIT_GLOBAL_CONCURRENCY": "0",
		"RATE_LIMIT_MAX_KEYS":           "many",
	})

	_, err := Load(os.Getenv)
	if err == nil {
		t.Fatal("Load succeeded, want an error")
	}
	for _, want := range []string{
		"TRUSTED_PROXIES", "RATE_LIMIT_GLOBAL ", "RATE_LIMIT_ANONYMOUS",
		"RATE_LIMIT_USER",
		"RATE_LIMIT_GLOBAL_CONCURRENCY", "RATE_LIMIT_MAX_KEYS",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got:\n%v", want, err)
		}
	}
}

func TestLoadCORSDefaults(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})

	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.CORS.AllowedOrigins) != 0 {
		t.Errorf("AllowedOrigins = %v, want none by default", cfg.CORS.AllowedOrigins)
	}
	if cfg.CORS.MaxAge != 10*time.Minute {
		t.Errorf("MaxAge = %s, want 10m", cfg.CORS.MaxAge)
	}
}

func TestLoadCORSOriginsAreNormalised(t *testing.T) {
	setEnv(t, map[string]string{
		"DATABASE_URL": validURL,
		"CORS_ALLOWED_ORIGINS": " https://Tickets.Example.com:443 , http://localhost:3000,," +
			"http://example.org:80, http://[::1]:5173",
		"CORS_MAX_AGE": "90s",
	})

	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{
		"https://tickets.example.com", // lowercase, default port dropped
		"http://localhost:3000",
		"http://example.org",
		"http://[::1]:5173",
	}
	if strings.Join(cfg.CORS.AllowedOrigins, " ") != strings.Join(want, " ") {
		t.Errorf("AllowedOrigins = %v, want %v", cfg.CORS.AllowedOrigins, want)
	}
	if cfg.CORS.MaxAge != 90*time.Second {
		t.Errorf("MaxAge = %s, want 90s", cfg.CORS.MaxAge)
	}
}

func TestLoadRejectsBadCORSOrigins(t *testing.T) {
	for _, origin := range []string{
		"*",
		"https://*.example.com",
		"example.com",               // no scheme
		"localhost:3000",            // no scheme
		"ftp://example.com",         // not http(s)
		"https://example.com/",      // trailing slash is a path
		"https://example.com/app",   // path
		"https://example.com?x=1",   // query
		"https://user@example.com",  // credentials
		"https://example.com#frag",  // fragment
		"https://",                  // no host
		"http://localhost:notaport", // bad port
	} {
		t.Run(origin, func(t *testing.T) {
			setEnv(t, map[string]string{"DATABASE_URL": validURL, "CORS_ALLOWED_ORIGINS": origin})

			_, err := Load(os.Getenv)
			if err == nil || !strings.Contains(err.Error(), "CORS_ALLOWED_ORIGINS") {
				t.Errorf("err = %v, want a CORS_ALLOWED_ORIGINS error", err)
			}
		})
	}
}

func TestLoadCORSMaxAge(t *testing.T) {
	for raw, want := range map[string]time.Duration{"0s": 0, "2h": 2 * time.Hour, "24h": 24 * time.Hour} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "CORS_MAX_AGE": raw})
		cfg, err := Load(os.Getenv)
		if err != nil {
			t.Fatalf("CORS_MAX_AGE=%s: %v", raw, err)
		}
		if cfg.CORS.MaxAge != want {
			t.Errorf("CORS_MAX_AGE=%s: MaxAge = %s, want %s", raw, cfg.CORS.MaxAge, want)
		}
	}

	for _, raw := range []string{"-1s", "1.5s", "25h", "10", "ten minutes"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "CORS_MAX_AGE": raw})
		if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "CORS_MAX_AGE") {
			t.Errorf("CORS_MAX_AGE=%s: err = %v, want a CORS_MAX_AGE error", raw, err)
		}
	}
}

func TestLoadRequestTimeout(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": 10 * time.Second, "7001ms": 7001 * time.Millisecond, "14s": 14 * time.Second} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "REQUEST_TIMEOUT": raw})
		cfg, err := Load(os.Getenv)
		if err != nil {
			t.Fatalf("REQUEST_TIMEOUT=%q: %v", raw, err)
		}
		if cfg.RequestTimeout != want {
			t.Errorf("REQUEST_TIMEOUT=%q: RequestTimeout = %s, want %s", raw, cfg.RequestTimeout, want)
		}
	}

	// 15s and more would reach the server's WriteTimeout; 7s and less
	// leaves no room past the payment provider's 5s timeout.
	for _, raw := range []string{"0s", "-1s", "500ms", "7s", "15s", "1m", "10", "soon"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "REQUEST_TIMEOUT": raw})
		if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "REQUEST_TIMEOUT") {
			t.Errorf("REQUEST_TIMEOUT=%s: err = %v, want a REQUEST_TIMEOUT error", raw, err)
		}
	}
}

// HOLD_DURATION's bounds, HOLD_DURATION_RUSH left to its default (the
// shorter of 5m and HOLD_DURATION, so 1m alone is valid).
func TestLoadHoldDuration(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": 10 * time.Minute, "1m": time.Minute, "1h": time.Hour, "15m": 15 * time.Minute} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_DURATION": raw})
		cfg, err := Load(os.Getenv)
		if err != nil {
			t.Fatalf("HOLD_DURATION=%q: %v", raw, err)
		}
		if cfg.Holds.Duration != want {
			t.Errorf("HOLD_DURATION=%q: Duration = %s, want %s", raw, cfg.Holds.Duration, want)
		}
	}

	for _, raw := range []string{"0s", "-1m", "59s", "61m", "10", "soon"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_DURATION": raw})
		if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "HOLD_DURATION") {
			t.Errorf("HOLD_DURATION=%s: err = %v, want a HOLD_DURATION error", raw, err)
		}
	}
}

// The rush settings: their defaults (the rush length the shorter of 5m
// and HOLD_DURATION), and the bounds (a rush hold at least a minute and no
// longer than a normal one, an error naming both; a positive rate; a
// period of at most a day).
func TestLoadHoldRush(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if h := cfg.Holds; h.RushDuration != 5*time.Minute || h.RushRate != 100 || h.RushPeriod != time.Hour {
		t.Errorf("defaults = %+v; want 5m, 100, 1h", h)
	}
	// The anti-spinning limit and the holds' rate limit (build step 7).
	if r := cfg.Holds.SpinLimit; r.Name != "hold_spin" || r.Limit != 5 || r.Per != time.Hour {
		t.Errorf("HOLD_SPIN_LIMIT default = %+v; want hold_spin 5/1h", r)
	}
	if r := cfg.RateLimit.Holds; r.Name != "holds" || r.Limit != 20 || r.Per != time.Minute {
		t.Errorf("RATE_LIMIT_HOLDS default = %+v; want holds 20/1m", r)
	}
	// POST /payments' bucket (step 5, build step 7).
	if r := cfg.RateLimit.Payments; r.Name != "payments" || r.Limit != 10 || r.Per != time.Minute {
		t.Errorf("RATE_LIMIT_PAYMENTS default = %+v; want payments 10/1m", r)
	}
	if r := cfg.RateLimit.Layouts; r.Name != "layouts" || r.Limit != 10 || r.Per != time.Minute {
		t.Errorf("RATE_LIMIT_LAYOUTS default = %+v; want layouts 10/1m", r)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_SPIN_LIMIT": "1000/1s"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.Holds.SpinLimit.Limit != 1000 || cfg.Holds.SpinLimit.Per != time.Second {
		t.Errorf("HOLD_SPIN_LIMIT=1000/1s, both bounds: %+v, %v; want accepted", cfg.Holds.SpinLimit, err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_SPIN_LIMIT": "1001/1h"})
	if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "HOLD_SPIN_LIMIT's count must be between 1 and 1000, got 1001") {
		t.Errorf("HOLD_SPIN_LIMIT=1001/1h: %v; want the count's error", err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_SPIN_LIMIT": "3/24h", "RATE_LIMIT_HOLDS": "1/1s"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.Holds.SpinLimit.Limit != 3 || cfg.Holds.SpinLimit.Per != 24*time.Hour || cfg.RateLimit.Holds.Limit != 1 {
		t.Errorf("HOLD_SPIN_LIMIT=3/24h, RATE_LIMIT_HOLDS=1/1s: %+v, %+v, %v", cfg.Holds.SpinLimit, cfg.RateLimit.Holds, err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_DURATION": "2m"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.Holds.RushDuration != 2*time.Minute {
		t.Errorf("HOLD_DURATION=2m alone: rush %s, %v; want 2m (the shorter)", cfg.Holds.RushDuration, err)
	}

	setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_DURATION": "20m", "HOLD_DURATION_RUSH": "20m", "HOLD_RUSH_RATE": "1", "HOLD_RUSH_PERIOD": "24h"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.Holds.RushDuration != 20*time.Minute || cfg.Holds.RushRate != 1 || cfg.Holds.RushPeriod != 24*time.Hour {
		t.Errorf("the widest valid settings (rush as long as normal): %+v, %v", cfg.Holds, err)
	}

	// An invalid HOLD_DURATION is reported as itself only: the rush default
	// stays 5m, not derived from it.
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_DURATION": "30s"})
	if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "HOLD_DURATION must be") || strings.Contains(err.Error(), "HOLD_DURATION_RUSH") {
		t.Errorf("HOLD_DURATION=30s: %v; want only HOLD_DURATION's error", err)
	}

	setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_DURATION": "5m", "HOLD_DURATION_RUSH": "6m"})
	if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "HOLD_DURATION_RUSH (6m0s)") || !strings.Contains(err.Error(), "HOLD_DURATION (5m0s)") {
		t.Errorf("a rush hold longer than a normal one: %v; want an error naming both", err)
	}

	for _, vars := range []map[string]string{
		{"HOLD_DURATION_RUSH": "11m"}, // longer than the default 10m
		{"HOLD_DURATION_RUSH": "59s"},
		{"HOLD_DURATION_RUSH": "soon"},
		{"HOLD_RUSH_RATE": "0"},
		{"HOLD_RUSH_RATE": "many"},
		{"HOLD_RUSH_PERIOD": "0s"},
		{"HOLD_RUSH_PERIOD": "25h"},
		{"HOLD_SPIN_LIMIT": "0/1h"},
		{"HOLD_SPIN_LIMIT": "5/25h"},
		{"HOLD_SPIN_LIMIT": "5/500ms"},
		{"HOLD_SPIN_LIMIT": "often"},
		{"HOLD_SPIN_LIMIT": "1001/1h"},
		{"HOLD_SPIN_LIMIT": "-1/1h"},
	} {
		vars["DATABASE_URL"] = validURL
		setEnv(t, vars)
		if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "HOLD_") {
			t.Errorf("%v: err = %v, want a HOLD_ error", vars, err)
		}
	}
}

func TestLoadRejectsInvalidDatabaseURL(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": "not a url ::"})

	_, err := Load(os.Getenv)
	if err == nil || !strings.Contains(err.Error(), "DATABASE_URL is invalid") {
		t.Errorf("err = %v, want DATABASE_URL is invalid", err)
	}
}

func TestLoadRedisURL(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "REDIS_URL": "redis://localhost:6379/0"})
	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RedisURL != "redis://localhost:6379/0" {
		t.Errorf("RedisURL = %q", cfg.RedisURL)
	}
}

func TestLoadRejectsInvalidRedisURLWithoutEchoingIt(t *testing.T) {
	const secret = "s3cret"
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "REDIS_URL": "http://:" + secret + "@localhost:6379"})

	_, err := Load(os.Getenv)
	if err == nil || !strings.Contains(err.Error(), "REDIS_URL is invalid") {
		t.Fatalf("err = %v, want REDIS_URL is invalid", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Error("the error message contains the password from REDIS_URL")
	}
}

func TestLoadRateLimitRedisURL(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "RATE_LIMIT_REDIS_URL": "redis://localhost:6380/0", "RATE_LIMIT_KEY_SECRET": testKeySecret})
	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimit.RedisURL != "redis://localhost:6380/0" {
		t.Errorf("RateLimit.RedisURL = %q", cfg.RateLimit.RedisURL)
	}

	// Optional: empty means in-memory limits only.
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	if cfg, err := Load(os.Getenv); err != nil || cfg.RateLimit.RedisURL != "" {
		t.Errorf("unset: RedisURL = %q, err = %v; want empty, no error", cfg.RateLimit.RedisURL, err)
	}
}

func TestLoadRejectsInvalidRateLimitRedisURLWithoutEchoingIt(t *testing.T) {
	const secret = "s3cret"
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "RATE_LIMIT_REDIS_URL": "http://:" + secret + "@localhost:6380"})

	_, err := Load(os.Getenv)
	if err == nil || !strings.Contains(err.Error(), "RATE_LIMIT_REDIS_URL is invalid") {
		t.Fatalf("err = %v, want RATE_LIMIT_REDIS_URL is invalid", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Error("the error message contains the password from RATE_LIMIT_REDIS_URL")
	}
}

// Rate limits in the cache Redis would be evicted when it is full, silently
// resetting limits and lockouts, so the same server is refused.
func TestLoadRejectsRateLimitsInTheCacheRedis(t *testing.T) {
	tests := []struct {
		name          string
		cache, limits string
		wantErr       bool
	}{
		{"same server and database", "redis://localhost:6379/0", "redis://localhost:6379/0", true},
		{"same server, other database", "redis://localhost:6379/0", "redis://localhost:6379/1", true},
		{"separate servers", "redis://localhost:6379/0", "redis://localhost:6380/0", false},
		{"no cache configured", "", "redis://localhost:6379/0", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, map[string]string{"DATABASE_URL": validURL, "REDIS_URL": tt.cache, "RATE_LIMIT_REDIS_URL": tt.limits, "RATE_LIMIT_KEY_SECRET": testKeySecret})
			_, err := Load(os.Getenv)
			if gotErr := err != nil && strings.Contains(err.Error(), "different Redis server"); gotErr != tt.wantErr {
				t.Errorf("err = %v, want an error: %v", err, tt.wantErr)
			}
		})
	}
}

func TestLoadAuthDefaults(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	a, rl := cfg.Auth, cfg.RateLimit
	if a.SessionIdle != 168*time.Hour || a.SessionAbsolute != 720*time.Hour {
		t.Errorf("sessions = %s idle, %s absolute; want 168h and 720h", a.SessionIdle, a.SessionAbsolute)
	}
	if a.PasswordHashConcurrency < 1 {
		t.Errorf("PasswordHashConcurrency = %d, want the number of CPUs", a.PasswordHashConcurrency)
	}
	if a.LockoutFailures != 5 || a.LockoutDuration != 15*time.Minute {
		t.Errorf("lockout = %d failures, %s; want 5 and 15m", a.LockoutFailures, a.LockoutDuration)
	}
	if rl.Signup.Limit != 10 || rl.Signup.Per != time.Hour || rl.Login.Limit != 30 || rl.Login.Per != 10*time.Minute {
		t.Errorf("signup %+v, login %+v; want 10/1h and 30/10m", rl.Signup, rl.Login)
	}
	if rl.KeySecret != nil {
		t.Error("KeySecret set without RATE_LIMIT_KEY_SECRET: main makes a random one then")
	}
}

func TestLoadRejectsBadAuthSettings(t *testing.T) {
	tests := map[string]struct {
		env  map[string]string
		want string
	}{
		"idle of one hour":             {map[string]string{"SESSION_IDLE_TIMEOUT": "1h"}, "SESSION_IDLE_TIMEOUT must be over 1h"},
		"idle not a duration":          {map[string]string{"SESSION_IDLE_TIMEOUT": "a week"}, "SESSION_IDLE_TIMEOUT must be a duration"},
		"absolute shorter":             {map[string]string{"SESSION_IDLE_TIMEOUT": "48h", "SESSION_ABSOLUTE_TIMEOUT": "24h"}, "must be at least SESSION_IDLE_TIMEOUT"},
		"no hashing at all":            {map[string]string{"PASSWORD_HASH_CONCURRENCY": "0"}, "PASSWORD_HASH_CONCURRENCY"},
		"too many hashes at once":      {map[string]string{"PASSWORD_HASH_CONCURRENCY": strconv.Itoa(maxHashesPerCPU*runtime.NumCPU() + 1)}, "PASSWORD_HASH_CONCURRENCY must be at most"},
		"no failures allowed":          {map[string]string{"LOGIN_LOCKOUT_FAILURES": "0"}, "LOGIN_LOCKOUT_FAILURES"},
		"a negative lockout":           {map[string]string{"LOGIN_LOCKOUT_DURATION": "-15m"}, "LOGIN_LOCKOUT_DURATION"},
		"a lockout under a second":     {map[string]string{"LOGIN_LOCKOUT_DURATION": "500ms"}, "LOGIN_LOCKOUT_DURATION must be at least 1s"},
		"no challenge failures":        {map[string]string{"LOGIN_CHALLENGE_FAILURES": "0"}, "LOGIN_CHALLENGE_FAILURES"},
		"a challenge window too short": {map[string]string{"LOGIN_CHALLENGE_WINDOW": "10ms"}, "LOGIN_CHALLENGE_WINDOW must be at least 1s"},
		"a bad signup rule":            {map[string]string{"RATE_LIMIT_SIGNUP": "ten per hour"}, "RATE_LIMIT_SIGNUP"},
		"a bad password change rule":   {map[string]string{"RATE_LIMIT_PASSWORD_CHANGE": "5 an hour"}, "RATE_LIMIT_PASSWORD_CHANGE"},
		"limits Redis, no secret":      {map[string]string{"RATE_LIMIT_REDIS_URL": "redis://localhost:6380/0"}, "RATE_LIMIT_KEY_SECRET is required"},
		"a secret that is too short":   {map[string]string{"RATE_LIMIT_KEY_SECRET": "c2hvcnQ="}, "at least 32 random bytes"},
		"a secret that isn't base64":   {map[string]string{"RATE_LIMIT_KEY_SECRET": "not base64 at all!!"}, "at least 32 random bytes"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tt.env["DATABASE_URL"] = validURL
			setEnv(t, tt.env)
			if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

// The secret decodes to its bytes, and is never repeated in an error.
func TestLoadKeySecret(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "RATE_LIMIT_KEY_SECRET": testKeySecret})
	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if string(cfg.RateLimit.KeySecret) != "0123456789abcdef0123456789abcdef" {
		t.Errorf("KeySecret = %q, want the decoded 32 bytes", cfg.RateLimit.KeySecret)
	}

	const short = "c2VjcmV0LXZhbHVl" // "secret-value", too short
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "RATE_LIMIT_KEY_SECRET": short})
	_, err = Load(os.Getenv)
	if err == nil || strings.Contains(err.Error(), short) || strings.Contains(err.Error(), "secret-value") {
		t.Errorf("err = %v, want an error that doesn't repeat the secret", err)
	}
}

// SESSION_TOKEN_SECRET is required in production only; elsewhere an empty
// one is nil (main makes a random one). A bad one is refused anywhere, and
// never repeated in an error.
func TestLoadSessionTokenSecret(t *testing.T) {
	for name, tt := range map[string]struct {
		env, secret string
		wantErr     string
		wantLen     int
	}{
		"development, none":      {"development", "", "", 0},
		"test, none":             {"test", "", "", 0},
		"production, none":       {"production", "", "SESSION_TOKEN_SECRET is required in production", 0},
		"production, given":      {"production", testKeySecret, "", 32},
		"development, too short": {"development", "c2hvcnQ=", "SESSION_TOKEN_SECRET must be at least 32", 0},
		"not base64":             {"development", "not base64 at all!!", "SESSION_TOKEN_SECRET must be at least 32", 0},
	} {
		t.Run(name, func(t *testing.T) {
			setEnv(t, map[string]string{"DATABASE_URL": validURL, "ENV": tt.env, "SESSION_TOKEN_SECRET": tt.secret,
				"PAYMENT_WEBHOOK_SECRET": testKeySecret, "PAYMENT_PROVIDER_URL": "https://pay.example", "PAYMENT_PROVIDER_API_KEY": "k"})
			cfg, err := Load(os.Getenv)
			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
				}
				if tt.secret != "" && strings.Contains(err.Error(), tt.secret) {
					t.Error("the error repeats the secret")
				}
			case err != nil:
				t.Fatalf("Load: %v", err)
			case len(cfg.Auth.SessionTokenSecret) != tt.wantLen:
				t.Errorf("secret of %d bytes, want %d", len(cfg.Auth.SessionTokenSecret), tt.wantLen)
			}
		})
	}
}

// The worker reads only its own settings: in production it starts without
// the API's secrets, which Load would require, and still checks the
// settings it does use (the payment provider's, for the refunds job, build
// step 5).
func TestLoadWorker(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "ENV": "production", "REDIS_URL": "redis://localhost:6379/0",
		"PAYMENT_PROVIDER_URL": "https://pay.example", "PAYMENT_PROVIDER_API_KEY": "k"})
	if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "SESSION_TOKEN_SECRET is required") {
		t.Fatalf("Load: %v, want the API's secret required (else this test proves nothing)", err)
	}
	cfg, err := LoadWorker(os.Getenv)
	if err != nil {
		t.Fatalf("LoadWorker: %v", err)
	}
	if cfg.Env != "production" || cfg.DatabaseURL != validURL || cfg.RedisURL != "redis://localhost:6379/0" || cfg.LogLevel != slog.LevelInfo {
		t.Errorf("worker config %+v, want production, the URLs and info", cfg)
	}
	if cfg.SessionCleanupInterval != time.Hour {
		t.Errorf("default SessionCleanupInterval = %s, want 1h", cfg.SessionCleanupInterval)
	}
	if cfg.ProviderURL != "https://pay.example" || cfg.ProviderAPIKey != "k" || cfg.PaymentExpiryGrace != 2*time.Minute ||
		cfg.RefundRetryMin != time.Minute || cfg.RefundRetryMax != time.Hour || cfg.RefundAlertAfter != 24*time.Hour {
		t.Errorf("worker payment settings %+v; want the provider, grace 2m, refunds 1m to 1h, alert after 24h", cfg)
	}
	// In production the provider is required, as for the API.
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "ENV": "production"})
	_, err = LoadWorker(os.Getenv)
	for _, want := range []string{"PAYMENT_PROVIDER_URL is required in production", "PAYMENT_PROVIDER_API_KEY is required in production"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("production worker without the provider: %v; want %q", err, want)
		}
	}

	setEnv(t, map[string]string{"DATABASE_URL": validURL, "SESSION_CLEANUP_INTERVAL": "15m"})
	if cfg, err := LoadWorker(os.Getenv); err != nil || cfg.SessionCleanupInterval != 15*time.Minute {
		t.Errorf("SESSION_CLEANUP_INTERVAL=15m: %s, %v; want 15m", cfg.SessionCleanupInterval, err)
	}
	for _, raw := range []string{"30s", "25h", "0", "-1h", "hourly"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "SESSION_CLEANUP_INTERVAL": raw})
		if _, err := LoadWorker(os.Getenv); err == nil || !strings.Contains(err.Error(), "SESSION_CLEANUP_INTERVAL") {
			t.Errorf("SESSION_CLEANUP_INTERVAL=%s: %v, want refused", raw, err)
		}
	}

	// Outside production: fakepay on this machine, the key optional (the
	// refunds job is then off), but required with a URL set.
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	if cfg, err := LoadWorker(os.Getenv); err != nil || cfg.ProviderURL != "http://localhost:8090" || cfg.ProviderAPIKey != "" {
		t.Errorf("development defaults: %+v, %v; want fakepay on this machine, no key", cfg, err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_PROVIDER_URL": "http://pay.test"})
	if _, err := LoadWorker(os.Getenv); err == nil || !strings.Contains(err.Error(), "PAYMENT_PROVIDER_API_KEY is required when PAYMENT_PROVIDER_URL is set") {
		t.Errorf("a URL without its key: %v; want refused", err)
	}

	// The refund settings: overrides; all more than 0; the shortest wait
	// at most the longest (equal is fine); reported together.
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_EXPIRY_GRACE": "30s", "REFUND_RETRY_MIN": "10s",
		"REFUND_RETRY_MAX": "10s", "REFUND_ALERT_AFTER": "1h"})
	if cfg, err := LoadWorker(os.Getenv); err != nil || cfg.PaymentExpiryGrace != 30*time.Second || cfg.RefundRetryMin != 10*time.Second ||
		cfg.RefundRetryMax != 10*time.Second || cfg.RefundAlertAfter != time.Hour {
		t.Errorf("refund overrides: %+v, %v", cfg, err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_EXPIRY_GRACE": "0", "REFUND_RETRY_MIN": "-1m",
		"REFUND_RETRY_MAX": "soon", "REFUND_ALERT_AFTER": "0s"})
	_, err = LoadWorker(os.Getenv)
	for _, want := range []string{"PAYMENT_EXPIRY_GRACE", "REFUND_RETRY_MIN", "REFUND_RETRY_MAX", "REFUND_ALERT_AFTER"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("bad refund settings: %v; want %s reported", err, want)
		}
	}
	// The bounds (build step 5 fixes, item 4): the shortest wait at least
	// the provider's timeout plus its margin (7s), at most 24h; the
	// longest at most 7 days; the alert at most 30 days; the grace at most
	// 1h. Reported together.
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "REFUND_RETRY_MIN": "7s", "REFUND_RETRY_MAX": "168h",
		"REFUND_ALERT_AFTER": "720h", "PAYMENT_EXPIRY_GRACE": "1h"})
	if _, err := LoadWorker(os.Getenv); err != nil {
		t.Errorf("settings at their bounds: %v; want accepted", err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "REFUND_RETRY_MIN": "6999ms", "REFUND_RETRY_MAX": "169h",
		"REFUND_ALERT_AFTER": "721h", "PAYMENT_EXPIRY_GRACE": "61m"})
	_, err = LoadWorker(os.Getenv)
	for _, want := range []string{"REFUND_RETRY_MIN must be between 7s", "REFUND_RETRY_MAX must be at most 168h0m0s",
		"REFUND_ALERT_AFTER must be at most 720h0m0s", "PAYMENT_EXPIRY_GRACE must be at most 1h0m0s"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("settings past their bounds: %v; want %q", err, want)
		}
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "REFUND_RETRY_MIN": "25h", "REFUND_RETRY_MAX": "48h"})
	if _, err := LoadWorker(os.Getenv); err == nil || !strings.Contains(err.Error(), "REFUND_RETRY_MIN must be between") {
		t.Errorf("a shortest wait over 24h: %v; want refused", err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "REFUND_RETRY_MIN": "2h", "REFUND_RETRY_MAX": "1h"})
	if _, err := LoadWorker(os.Getenv); err == nil || !strings.Contains(err.Error(), "REFUND_RETRY_MIN (2h0m0s) must not be longer than REFUND_RETRY_MAX (1h0m0s)") {
		t.Errorf("min over max: %v; want refused", err)
	}

	setEnv(t, map[string]string{"ENV": "staging", "REDIS_URL": "not a url", "LOG_LEVEL": "loud"})
	_, err = LoadWorker(os.Getenv)
	for _, want := range []string{"ENV must be", "DATABASE_URL is required", "REDIS_URL is invalid", "LOG_LEVEL must be"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("LoadWorker err %v, want it to report %q", err, want)
		}
	}
}

// The payment settings (Step 5 design 5.6): their defaults; the provider's
// URL and API key required in production only (elsewhere fakepay on this
// machine, and an empty key allowed); the bounds of each, reported
// together.
func TestLoadPayments(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	cfg, err := Load(os.Getenv)
	want := PaymentsConfig{ProviderURL: "http://localhost:8090", ProviderTimeout: 5 * time.Second, HoldExtension: 5 * time.Minute, HoldMaxLifetime: 30 * time.Minute, MaxAttemptsPerHold: 3, MaxRowsPerHold: 10, ExpiryGrace: 2 * time.Minute}
	if err != nil || !reflect.DeepEqual(cfg.Payments, want) {
		t.Fatalf("defaults: %+v, %v; want %+v", cfg.Payments, err, want)
	}

	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_WEBHOOK_SECRET": testKeySecret, "PAYMENT_PROVIDER_URL": "https://pay.example/", "PAYMENT_PROVIDER_API_KEY": "k",
		"HOLD_PAYMENT_EXTENSION": "1m", "HOLD_MAX_LIFETIME": "2h", "PAYMENT_MAX_ATTEMPTS_PER_HOLD": "20", "PAYMENT_MAX_ROWS_PER_HOLD": "25",
		"PAYMENT_EXPIRY_GRACE": "45s"})
	cfg, err = Load(os.Getenv)
	want = PaymentsConfig{ProviderURL: "https://pay.example", ProviderAPIKey: "k", WebhookSecret: []byte("0123456789abcdef0123456789abcdef"), ProviderTimeout: 5 * time.Second, HoldExtension: time.Minute, HoldMaxLifetime: 2 * time.Hour, MaxAttemptsPerHold: 20, MaxRowsPerHold: 25, ExpiryGrace: 45 * time.Second}
	if err != nil || !reflect.DeepEqual(cfg.Payments, want) {
		t.Errorf("the bounds: %+v, %v; want %+v", cfg.Payments, err, want)
	}

	// HOLD_MAX_LIFETIME's default follows a longer HOLD_DURATION.
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "HOLD_DURATION": "1h"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.Payments.HoldMaxLifetime != time.Hour {
		t.Errorf("HOLD_DURATION=1h alone: max lifetime %s, %v; want 1h", cfg.Payments.HoldMaxLifetime, err)
	}

	// A key the Authorization header can't carry (a line break or a DEL
	// inside it) is refused at startup, in every environment, without
	// repeating it. Around it, they are trimmed (last review, item 3).
	for _, key := range []string{"k-sec\rret", "k-sec\nret", "k-sec\r\nret", "k-sec\x7fret"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_WEBHOOK_SECRET": testKeySecret, "PAYMENT_PROVIDER_URL": "https://pay.example", "PAYMENT_PROVIDER_API_KEY": key})
		_, err := Load(os.Getenv)
		if err == nil || !strings.Contains(err.Error(), "PAYMENT_PROVIDER_API_KEY contains characters not allowed in an HTTP header") {
			t.Errorf("key %q: %v; want refused", key, err)
		} else if strings.Contains(err.Error(), "k-sec") {
			t.Errorf("key %q: the error repeats the key: %v", key, err)
		}
	}
	// Trimmed like FAKEPAY_API_KEY: a leading space, a trailing line ending.
	for _, key := range []string{" k-secret", "k-secret\r", "\tk-secret\r\n"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_WEBHOOK_SECRET": testKeySecret, "PAYMENT_PROVIDER_URL": "https://pay.example", "PAYMENT_PROVIDER_API_KEY": key})
		if cfg, err := Load(os.Getenv); err != nil || cfg.Payments.ProviderAPIKey != "k-secret" {
			t.Errorf("key %q: %v, trimmed to %q; want k-secret", key, err, cfg.Payments.ProviderAPIKey)
		}
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_WEBHOOK_SECRET": testKeySecret, "PAYMENT_PROVIDER_URL": "https://pay.example", "PAYMENT_PROVIDER_API_KEY": "   "})
	if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "PAYMENT_PROVIDER_API_KEY is required when PAYMENT_PROVIDER_URL is set") {
		t.Errorf("a key of spaces only: %v; want required (it is empty)", err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_WEBHOOK_SECRET": testKeySecret, "PAYMENT_PROVIDER_URL": "https://pay.example", "PAYMENT_PROVIDER_API_KEY": "k with spaces\tand a tab"})
	if _, err := Load(os.Getenv); err != nil {
		t.Errorf("a key with a space and a tab (valid in a header): %v; want accepted", err)
	}

	// PAYMENT_WEBHOOK_SECRET (build step 4): decoded like fakepay's
	// FAKEPAY_SECRET (any base64, trimmed, at least 32 bytes); required
	// with a provider URL and in production; optional with the default URL
	// elsewhere. Never repeated in an error.
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_PROVIDER_URL": "https://pay.example", "PAYMENT_PROVIDER_API_KEY": "k",
		"PAYMENT_WEBHOOK_SECRET": " MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY\r\n"}) // unpadded, spaced
	if cfg, err := Load(os.Getenv); err != nil || string(cfg.Payments.WebhookSecret) != "0123456789abcdef0123456789abcdef" {
		t.Errorf("an unpadded, spaced secret: %q, %v; want decoded", cfg.Payments.WebhookSecret, err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	if cfg, err := Load(os.Getenv); err != nil || cfg.Payments.WebhookSecret != nil {
		t.Errorf("no secret with the default URL: %q, %v; want allowed, empty", cfg.Payments.WebhookSecret, err)
	}
	for _, tc := range []struct {
		vars map[string]string
		want string
	}{
		{map[string]string{"PAYMENT_PROVIDER_URL": "https://pay.example", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_WEBHOOK_SECRET is required when PAYMENT_PROVIDER_URL is set"},
		{map[string]string{"ENV": "production"}, "PAYMENT_WEBHOOK_SECRET is required in production"},
		{map[string]string{"PAYMENT_WEBHOOK_SECRET": "c2hvcnQtc2VjcmV0"}, "PAYMENT_WEBHOOK_SECRET must decode to at least 32 bytes"},
		{map[string]string{"PAYMENT_WEBHOOK_SECRET": "not base64 !!"}, "PAYMENT_WEBHOOK_SECRET must be base64 of at least 32 random bytes"},
	} {
		tc.vars["DATABASE_URL"] = validURL
		setEnv(t, tc.vars)
		_, err := Load(os.Getenv)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v; want %q", tc.vars, err, tc.want)
		} else if s := tc.vars["PAYMENT_WEBHOOK_SECRET"]; s != "" && strings.Contains(err.Error(), s) {
			t.Errorf("%v: the error repeats the secret: %v", tc.vars, err)
		}
	}

	setEnv(t, map[string]string{"ENV": "production", "DATABASE_URL": validURL})
	if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "PAYMENT_PROVIDER_URL is required in production") ||
		!strings.Contains(err.Error(), "PAYMENT_PROVIDER_API_KEY is required in production") {
		t.Errorf("production without them: %v; want both required", err)
	}

	for _, tc := range []struct {
		vars map[string]string
		want string
	}{
		{map[string]string{"PAYMENT_PROVIDER_URL": "ftp://pay.example", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must be an http or https URL"},
		{map[string]string{"PAYMENT_PROVIDER_URL": "https://", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must be an http or https URL"},
		{map[string]string{"ENV": "production", "PAYMENT_PROVIDER_URL": "https://", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must be an http or https URL"},
		{map[string]string{"PAYMENT_PROVIDER_URL": "https:///sessions", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must be an http or https URL"},
		{map[string]string{"PAYMENT_PROVIDER_URL": "https://:443", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must be an http or https URL"},
		{map[string]string{"PAYMENT_PROVIDER_URL": "https://user:pw@pay.example", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must not contain a user, a query or a fragment"},
		{map[string]string{"PAYMENT_PROVIDER_URL": "https://pay.example/api?x=1", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must not contain a user, a query or a fragment"},
		{map[string]string{"PAYMENT_PROVIDER_URL": "https://pay.example/api?", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must not contain a user, a query or a fragment"},
		{map[string]string{"PAYMENT_PROVIDER_URL": "https://pay.example/api#top", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must not contain a user, a query or a fragment"},
		{map[string]string{"PAYMENT_MAX_ROWS_PER_HOLD": "101"}, "PAYMENT_MAX_ROWS_PER_HOLD must be between 1 and 100, got 101"},
		{map[string]string{"PAYMENT_MAX_ROWS_PER_HOLD": "0"}, "PAYMENT_MAX_ROWS_PER_HOLD"},
		{map[string]string{"PAYMENT_MAX_ROWS_PER_HOLD": "2"}, "PAYMENT_MAX_ROWS_PER_HOLD (2) must be at least PAYMENT_MAX_ATTEMPTS_PER_HOLD (3)"},
		// A URL set on purpose needs its key, in every environment.
		{map[string]string{"PAYMENT_PROVIDER_URL": "http://localhost:8090"}, "PAYMENT_PROVIDER_API_KEY is required when PAYMENT_PROVIDER_URL is set"},
		{map[string]string{"ENV": "production", "PAYMENT_PROVIDER_URL": "http://pay.example", "PAYMENT_PROVIDER_API_KEY": "k"}, "PAYMENT_PROVIDER_URL must be an https URL in production"},
		{map[string]string{"HOLD_PAYMENT_EXTENSION": "59s"}, "HOLD_PAYMENT_EXTENSION must be at least 1m0s"},
		{map[string]string{"HOLD_MAX_LIFETIME": "2h1m"}, "HOLD_MAX_LIFETIME must be at most 2h0m0s"},
		{map[string]string{"HOLD_MAX_LIFETIME": "9m"}, "HOLD_MAX_LIFETIME (9m0s) must be at least HOLD_DURATION (10m0s)"},
		{map[string]string{"HOLD_DURATION": "1h", "HOLD_MAX_LIFETIME": "45m"}, "HOLD_MAX_LIFETIME (45m0s) must be at least HOLD_DURATION (1h0m0s)"},
		{map[string]string{"HOLD_DURATION": "5m", "HOLD_MAX_LIFETIME": "10m", "HOLD_PAYMENT_EXTENSION": "11m"}, "HOLD_PAYMENT_EXTENSION (11m0s) must not be longer than HOLD_MAX_LIFETIME (10m0s)"},
		{map[string]string{"PAYMENT_MAX_ATTEMPTS_PER_HOLD": "21"}, "PAYMENT_MAX_ATTEMPTS_PER_HOLD must be between 1 and 20, got 21"},
		{map[string]string{"PAYMENT_MAX_ATTEMPTS_PER_HOLD": "0"}, "PAYMENT_MAX_ATTEMPTS_PER_HOLD"},
	} {
		tc.vars["DATABASE_URL"] = validURL
		setEnv(t, tc.vars)
		if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v; want %q", tc.vars, err, tc.want)
		}
	}

	// The lifetime's problems are reported together, not the first only.
	for _, tc := range []struct {
		vars map[string]string
		want []string
	}{
		{map[string]string{"HOLD_MAX_LIFETIME": "3h", "HOLD_PAYMENT_EXTENSION": "4h"},
			[]string{"HOLD_MAX_LIFETIME must be at most 2h0m0s", "HOLD_PAYMENT_EXTENSION (4h0m0s) must not be longer than HOLD_MAX_LIFETIME (3h0m0s)"}},
		{map[string]string{"HOLD_DURATION": "1h", "HOLD_MAX_LIFETIME": "45m", "HOLD_PAYMENT_EXTENSION": "50m"},
			[]string{"HOLD_MAX_LIFETIME (45m0s) must be at least HOLD_DURATION (1h0m0s)", "HOLD_PAYMENT_EXTENSION (50m0s) must not be longer than HOLD_MAX_LIFETIME (45m0s)"}},
	} {
		tc.vars["DATABASE_URL"] = validURL
		setEnv(t, tc.vars)
		_, err := Load(os.Getenv)
		for _, want := range tc.want {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%v: %v; want %q among them", tc.vars, err, want)
			}
		}
	}
}

// DB_MAX_CONNS sizes the API's pool (PoolOptions) and bounds
// WEBHOOK_MAX_CONCURRENT, one number for both (closing the webhook work).
func TestLoadDBMaxConns(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if o := cfg.PoolOptions(); cfg.DBMaxConns != 10 || o.MaxConns != 10 || o.MinConns != 2 {
		t.Errorf("defaults: DB_MAX_CONNS %d, pool %d/%d; want 10, max 10, min 2", cfg.DBMaxConns, o.MaxConns, o.MinConns)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "DB_MAX_CONNS": "40", "WEBHOOK_MAX_CONCURRENT": "39"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.PoolOptions().MaxConns != 40 {
		t.Errorf("DB_MAX_CONNS=40 with 39 webhook slots: %v; want accepted, a pool of 40", err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "DB_MAX_CONNS": "2", "WEBHOOK_MAX_CONCURRENT": "1"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.PoolOptions().MaxConns != 2 || cfg.PoolOptions().MinConns != 2 {
		t.Errorf("DB_MAX_CONNS=2: %v; want accepted, max 2, min 2", err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "DB_MAX_CONNS": "4", "WEBHOOK_MAX_CONCURRENT": "4"})
	if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "WEBHOOK_MAX_CONCURRENT must be below DB_MAX_CONNS (4)") {
		t.Errorf("4 webhook slots, DB_MAX_CONNS=4: %v; want refused against the pool's own setting", err)
	}
	for _, bad := range []string{"0", "1001", "ten"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "DB_MAX_CONNS": bad})
		if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "DB_MAX_CONNS") {
			t.Errorf("DB_MAX_CONNS=%s: %v; want it refused", bad, err)
		}
	}
}

// The API refuses a PAYMENT_EXPIRY_GRACE over 1h, like the worker (build
// step 5 fixes, item 4); 1h itself is fine.
func TestLoadPaymentExpiryGraceBound(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_EXPIRY_GRACE": "1h"})
	if cfg, err := Load(os.Getenv); err != nil || cfg.Payments.ExpiryGrace != time.Hour {
		t.Errorf("1h: %v, %v; want accepted", cfg.Payments.ExpiryGrace, err)
	}
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "PAYMENT_EXPIRY_GRACE": "1h1s"})
	if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "PAYMENT_EXPIRY_GRACE must be at most 1h0m0s") {
		t.Errorf("1h1s: %v; want refused", err)
	}
}

// Tracing (step 3c): off by default with every trace kept; both loaders
// read the two settings and report their problems with the rest (their
// rules are tracing.ReadConfig's, tested there).
func TestLoadTracing(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	cfg, err := Load(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tracing.Endpoint != "" || cfg.Tracing.SampleRatio != 1 {
		t.Errorf("default tracing %+v, want off, ratio 1", cfg.Tracing)
	}

	setEnv(t, map[string]string{"DATABASE_URL": validURL, "OTEL_EXPORTER_OTLP_ENDPOINT": "http://localhost:4318", "TRACE_SAMPLE_RATIO": "0.1"})
	cfg, err = Load(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := LoadWorker(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]float64{"Load": cfg.Tracing.SampleRatio, "LoadWorker": worker.Tracing.SampleRatio} {
		if got != 0.1 {
			t.Errorf("%s: ratio %v, want 0.1", name, got)
		}
	}
	if cfg.Tracing.Endpoint != "http://localhost:4318" || worker.Tracing.Endpoint != "http://localhost:4318" {
		t.Errorf("endpoints %q, %q", cfg.Tracing.Endpoint, worker.Tracing.Endpoint)
	}

	setEnv(t, map[string]string{"DATABASE_URL": validURL, "OTEL_EXPORTER_OTLP_ENDPOINT": "localhost", "TRACE_SAMPLE_RATIO": "2", "PORT": "x"})
	for name, load := range map[string]func() error{
		"Load":       func() error { _, err := Load(os.Getenv); return err },
		"LoadWorker": func() error { _, err := LoadWorker(os.Getenv); return err },
	} {
		err := load()
		for _, want := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "TRACE_SAMPLE_RATIO"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %s reported", name, err, want)
			}
		}
	}

	// Production: https only (3c fixes).
	setEnv(t, map[string]string{"DATABASE_URL": validURL, "ENV": "production", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://jaeger:4318"})
	for name, load := range map[string]func() error{
		"Load":       func() error { _, err := Load(os.Getenv); return err },
		"LoadWorker": func() error { _, err := LoadWorker(os.Getenv); return err },
	} {
		if err := load(); err == nil || !strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_ENDPOINT must be https in production") {
			t.Errorf("%s in production with an http endpoint: %v", name, err)
		}
	}
}

// METRICS_ADDR (step 3d, S2 B): this machine only unless set, an IP
// address, the API's and the worker's alike.
func TestLoadMetricsAddr(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": validURL})
	if cfg, err := Load(os.Getenv); err != nil || cfg.MetricsAddr != "127.0.0.1" {
		t.Errorf("default METRICS_ADDR: %q, %v; want 127.0.0.1", cfg.MetricsAddr, err)
	}
	if cfg, err := LoadWorker(os.Getenv); err != nil || cfg.MetricsAddr != "127.0.0.1" {
		t.Errorf("the worker's default METRICS_ADDR: %q, %v; want 127.0.0.1", cfg.MetricsAddr, err)
	}
	for _, raw := range []string{"0.0.0.0", "::", "::1", "10.0.0.5"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "METRICS_ADDR": raw})
		if cfg, err := Load(os.Getenv); err != nil || cfg.MetricsAddr != raw {
			t.Errorf("METRICS_ADDR=%s: %q, %v", raw, cfg.MetricsAddr, err)
		}
		if cfg, err := LoadWorker(os.Getenv); err != nil || cfg.MetricsAddr != raw {
			t.Errorf("the worker's METRICS_ADDR=%s: %q, %v", raw, cfg.MetricsAddr, err)
		}
	}
	for _, raw := range []string{"localhost", "127.0.0.1:9091", "every", "[::1]"} {
		setEnv(t, map[string]string{"DATABASE_URL": validURL, "METRICS_ADDR": raw})
		if _, err := Load(os.Getenv); err == nil || !strings.Contains(err.Error(), "METRICS_ADDR must be an IP address") {
			t.Errorf("METRICS_ADDR=%s: %v, want refused", raw, err)
		}
		if _, err := LoadWorker(os.Getenv); err == nil || !strings.Contains(err.Error(), "METRICS_ADDR must be an IP address") {
			t.Errorf("the worker's METRICS_ADDR=%s: %v, want refused", raw, err)
		}
	}
}
