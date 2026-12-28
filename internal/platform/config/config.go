// Package config reads the application's settings from environment
// variables and checks them.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"golang.org/x/net/http/httpguts"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/webhooksig"
)

// Config holds every setting the API needs, already checked.
type Config struct {
	Env  string // "development", "production" or "test"
	Port int    // port the HTTP server listens on
	// MetricsPort is the port of the metrics server, /metrics only (step
	// 3, M2 A): never the public API's. (METRICS_PORT, default 9091)
	MetricsPort int
	// MetricsAddr is the interface the metrics server listens on, an IP
	// address (METRICS_ADDR, default 127.0.0.1: never open to the network
	// unless asked; 0.0.0.0 for every interface, as a container or a
	// Prometheus on another machine needs; step 3d, S2 B). The worker
	// reads it too.
	MetricsAddr string
	DatabaseURL string     // Postgres connection string
	LogLevel    slog.Level // lowest level that is logged
	// Tracing is where spans go and how many traces are kept (step 3c:
	// OTEL_EXPORTER_OTLP_ENDPOINT, empty = off; TRACE_SAMPLE_RATIO, 0 to 1,
	// default 1).
	Tracing tracing.Config
	// DBMaxConns is the most connections the API's database pool opens,
	// 1 to 1000; WEBHOOK_MAX_CONCURRENT must stay below it. Read it
	// through PoolOptions, so the pool and that check use one number.
	// (DB_MAX_CONNS, default 10)
	DBMaxConns int

	// RedisURL is the Redis server used as a cache, e.g.
	// "redis://localhost:6379/0". Empty means no cache: everything is read
	// from Postgres. Optional, because the cache is only a speed-up. (REDIS_URL)
	RedisURL string

	// TrustedProxies are the proxies in front of the API whose
	// X-Forwarded-For header is believed. Empty means none: the client IP
	// is always the connection's own address.
	TrustedProxies []netip.Prefix

	RateLimit RateLimitConfig

	Auth AuthConfig

	CORS CORSConfig

	Holds HoldsConfig

	Payments PaymentsConfig

	// RequestTimeout is how long one request may take before its context is
	// cancelled, stopping its database work. Always less than WriteTimeout,
	// so the timeout response can still be sent. (REQUEST_TIMEOUT)
	RequestTimeout time.Duration
}

// HoldsConfig configures ticket holds (docs/api-design.md, Step 4 design
// 4.9). API settings only: the worker reads none.
type HoldsConfig struct {
	// Duration is how long a hold lasts: its expires_at is set this far
	// from Postgres's now() when it is created, and never moves. Between
	// minHoldDuration and maxHoldDuration. (HOLD_DURATION, default 10m)
	Duration time.Duration
	// RushDuration is the length of a hold created while its event is in
	// rush (Step 4 design 4.2): at least minHoldDuration, and at most
	// Duration (decided 2026-12-06). (HOLD_DURATION_RUSH, default the
	// shorter of 5m and HOLD_DURATION)
	RushDuration time.Duration
	// RushRate is how many distinct fans creating a hold for one event
	// within a minute turn rush on for it. (HOLD_RUSH_RATE, default 100)
	RushRate int
	// RushPeriod is the time rule: an event with a sale window that opened
	// less than this ago is in rush, whatever the demand. At most
	// maxHoldRushPeriod. (HOLD_RUSH_PERIOD, default 1h)
	RushPeriod time.Duration
	// SpinLimit is the anti-spinning limit: a fan with Limit holds for one
	// event that ended without a purchase (expired or released) within Per
	// can't start another until the Limit-th most recent of them leaves the
	// period (with exactly Limit, the oldest; 429 hold_limit, Step 4 design
	// 4.5). Limit between 1 and maxHoldSpinLimit, Per between 1s and
	// maxHoldSpinPeriod. (HOLD_SPIN_LIMIT, default 5/1h)
	SpinLimit ratelimit.Rule
}

// PaymentsConfig configures payments (docs/api-design.md, Step 5 design
// 5.6). API settings only.
type PaymentsConfig struct {
	// ProviderURL is the payment provider's merchant API (cmd/fakepay).
	// Required in production; elsewhere it defaults to fakepay on this
	// machine. (PAYMENT_PROVIDER_URL, default http://localhost:8090)
	ProviderURL string
	// ProviderAPIKey is sent to the provider as "Authorization: Bearer"
	// (fakepay's FAKEPAY_API_KEY, the same value). Required whenever
	// PAYMENT_PROVIDER_URL is set, in every environment, and in
	// production; only with the default URL may it be empty (fakepay then
	// refuses every session, and the API logs a warning at startup).
	// Never logged. (PAYMENT_PROVIDER_API_KEY)
	ProviderAPIKey string
	// WebhookSecret checks the provider's webhook signatures (D3):
	// fakepay's FAKEPAY_SECRET, the same value, base64 of at least 32
	// bytes, decoded as fakepay decodes it (webhooksig.DecodeSecret).
	// Required when and where ProviderAPIKey is; with the default URL it
	// may be empty outside production (the webhook then refuses every
	// event, and the API warns at startup). Never logged.
	// (PAYMENT_WEBHOOK_SECRET)
	WebhookSecret []byte
	// ProviderTimeout bounds one call to the provider: the constant
	// PaymentProviderTimeout, not a setting. REQUEST_TIMEOUT must be
	// longer by at least providerTimeoutMargin, so a slow provider is a
	// 503 the fan can retry, not a request timeout.
	ProviderTimeout time.Duration
	// HoldExtension: starting a payment extends the hold to now + this,
	// and the provider session ends then too (D6). Between 1m and
	// HoldMaxLifetime. (HOLD_PAYMENT_EXTENSION, default 5m)
	HoldExtension time.Duration
	// HoldMaxLifetime caps any hold at its created_at + this: the
	// extension never goes past it. At least HOLD_DURATION, at most 2h.
	// (HOLD_MAX_LIFETIME, default 30m, or HOLD_DURATION when longer)
	HoldMaxLifetime time.Duration
	// MaxAttemptsPerHold bounds the hold's payments that got a checkout
	// page, 1 to 20 (D7; also limits card testing).
	// (PAYMENT_MAX_ATTEMPTS_PER_HOLD, default 3)
	MaxAttemptsPerHold int
	// MaxRowsPerHold bounds all of a hold's payment rows, with a page or
	// not, from MaxAttemptsPerHold to 100: payments failed before their
	// page aren't attempts, and this keeps their number finite.
	// (PAYMENT_MAX_ROWS_PER_HOLD, default 10)
	MaxRowsPerHold int
	// ExpiryGrace: a payment in progress whose session ended longer ago
	// than this, with no word from the provider, is abandoned (D15, build
	// step 5): the expiry worker, or a change to its hold, fails it and
	// expires the hold; until then the hold waits for the provider. Read
	// by the worker too. (PAYMENT_EXPIRY_GRACE, default 2m)
	ExpiryGrace time.Duration
}

// The bounds of the payment settings.
const (
	minHoldPaymentExtension = time.Minute
	maxHoldMaxLifetime      = 2 * time.Hour
	maxPaymentAttempts      = 20
	maxPaymentRows          = 100
	defaultProviderURL      = "http://localhost:8090"
	defaultHoldMaxLifetime  = 30 * time.Minute
	// defaultPaymentExpiryGrace is PAYMENT_EXPIRY_GRACE's default (D15).
	defaultPaymentExpiryGrace = "2m"
)

// PaymentProviderTimeout bounds one call to the payment provider
// (PaymentsConfig.ProviderTimeout).
const PaymentProviderTimeout = 5 * time.Second

// providerTimeoutMargin is how much longer than PaymentProviderTimeout
// REQUEST_TIMEOUT must be: the time POST /payments spends before and
// after the provider call (its transaction, storing the checkout URL)
// and writing the 503.
const providerTimeoutMargin = 2 * time.Second

// The bounds of the late-payment settings (build step 5 fixes, item 4).
// The lower bound of REFUND_RETRY_MIN: a refund's next try is pushed back
// before its provider call, so a shorter wait could claim it again while
// the first call is still running. The upper bounds keep every wait far
// below what a Postgres interval of milliseconds can hold, and sane.
const (
	minRefundRetry        = PaymentProviderTimeout + providerTimeoutMargin
	maxRefundRetryMin     = 24 * time.Hour
	maxRefundRetryMax     = 7 * 24 * time.Hour
	maxRefundAlertAfter   = 30 * 24 * time.Hour
	maxPaymentExpiryGrace = time.Hour
)

// checkPaymentExpiryGrace reports a PAYMENT_EXPIRY_GRACE over its bound
// (API and worker alike).
func checkPaymentExpiryGrace(errs *[]error, d time.Duration) {
	if d > maxPaymentExpiryGrace {
		*errs = append(*errs, fmt.Errorf("PAYMENT_EXPIRY_GRACE must be at most %s, got %s", maxPaymentExpiryGrace, d))
	}
}

// The bounds of HOLD_DURATION: under a minute, a fan can't finish paying;
// over an hour, a fan who walked away keeps seats from everyone else.
const (
	minHoldDuration = time.Minute
	maxHoldDuration = time.Hour
)

// defaultHoldRushDuration is HOLD_DURATION_RUSH's default, unless
// HOLD_DURATION is shorter.
const defaultHoldRushDuration = 5 * time.Minute

// maxHoldSpinPeriod bounds HOLD_SPIN_LIMIT's period: the count walks a
// fan's ended holds for the event over that long, and a day already covers
// any sale's rush.
const maxHoldSpinPeriod = 24 * time.Hour

// maxHoldSpinLimit bounds HOLD_SPIN_LIMIT's count: the query skips that
// many ended holds (an OFFSET in an int32), and a fan allowed more than a
// thousand unpaid holds per event isn't limited at all.
const maxHoldSpinLimit = 1000

// maxHoldRushPeriod bounds HOLD_RUSH_PERIOD: a day of rush after every
// window opens is already far more than a sale's first rush.
const maxHoldRushPeriod = 24 * time.Hour

// WriteTimeout is the HTTP server's limit for writing a response. main sets
// it on the server; it lives here so REQUEST_TIMEOUT can be checked against
// it and the two can't drift apart.
const WriteTimeout = 15 * time.Second

// CORSConfig controls which browser frontends on other origins may call the
// API. It has no effect on non-browser clients (curl, Postman, servers).
type CORSConfig struct {
	// AllowedOrigins are the frontends allowed, in the exact form browsers
	// send in the Origin header, e.g. "https://tickets.example.com".
	// Empty means none. (CORS_ALLOWED_ORIGINS)
	AllowedOrigins []string
	// MaxAge is how long a browser may reuse a preflight answer before
	// asking again. 0 means it asks every time. (CORS_MAX_AGE)
	MaxAge time.Duration
}

// maxDBConns is the largest DB_MAX_CONNS accepted: Postgres's own
// max_connections is 100 by default, so more is a typo.
const maxDBConns = 1000

// PoolOptions returns the API's database pool settings: the defaults with
// DB_MAX_CONNS connections at most (and no more idle ones kept than
// that). cmd/api opens its pool with these, so WEBHOOK_MAX_CONCURRENT's
// check and the pool use the same number.
func (c Config) PoolOptions() database.Options {
	o := database.DefaultOptions()
	o.MaxConns = int32(c.DBMaxConns) //nolint:gosec // 1 to 1000, checked in Load
	o.MinConns = min(o.MinConns, o.MaxConns)
	return o
}

// maxCORSMaxAge is the longest CORS_MAX_AGE accepted. Browsers cap it
// themselves (Chrome at 2 hours, Firefox at 24), so longer is pointless.
const maxCORSMaxAge = 24 * time.Hour

// RateLimitConfig holds the rate limit numbers. Each rule is written in env
// as "LIMIT/PERIOD", e.g. "600/1m".
type RateLimitConfig struct {
	Global            ratelimit.Rule // all clients together            (RATE_LIMIT_GLOBAL)
	GlobalConcurrency int            // max requests in progress at once (RATE_LIMIT_GLOBAL_CONCURRENCY)
	// WebhookConcurrency caps the payment webhook's events being applied,
	// at least 1 and below DB_MAX_CONNS, the API pool's connections
	// (follow-up 2 of build step 4, item 3: each event holds one for its transaction,
	// so a burst of events always leaves the fans one), a pool of its own: the webhook is out of
	// GlobalConcurrency, so a flood of fans can't stall the provider's
	// events, nor a burst of events the fans (review of build step 4, item
	// 4). Taken only around applying a signed event, never while reading a
	// body or checking its signature (follow-up, item 1). Over it: 429
	// webhook_busy with Retry-After, which the provider retries.
	// (WEBHOOK_MAX_CONCURRENT, default 3)
	WebhookConcurrency int
	Anonymous          ratelimit.Rule // per client IP, not logged in     (RATE_LIMIT_ANONYMOUS)
	User               ratelimit.Rule // per user, logged in             (RATE_LIMIT_USER)
	MaxKeys            int            // max buckets kept in memory      (RATE_LIMIT_MAX_KEYS)
	// RedisURL is the Redis that stores the buckets, shared by every API
	// instance; it must not evict keys (see docker-compose's redis-limits).
	// Optional: empty means in-memory limits only. (RATE_LIMIT_REDIS_URL)
	RedisURL string
	// Signup and Login limit those endpoints per client IP, on top of
	// Anonymous: every request counts, successful or not.
	Signup ratelimit.Rule // (RATE_LIMIT_SIGNUP)
	Login  ratelimit.Rule // (RATE_LIMIT_LOGIN)
	// PasswordChange limits each user's password change attempts (PATCH /me
	// with new_password) that ran argon2, right or wrong: each costs two
	// argon2 hashes, and a success resets the current-password lockout, so
	// without it a few accounts could keep every hashing slot busy (decided
	// 2026-11-28, after review; 20/1h since 2026-11-30).
	PasswordChange ratelimit.Rule // (RATE_LIMIT_PASSWORD_CHANGE)
	// Holds limits each user's POST /holds and PATCH /holds/{hold_id}
	// together, one bucket (Step 4 design 4.5, step 1). (RATE_LIMIT_HOLDS)
	Holds ratelimit.Rule
	// Payments limits each user's POST /payments (Step 5 design D13,
	// build step 7): each one may call the payment provider, and a repeat
	// counts too. (RATE_LIMIT_PAYMENTS)
	Payments ratelimit.Rule
	// Layouts limits each organizer's creating and replacing of layouts
	// (docs/api-design.md 6.5, decision 6): up to 100,000 seats each, the
	// heaviest write in the API. (RATE_LIMIT_LAYOUTS)
	Layouts ratelimit.Rule
	// KeySecret is the HMAC key for emails in rate limit keys (the login
	// lockout), so the limits Redis holds no addresses (decided 2026-11-22,
	// B5). Required with RedisURL; without it, nil, and main makes a random
	// one (in-memory keys never leave the process). Never logged.
	// (RATE_LIMIT_KEY_SECRET: at least 32 random bytes, in base64)
	KeySecret []byte
}

// AuthConfig holds fan login settings (docs/api-design.md 3.7).
type AuthConfig struct {
	// SessionIdle is how long a session lasts without activity; it must be
	// over an hour, since activity extends it at most once an hour (the
	// same rule as auth.NewSessions). (SESSION_IDLE_TIMEOUT)
	SessionIdle time.Duration
	// SessionAbsolute is how long a session lasts at most, active or not.
	// It must be at least SessionIdle. (SESSION_ABSOLUTE_TIMEOUT)
	SessionAbsolute time.Duration
	// PasswordHashConcurrency caps the password hashes running at once:
	// each holds 19 MiB. At most maxHashesPerCPU per CPU.
	// (PASSWORD_HASH_CONCURRENCY, default: the CPUs)
	PasswordHashConcurrency int
	// LockoutFailures wrong passwords for one email from one IP lock that
	// pair out for LockoutDuration, counted from the first failure.
	// (LOGIN_LOCKOUT_FAILURES, LOGIN_LOCKOUT_DURATION)
	LockoutFailures int
	LockoutDuration time.Duration
	// ChallengeFailures failed logins for one email, from any IPs, within
	// ChallengeWindow make its logins need a challenge (a CAPTCHA), counted
	// from the first; a successful login resets it (decided 2026-11-27).
	// (LOGIN_CHALLENGE_FAILURES, LOGIN_CHALLENGE_WINDOW)
	ChallengeFailures int
	ChallengeWindow   time.Duration
	// SessionTokenSecret signs session tokens, so a made-up cookie is
	// refused before any lookup (decided 2026-11-26). Required in
	// production; elsewhere it may be empty, and main makes a random one
	// (every restart then logs every fan out: fine for development).
	// Changing it logs every fan out. Never logged.
	// (SESSION_TOKEN_SECRET: at least 32 random bytes, in base64)
	SessionTokenSecret []byte
}

// maxHashesPerCPU bounds PASSWORD_HASH_CONCURRENCY at this many hashes per
// CPU (decided 2026-11-26, after review). Hashing is CPU-bound, so more
// hashes than CPUs only queue inside the process while each holds its
// 19 MiB; a few per CPU leaves room for waiting on I/O around them. Without
// a bound, a typo like 1000 would let a burst of logins take about 19 GB.
const maxHashesPerCPU = 4

// minKeySecretBytes is the shortest secret accepted (RATE_LIMIT_KEY_SECRET,
// SESSION_TOKEN_SECRET): 256 bits, as long as the HMAC-SHA256 key it
// becomes.
const minKeySecretBytes = 32

// WorkerConfig holds the settings the worker (cmd/worker) needs, and only
// those (decided 2026-11-26, after review): it never reads the API's
// secrets (SESSION_TOKEN_SECRET, RATE_LIMIT_KEY_SECRET), so they live in
// fewer places, and a worker can't fail to start over a setting it never
// uses. Its fields mean what Config's do.
type WorkerConfig struct {
	Env         string
	DatabaseURL string
	LogLevel    slog.Level
	RedisURL    string
	// Tracing is Config.Tracing: the same two settings.
	Tracing tracing.Config
	// SessionCleanupInterval is how often the worker deletes expired
	// sessions (SESSION_CLEANUP_INTERVAL, default 1h, decided 2026-11-30,
	// option 5B). Only the worker reads it; Load leaves it 0.
	SessionCleanupInterval time.Duration
	// The payment provider, for the refunds job (step 5, build step 5,
	// decision 5): PAYMENT_PROVIDER_URL and PAYMENT_PROVIDER_API_KEY,
	// checked as Load checks them (the API's secrets stay out: only the
	// provider's key comes in). With the default URL and no key, the
	// worker doesn't start the refunds job (a warning). Never logged.
	ProviderURL    string
	ProviderAPIKey string
	// PaymentExpiryGrace is PaymentsConfig.ExpiryGrace: the hold-expiry
	// job waits this long after a paying hold's session ended
	// (PAYMENT_EXPIRY_GRACE, default 2m).
	PaymentExpiryGrace time.Duration
	// RefundRetryMin and RefundRetryMax: the refunds job waits RefundRetryMin
	// after a refund's first try, doubling per try, at most RefundRetryMax
	// (REFUND_RETRY_MIN, default 1m; REFUND_RETRY_MAX, default 1h; the
	// first at most the second).
	RefundRetryMin time.Duration
	RefundRetryMax time.Duration
	// RefundAlertAfter: a refund still owed this long after it fell due,
	// or given up on, is logged at ERROR, hourly (REFUND_ALERT_AFTER,
	// default 24h).
	RefundAlertAfter time.Duration
	// MetricsPort is the worker's metrics server's port (step 3)
	// (WORKER_METRICS_PORT, default 9092; never the API's PORT or
	// METRICS_PORT; each worker instance on one machine needs its own).
	// Only the worker reads it; Load leaves it 0 (the API's is
	// Config.MetricsPort).
	MetricsPort int
	// MetricsAddr is the interface the metrics server listens on
	// (METRICS_ADDR, shared with the API: Config.MetricsAddr).
	MetricsAddr string
}

// The bounds of SESSION_CLEANUP_INTERVAL. Each run's deadline is one
// interval, so under a minute a large backlog could never finish; over a
// day, expired rows pile up for longer than any session's idle limit
// matters.
const (
	minSessionCleanupInterval = time.Minute
	maxSessionCleanupInterval = 24 * time.Hour
)

// LoadWorker reads the worker's configuration through getenv (as Load does):
// ENV, DATABASE_URL, REDIS_URL and LOG_LEVEL, PAYMENT_PROVIDER_URL and
// PAYMENT_PROVIDER_API_KEY, PAYMENT_EXPIRY_GRACE and METRICS_ADDR (the
// address its metrics server listens on, shared with the API), checked as
// Load checks them, and the worker's own SESSION_CLEANUP_INTERVAL,
// REFUND_* and WORKER_METRICS_PORT settings (the last compared with the
// API's PORT and METRICS_PORT, which it reads for that only). Every
// problem is reported together.
func LoadWorker(getenv func(string) string) (WorkerConfig, error) {
	src := source(getenv)
	var errs []error
	cfg := loadShared(src, &errs)
	cfg.SessionCleanupInterval = src.duration(&errs, "SESSION_CLEANUP_INTERVAL", "1h")
	// The worker's own key: the API and the worker share .env and run on
	// one machine in development, so it must differ from both of the API's
	// ports (read here only to compare; their own problems are the API's
	// to report). Each worker instance on one machine needs its own.
	cfg.MetricsPort = src.port(&errs, "WORKER_METRICS_PORT", "9092")
	for _, key := range []struct{ name, fallback string }{{"PORT", "8081"}, {"METRICS_PORT", "9091"}} {
		if p, err := strconv.Atoi(src.env(key.name, key.fallback)); err == nil && cfg.MetricsPort != 0 && p == cfg.MetricsPort {
			errs = append(errs, fmt.Errorf("WORKER_METRICS_PORT must differ from the API's %s (both %d)", key.name, p))
		}
	}
	if d := cfg.SessionCleanupInterval; d != 0 && (d < minSessionCleanupInterval || d > maxSessionCleanupInterval) {
		errs = append(errs, fmt.Errorf("SESSION_CLEANUP_INTERVAL must be between %s and %s, got %s",
			minSessionCleanupInterval, maxSessionCleanupInterval, d))
	}
	cfg.ProviderURL, cfg.ProviderAPIKey, _ = loadProvider(src, &errs, cfg.Env)
	cfg.PaymentExpiryGrace = src.duration(&errs, "PAYMENT_EXPIRY_GRACE", defaultPaymentExpiryGrace)
	cfg.RefundRetryMin = src.duration(&errs, "REFUND_RETRY_MIN", "1m")
	cfg.RefundRetryMax = src.duration(&errs, "REFUND_RETRY_MAX", "1h")
	checkPaymentExpiryGrace(&errs, cfg.PaymentExpiryGrace)
	// Separate checks, so every problem is reported together.
	if d := cfg.RefundRetryMin; d != 0 && (d < minRefundRetry || d > maxRefundRetryMin) {
		errs = append(errs, fmt.Errorf("REFUND_RETRY_MIN must be between %s (the provider's timeout plus %s) and %s, got %s",
			minRefundRetry, providerTimeoutMargin, maxRefundRetryMin, d))
	}
	if d := cfg.RefundRetryMax; d > maxRefundRetryMax {
		errs = append(errs, fmt.Errorf("REFUND_RETRY_MAX must be at most %s, got %s", maxRefundRetryMax, d))
	}
	if lo, hi := cfg.RefundRetryMin, cfg.RefundRetryMax; lo > 0 && hi > 0 && lo > hi {
		errs = append(errs, fmt.Errorf("REFUND_RETRY_MIN (%s) must not be longer than REFUND_RETRY_MAX (%s)", lo, hi))
	}
	cfg.RefundAlertAfter = src.duration(&errs, "REFUND_ALERT_AFTER", "24h")
	if d := cfg.RefundAlertAfter; d > maxRefundAlertAfter {
		errs = append(errs, fmt.Errorf("REFUND_ALERT_AFTER must be at most %s, got %s", maxRefundAlertAfter, d))
	}
	if len(errs) > 0 {
		return WorkerConfig{}, fmt.Errorf("invalid configuration:\n%w", errors.Join(errs...))
	}
	return cfg, nil
}

// loadShared reads the settings both the API and the worker use.
func loadShared(src source, errs *[]error) WorkerConfig {
	cfg := WorkerConfig{
		Env:         src.env("ENV", "development"),
		DatabaseURL: src("DATABASE_URL"),
		RedisURL:    src("REDIS_URL"),
	}

	// ENV: optional, but must be a known value.
	switch cfg.Env {
	case "development", "production", "test":
	default:
		*errs = append(*errs, fmt.Errorf("ENV must be development, production or test, got %q", cfg.Env))
	}

	if cfg.DatabaseURL == "" {
		*errs = append(*errs, errors.New("DATABASE_URL is required"))
	} else if _, err := pgx.ParseConfig(cfg.DatabaseURL); err != nil {
		*errs = append(*errs, fmt.Errorf("DATABASE_URL is invalid: %w", err))
	}

	// REDIS_URL: optional, but if set it must parse. The error says only that
	// it is invalid: the URL can hold a password, so it is never echoed.
	if cfg.RedisURL != "" {
		if _, err := redis.ParseURL(cfg.RedisURL); err != nil {
			*errs = append(*errs, errors.New("REDIS_URL is invalid: use the form redis://[:password@]host:port/db"))
		}
	}

	// LOG_LEVEL: optional. Defaults to debug in development, info elsewhere.
	level, err := parseLogLevel(src("LOG_LEVEL"), cfg.Env)
	if err != nil {
		*errs = append(*errs, err)
	}
	cfg.LogLevel = level

	// OTEL_EXPORTER_OTLP_ENDPOINT and TRACE_SAMPLE_RATIO (step 3c).
	tracingCfg, tracingErrs := tracing.ReadConfig(src, cfg.Env == "production")
	cfg.Tracing = tracingCfg
	*errs = append(*errs, tracingErrs...)

	// METRICS_ADDR (step 3d, S2 B): the metrics servers' interface, the
	// API's and the worker's (they share .env).
	cfg.MetricsAddr = src.env("METRICS_ADDR", DefaultMetricsAddr)
	if net.ParseIP(cfg.MetricsAddr) == nil {
		*errs = append(*errs, fmt.Errorf("METRICS_ADDR must be an IP address (127.0.0.1 for this machine only, 0.0.0.0 for every interface), got %q", cfg.MetricsAddr))
	}
	return cfg
}

// DefaultMetricsAddr is the metrics servers' interface unless METRICS_ADDR
// says otherwise: this machine only. A Prometheus in Docker Desktop still
// reaches it through host.docker.internal; on Linux, or from another
// machine or container, set 0.0.0.0 (step 3d, S2 B).
const DefaultMetricsAddr = "127.0.0.1"

// Load reads the API's configuration through getenv (os.Getenv in main;
// a map in tests, so each server a test starts has its own settings).
// Every problem is collected and reported together, so they can all be
// fixed in one go instead of one restart at a time.
func Load(getenv func(string) string) (Config, error) {
	src := source(getenv)
	var errs []error

	shared := loadShared(src, &errs)
	cfg := Config{
		Env:         shared.Env,
		MetricsAddr: shared.MetricsAddr,
		DatabaseURL: shared.DatabaseURL,
		RedisURL:    shared.RedisURL,
		LogLevel:    shared.LogLevel,
		Tracing:     shared.Tracing,
	}

	// PORT: optional, must be a valid port number. Defaults to 8081, not the
	// usual 8080, because 8080 is already taken on the development machine.
	cfg.Port = src.port(&errs, "PORT", "8081")
	// METRICS_PORT: the metrics server's (/metrics, step 3, M2 A), never
	// the public port. 9091, next to Prometheus's own 9090.
	cfg.MetricsPort = src.port(&errs, "METRICS_PORT", "9091")
	if cfg.Port != 0 && cfg.Port == cfg.MetricsPort {
		errs = append(errs, fmt.Errorf("METRICS_PORT must differ from PORT (both %d): /metrics is never served on the public port", cfg.Port))
	}

	// TRUSTED_PROXIES: optional, comma-separated IPs or CIDR ranges.
	proxies, err := parseProxies(src("TRUSTED_PROXIES"))
	if err != nil {
		errs = append(errs, err)
	}
	cfg.TrustedProxies = proxies

	// Rate limits: optional, with defaults meant for a single small server.
	// Tune them with load tests (Phase 2).
	cfg.RateLimit.Global = src.rule(&errs, "RATE_LIMIT_GLOBAL", "global", "1000/1s")
	cfg.RateLimit.Anonymous = src.rule(&errs, "RATE_LIMIT_ANONYMOUS", "client_anonymous", "600/1m")
	// Twice the anonymous limit: logged-in fans are known (agreed, 3.6).
	cfg.RateLimit.User = src.rule(&errs, "RATE_LIMIT_USER", "client_user", "1200/1m")
	cfg.RateLimit.GlobalConcurrency = src.positiveInt(&errs, "RATE_LIMIT_GLOBAL_CONCURRENCY", 500)
	cfg.DBMaxConns = src.positiveInt(&errs, "DB_MAX_CONNS", int(database.DefaultOptions().MaxConns))
	if cfg.DBMaxConns > maxDBConns {
		errs = append(errs, fmt.Errorf("DB_MAX_CONNS must be between 1 and %d, got %d", maxDBConns, cfg.DBMaxConns))
	}
	cfg.RateLimit.WebhookConcurrency = src.positiveInt(&errs, "WEBHOOK_MAX_CONCURRENT", 3)
	// Every event being applied holds one of the API pool's connections
	// (DB_MAX_CONNS, the pool cmd/api opens with PoolOptions).
	if n, poolSize := cfg.RateLimit.WebhookConcurrency, cfg.DBMaxConns; n >= poolSize {
		errs = append(errs, fmt.Errorf("WEBHOOK_MAX_CONCURRENT must be below DB_MAX_CONNS (%d), got %d", poolSize, n))
	}
	cfg.RateLimit.MaxKeys = src.positiveInt(&errs, "RATE_LIMIT_MAX_KEYS", 100_000)
	// RATE_LIMIT_REDIS_URL: optional, checked like REDIS_URL (never echoed).
	cfg.RateLimit.RedisURL = src("RATE_LIMIT_REDIS_URL")
	if cfg.RateLimit.RedisURL != "" {
		limits, err := redis.ParseURL(cfg.RateLimit.RedisURL)
		if err != nil {
			errs = append(errs, errors.New("RATE_LIMIT_REDIS_URL is invalid: use the form redis://[:password@]host:port/db"))
		} else if cache, err := redis.ParseURL(cfg.RedisURL); err == nil && cfg.RedisURL != "" && cache.Addr == limits.Addr {
			// The cache Redis evicts keys when full, which would silently
			// reset limits and lockouts. Eviction is set per server, so
			// another database number on the same server doesn't help.
			errs = append(errs, errors.New("RATE_LIMIT_REDIS_URL must be a different Redis server from REDIS_URL: the cache evicts keys, which would reset limits (use redis-limits)"))
		}
	}

	cfg.RateLimit.Signup = src.rule(&errs, "RATE_LIMIT_SIGNUP", "signup", "10/1h")
	cfg.RateLimit.Login = src.rule(&errs, "RATE_LIMIT_LOGIN", "login", "30/10m")
	cfg.RateLimit.PasswordChange = src.rule(&errs, "RATE_LIMIT_PASSWORD_CHANGE", "password_change", "20/1h")
	cfg.RateLimit.Holds = src.rule(&errs, "RATE_LIMIT_HOLDS", "holds", "20/1m")
	cfg.RateLimit.Payments = src.rule(&errs, "RATE_LIMIT_PAYMENTS", "payments", "10/1m")
	cfg.RateLimit.Layouts = src.rule(&errs, "RATE_LIMIT_LAYOUTS", "layouts", "10/1m")
	cfg.RateLimit.KeySecret = src.secret(&errs, "RATE_LIMIT_KEY_SECRET",
		cfg.RateLimit.RedisURL != "", "when RATE_LIMIT_REDIS_URL is set")

	// Fan auth.
	cfg.Auth.SessionIdle = src.duration(&errs, "SESSION_IDLE_TIMEOUT", "168h")
	cfg.Auth.SessionAbsolute = src.duration(&errs, "SESSION_ABSOLUTE_TIMEOUT", "720h")
	if cfg.Auth.SessionIdle > 0 && cfg.Auth.SessionIdle <= time.Hour {
		errs = append(errs, fmt.Errorf("SESSION_IDLE_TIMEOUT must be over 1h (sessions are extended at most once an hour), got %s", cfg.Auth.SessionIdle))
	}
	if cfg.Auth.SessionIdle > 0 && cfg.Auth.SessionAbsolute > 0 && cfg.Auth.SessionAbsolute < cfg.Auth.SessionIdle {
		errs = append(errs, fmt.Errorf("SESSION_ABSOLUTE_TIMEOUT (%s) must be at least SESSION_IDLE_TIMEOUT (%s)", cfg.Auth.SessionAbsolute, cfg.Auth.SessionIdle))
	}
	cfg.Auth.PasswordHashConcurrency = src.positiveInt(&errs, "PASSWORD_HASH_CONCURRENCY", runtime.NumCPU())
	if maxHashes := maxHashesPerCPU * runtime.NumCPU(); cfg.Auth.PasswordHashConcurrency > maxHashes {
		errs = append(errs, fmt.Errorf("PASSWORD_HASH_CONCURRENCY must be at most %d (%d per CPU; each hash holds 19 MiB), got %d",
			maxHashes, maxHashesPerCPU, cfg.Auth.PasswordHashConcurrency))
	}
	cfg.Auth.LockoutFailures = src.positiveInt(&errs, "LOGIN_LOCKOUT_FAILURES", 5)
	cfg.Auth.LockoutDuration = src.duration(&errs, "LOGIN_LOCKOUT_DURATION", "15m")
	if cfg.Auth.LockoutDuration > 0 && cfg.Auth.LockoutDuration < time.Second {
		// Redis counts the window in whole milliseconds, and PEXPIRE 0 would
		// delete the key: the lockout would silently be off.
		errs = append(errs, fmt.Errorf("LOGIN_LOCKOUT_DURATION must be at least 1s, got %s", cfg.Auth.LockoutDuration))
	}
	// 100 failures per email per 24h: NIST SP 800-63B allows up to 100.
	cfg.Auth.ChallengeFailures = src.positiveInt(&errs, "LOGIN_CHALLENGE_FAILURES", 100)
	cfg.Auth.ChallengeWindow = src.duration(&errs, "LOGIN_CHALLENGE_WINDOW", "24h")
	if cfg.Auth.ChallengeWindow > 0 && cfg.Auth.ChallengeWindow < time.Second {
		// The same reason as LOGIN_LOCKOUT_DURATION: Redis counts whole
		// milliseconds.
		errs = append(errs, fmt.Errorf("LOGIN_CHALLENGE_WINDOW must be at least 1s, got %s", cfg.Auth.ChallengeWindow))
	}
	cfg.Auth.SessionTokenSecret = src.secret(&errs, "SESSION_TOKEN_SECRET",
		cfg.Env == "production", "in production (ENV=production)")

	// CORS_ALLOWED_ORIGINS: optional, comma-separated. Empty means no
	// browser page on another origin may read the API's responses.
	origins, err := parseOrigins(src("CORS_ALLOWED_ORIGINS"))
	if err != nil {
		errs = append(errs, err)
	}
	cfg.CORS.AllowedOrigins = origins

	// CORS_MAX_AGE: optional, a duration like "10m".
	cfg.CORS.MaxAge = getCORSMaxAge(&errs, src.env("CORS_MAX_AGE", "10m"))

	// Holds.
	cfg.Holds.Duration = src.duration(&errs, "HOLD_DURATION", "10m")
	if d := cfg.Holds.Duration; d != 0 && (d < minHoldDuration || d > maxHoldDuration) {
		errs = append(errs, fmt.Errorf("HOLD_DURATION must be between %s and %s, got %s", minHoldDuration, maxHoldDuration, d))
	}
	// HOLD_DURATION_RUSH defaults to the shorter of 5m and HOLD_DURATION,
	// so a short HOLD_DURATION alone is still a valid setting. Only a valid
	// HOLD_DURATION counts (decided 2026-12-08): an invalid one is reported
	// once, as itself, not again through the rush default or the
	// comparison below.
	holdDurationValid := cfg.Holds.Duration >= minHoldDuration && cfg.Holds.Duration <= maxHoldDuration
	rushDefault := defaultHoldRushDuration
	if d := cfg.Holds.Duration; holdDurationValid && d < rushDefault {
		rushDefault = d
	}
	cfg.Holds.RushDuration = src.duration(&errs, "HOLD_DURATION_RUSH", rushDefault.String())
	if d := cfg.Holds.RushDuration; d != 0 && d < minHoldDuration {
		errs = append(errs, fmt.Errorf("HOLD_DURATION_RUSH must be at least %s, got %s", minHoldDuration, d))
	} else if d != 0 && holdDurationValid && d > cfg.Holds.Duration {
		errs = append(errs, fmt.Errorf("HOLD_DURATION_RUSH (%s) must not be longer than HOLD_DURATION (%s)", d, cfg.Holds.Duration))
	}
	cfg.Holds.RushRate = src.positiveInt(&errs, "HOLD_RUSH_RATE", 100)
	cfg.Holds.RushPeriod = src.duration(&errs, "HOLD_RUSH_PERIOD", "1h")
	if d := cfg.Holds.RushPeriod; d > maxHoldRushPeriod {
		errs = append(errs, fmt.Errorf("HOLD_RUSH_PERIOD must be at most %s, got %s", maxHoldRushPeriod, d))
	}
	cfg.Holds.SpinLimit = src.rule(&errs, "HOLD_SPIN_LIMIT", "hold_spin", "5/1h")
	// At least a second: Postgres counts the window in whole milliseconds,
	// and one that rounds down to 0 would count nothing (the limit off).
	if d := cfg.Holds.SpinLimit.Per; d > 0 && (d < time.Second || d > maxHoldSpinPeriod) {
		errs = append(errs, fmt.Errorf("HOLD_SPIN_LIMIT's period must be between 1s and %s, got %s", maxHoldSpinPeriod, d))
	}
	if n := cfg.Holds.SpinLimit.Limit; n > maxHoldSpinLimit {
		// Under 1 is already refused by the rule's own parsing.
		errs = append(errs, fmt.Errorf("HOLD_SPIN_LIMIT's count must be between 1 and %d, got %d", maxHoldSpinLimit, n))
	}

	// Payments.
	var providerURLSet bool
	cfg.Payments.ProviderURL, cfg.Payments.ProviderAPIKey, providerURLSet = loadProvider(src, &errs, cfg.Env)
	// The webhook's secret (build step 4), trimmed and decoded like
	// fakepay's FAKEPAY_SECRET, so the same value works on both sides.
	if raw := strings.TrimSpace(src("PAYMENT_WEBHOOK_SECRET")); raw != "" {
		secret, err := webhooksig.DecodeSecret(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("PAYMENT_WEBHOOK_SECRET %w (the same value as fakepay's FAKEPAY_SECRET)", err))
		}
		cfg.Payments.WebhookSecret = secret
	} else if cfg.Env == "production" {
		errs = append(errs, errors.New("PAYMENT_WEBHOOK_SECRET is required in production (ENV=production)"))
	} else if providerURLSet {
		// A provider chosen on purpose whose events would all be refused.
		errs = append(errs, errors.New("PAYMENT_WEBHOOK_SECRET is required when PAYMENT_PROVIDER_URL is set"))
	}
	cfg.Payments.ProviderTimeout = PaymentProviderTimeout
	cfg.Payments.HoldExtension = src.duration(&errs, "HOLD_PAYMENT_EXTENSION", "5m")
	// HOLD_MAX_LIFETIME defaults to 30m, or HOLD_DURATION when that is
	// longer (a valid one only), so a long HOLD_DURATION alone is still a
	// valid setting.
	lifetimeDefault := defaultHoldMaxLifetime
	if holdDurationValid && cfg.Holds.Duration > lifetimeDefault {
		lifetimeDefault = cfg.Holds.Duration
	}
	cfg.Payments.HoldMaxLifetime = src.duration(&errs, "HOLD_MAX_LIFETIME", lifetimeDefault.String())
	if d := cfg.Payments.HoldExtension; d != 0 && d < minHoldPaymentExtension {
		errs = append(errs, fmt.Errorf("HOLD_PAYMENT_EXTENSION must be at least %s, got %s", minHoldPaymentExtension, d))
	}
	// Separate checks, so every problem is reported together.
	if d := cfg.Payments.HoldMaxLifetime; d != 0 {
		if d > maxHoldMaxLifetime {
			errs = append(errs, fmt.Errorf("HOLD_MAX_LIFETIME must be at most %s, got %s", maxHoldMaxLifetime, d))
		}
		if holdDurationValid && d < cfg.Holds.Duration {
			errs = append(errs, fmt.Errorf("HOLD_MAX_LIFETIME (%s) must be at least HOLD_DURATION (%s)", d, cfg.Holds.Duration))
		}
		if cfg.Payments.HoldExtension > d {
			errs = append(errs, fmt.Errorf("HOLD_PAYMENT_EXTENSION (%s) must not be longer than HOLD_MAX_LIFETIME (%s)", cfg.Payments.HoldExtension, d))
		}
	}
	cfg.Payments.MaxAttemptsPerHold = src.positiveInt(&errs, "PAYMENT_MAX_ATTEMPTS_PER_HOLD", 3)
	if n := cfg.Payments.MaxAttemptsPerHold; n > maxPaymentAttempts {
		errs = append(errs, fmt.Errorf("PAYMENT_MAX_ATTEMPTS_PER_HOLD must be between 1 and %d, got %d", maxPaymentAttempts, n))
	}
	cfg.Payments.MaxRowsPerHold = src.positiveInt(&errs, "PAYMENT_MAX_ROWS_PER_HOLD", 10)
	cfg.Payments.ExpiryGrace = src.duration(&errs, "PAYMENT_EXPIRY_GRACE", defaultPaymentExpiryGrace)
	checkPaymentExpiryGrace(&errs, cfg.Payments.ExpiryGrace)
	if n := cfg.Payments.MaxRowsPerHold; n > maxPaymentRows {
		errs = append(errs, fmt.Errorf("PAYMENT_MAX_ROWS_PER_HOLD must be between 1 and %d, got %d", maxPaymentRows, n))
	} else if n >= 1 && n < cfg.Payments.MaxAttemptsPerHold {
		errs = append(errs, fmt.Errorf("PAYMENT_MAX_ROWS_PER_HOLD (%d) must be at least PAYMENT_MAX_ATTEMPTS_PER_HOLD (%d)", n, cfg.Payments.MaxAttemptsPerHold))
	}

	// REQUEST_TIMEOUT: optional, a duration like "10s".
	cfg.RequestTimeout = getRequestTimeout(&errs, src.env("REQUEST_TIMEOUT", "10s"))
	if min := PaymentProviderTimeout + providerTimeoutMargin; cfg.RequestTimeout > 0 && cfg.RequestTimeout <= min {
		errs = append(errs, fmt.Errorf("REQUEST_TIMEOUT must be longer than %s (the payment provider's %s timeout plus %s), got %s",
			min, PaymentProviderTimeout, providerTimeoutMargin, cfg.RequestTimeout))
	}

	if len(errs) > 0 {
		return Config{}, fmt.Errorf("invalid configuration:\n%w", errors.Join(errs...))
	}
	return cfg, nil
}

// loadProvider reads the payment provider's merchant API and its key
// (PAYMENT_PROVIDER_URL, PAYMENT_PROVIDER_API_KEY), checked the same way
// for the API and the worker (its refunds job, build step 5). urlSet says
// whether the URL was set, not defaulted.
func loadProvider(src source, errs *[]error, env string) (providerURL, apiKey string, urlSet bool) {
	providerURL = strings.TrimRight(src("PAYMENT_PROVIDER_URL"), "/")
	urlSet = providerURL != ""
	if !urlSet {
		if env == "production" {
			*errs = append(*errs, errors.New("PAYMENT_PROVIDER_URL is required in production (ENV=production)"))
		}
		providerURL = defaultProviderURL
	} else if u, err := url.Parse(providerURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		*errs = append(*errs, errors.New("PAYMENT_PROVIDER_URL must be an http or https URL"))
	} else if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		// The client appends paths to it: a query or fragment would
		// swallow them, and credentials belong in PAYMENT_PROVIDER_API_KEY.
		*errs = append(*errs, errors.New("PAYMENT_PROVIDER_URL must not contain a user, a query or a fragment"))
	} else if u.Scheme != "https" && env == "production" {
		// The API key travels in every call.
		*errs = append(*errs, errors.New("PAYMENT_PROVIDER_URL must be an https URL in production (ENV=production)"))
	}
	// Trimmed like fakepay's FAKEPAY_API_KEY (last review, item 3), so a
	// stray space or line ending around the same key still matches.
	apiKey = strings.TrimSpace(src("PAYMENT_PROVIDER_API_KEY"))
	switch {
	case apiKey != "" && !httpguts.ValidHeaderFieldValue(apiKey):
		// It travels in the Authorization header: a line break or another
		// control character inside it (trimmed around it) would fail every
		// call. The key itself is never in the message.
		*errs = append(*errs, errors.New("PAYMENT_PROVIDER_API_KEY contains characters not allowed in an HTTP header (a line break?)"))
	case apiKey != "":
	case env == "production":
		*errs = append(*errs, errors.New("PAYMENT_PROVIDER_API_KEY is required in production (ENV=production)"))
	case urlSet:
		// A provider chosen on purpose without its key would refuse every
		// payment: a mistake, in every environment.
		*errs = append(*errs, errors.New("PAYMENT_PROVIDER_API_KEY is required when PAYMENT_PROVIDER_URL is set"))
	}
	return providerURL, apiKey, urlSet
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

// parseOrigins reads a comma-separated list of origins, like
// "https://tickets.example.com, http://localhost:3000".
func parseOrigins(raw string) ([]string, error) {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		origin, ok := normalizeOrigin(part)
		if !ok {
			return nil, fmt.Errorf("CORS_ALLOWED_ORIGINS must be origins like https://example.com or http://localhost:3000, with no path and no *, got %q", part)
		}
		out = append(out, origin)
	}
	return out, nil
}

// normalizeOrigin checks that s is a plain origin (scheme, host and optional
// port, nothing else) and rewrites it in the exact form browsers send in the
// Origin header: lowercase, and without the default port (443 for https, 80
// for http). Origins are then compared as plain strings, so
// "https://Example.com:443" in the config still matches what browsers send.
//
// "*" is rejected: allowing every origin must never happen by a typo in env.
func normalizeOrigin(s string) (string, bool) {
	if strings.Contains(s, "*") {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}

	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port) // adds [ ] around IPv6 addresses
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]" // IPv6 without a port
	}
	return u.Scheme + "://" + host, true
}

// getCORSMaxAge parses CORS_MAX_AGE: whole seconds (the header can't carry
// less) between 0 and maxCORSMaxAge.
func getCORSMaxAge(errs *[]error, raw string) time.Duration {
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 || d > maxCORSMaxAge || d%time.Second != 0 {
		*errs = append(*errs, fmt.Errorf("CORS_MAX_AGE must be whole seconds from 0s up to 24h, like 10m or 90s, got %q", raw))
	}
	return d
}

// getRequestTimeout parses REQUEST_TIMEOUT: more than 0 and less than
// WriteTimeout. If it were longer, the server would stop writing before the
// request gave up, and the client would get a dropped connection instead of
// the timeout response.
func getRequestTimeout(errs *[]error, raw string) time.Duration {
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 || d >= WriteTimeout {
		*errs = append(*errs, fmt.Errorf("REQUEST_TIMEOUT must be more than 0 and less than %s (the server's write timeout), like 10s, got %q", WriteTimeout, raw))
	}
	return d
}

// duration reads a duration like "15m" or "168h" that must be more
// than 0, or uses fallback.
func (src source) duration(errs *[]error, key, fallback string) time.Duration {
	raw := src.env(key, fallback)
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		*errs = append(*errs, fmt.Errorf("%s must be a duration of more than 0, like 15m or 168h, got %q", key, raw))
		return 0
	}
	return d
}

// secret decodes the secret in the variable key (standard base64, at
// least minKeySecretBytes). It is required when required is true; when
// says when, for the error. Empty and not required gives nil. The value is
// never repeated in an error: it is a secret.
func (src source) secret(errs *[]error, key string, required bool, when string) []byte {
	raw := src(key)
	if raw == "" {
		if required {
			*errs = append(*errs, fmt.Errorf("%s is required %s: at least %d random bytes in base64 (see .env.example for a command that makes one)",
				key, when, minKeySecretBytes))
		}
		return nil
	}
	secret, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(secret) < minKeySecretBytes {
		*errs = append(*errs, fmt.Errorf("%s must be at least %d random bytes in standard base64 (see .env.example)", key, minKeySecretBytes))
		return nil
	}
	return secret
}

// rule reads a rate limit rule, or uses fallback if the variable is unset.
func (src source) rule(errs *[]error, key, name, fallback string) ratelimit.Rule {
	raw := src.env(key, fallback)
	r, err := ratelimit.ParseRule(name, raw)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s %w", key, err))
	}
	return r
}

// positiveInt reads a whole number of at least 1, or uses fallback.
func (src source) positiveInt(errs *[]error, key string, fallback int) int {
	raw := src.env(key, strconv.Itoa(fallback))
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		*errs = append(*errs, fmt.Errorf("%s must be a whole number of at least 1, got %q", key, raw))
	}
	return n
}

// source is where the settings come from: os.Getenv in main, a map in
// tests (Phase 2 step 2, E2: each server a test starts gets its own
// settings, and nothing reads or changes the process's environment).
type source func(string) string

// port reads a port number, 1 to 65535, fallback when unset; a bad value
// is reported and 0 returned.
func (src source) port(errs *[]error, key, fallback string) int {
	raw := src.env(key, fallback)
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		*errs = append(*errs, fmt.Errorf("%s must be a number between 1 and 65535, got %q", key, raw))
		return 0
	}
	return port
}

// env returns the variable key, or fallback when it is unset or empty.
func (src source) env(key, fallback string) string {
	if v := src(key); v != "" {
		return v
	}
	return fallback
}
