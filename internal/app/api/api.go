// Package api runs the Ticketsmaster HTTP API: settings, logger, database
// pool, rate limits, caches, services and routes, then the server until its
// context is cancelled. cmd/api runs it; the end-to-end tests start it in
// their own process (docs/api-design.md, "Phase 2 design", step 2).
package api

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/app"
	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
	"github.com/bigmohyy/ticketsmaster-clone/internal/orders"
	"github.com/bigmohyy/ticketsmaster-clone/internal/organizer"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/buildinfo"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/metrics"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/redisx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
	"github.com/bigmohyy/ticketsmaster-clone/internal/server"
)

// limitsIdleConns is how many connections to the rate limit Redis are kept
// open while idle (see redisx.NewClient).
const limitsIdleConns = 4

// shutdownTimeout is how long in-flight requests get to finish once Run's
// context is cancelled. Requests still running after that are cut off.
const shutdownTimeout = 10 * time.Second

// Run starts the API and serves until ctx is cancelled, then shuts down:
// requests in flight finish (up to shutdownTimeout), then the resources close
// in reverse order of opening. It returns nil after a clean stop; any error,
// including a setting's, before then.
func Run(ctx context.Context, env app.Env) error {
	if env.Listener != nil {
		defer func() { _ = env.Listener.Close() }() // closed already by Shutdown, unless setup failed
	}
	if env.MetricsListener != nil {
		defer func() { _ = env.MetricsListener.Close() }() // closed already by its server's stop, unless setup failed
	}
	if err := env.Check(); err != nil {
		return err
	}
	cfg, err := config.Load(env.Getenv)
	if err != nil {
		return err
	}

	// Every package logs through slog's default logger: main makes this one
	// the default (env.DefaultLogger); tests leave theirs. These fields go on
	// every line, so lines from different services, environments and deploys
	// can be told apart.
	logger := logging.New(cfg.Env, cfg.LogLevel, env.Stdout).With(
		"service", "api",
		"env", cfg.Env,
		"version", buildinfo.Version(),
	)
	env.UseLogger(logger)

	// Traces (step 3c): set up first, so its stop, deferred first, runs
	// last, once nothing records any more.
	tp, stopTracing, err := env.Tracing(ctx, logger, cfg.Tracing, "ticketsmaster-api", cfg.Env)
	if err != nil {
		return err
	}
	defer stopTracing()

	// Resources are closed by defer, in reverse order of opening. They close
	// only after the HTTP server has stopped, so no request is still using
	// them. Each new resource gets its defer right after it is opened.
	// DB_MAX_CONNS: the same number WEBHOOK_MAX_CONCURRENT was checked
	// against.
	poolOptions := cfg.PoolOptions()
	poolOptions.AppName = "ticketsmaster-api" // pg_stat_activity tells the programs apart (F3)
	poolOptions.Tracer = tracing.NewDBTracer(tp)
	pool, err := database.NewPool(ctx, cfg.DatabaseURL, poolOptions)
	if err != nil {
		return err
	}
	defer func() {
		pool.Close()
		logger.Info("database pool closed")
	}()

	// The API's metrics (step 3): its own registry, served on the metrics
	// port (below), never on the public router. The pool's statistics and
	// the breakers in front of both Redis are read at each scrape.
	registry := metrics.NewRegistry()
	metrics.RegisterPool(registry, pool)
	var breakers []metrics.Breaker

	// Rate limits. The in-memory limiter always exists: it is the only one
	// without RATE_LIMIT_REDIS_URL, and the fallback while that Redis is
	// down. Its cleanup goroutine removes refilled buckets every minute and
	// stops when ctx is cancelled.
	memoryLimiter := ratelimit.NewMemory(cfg.RateLimit.MaxKeys)
	go memoryLimiter.RunCleanup(ctx, time.Minute)
	var limiter ratelimit.Limiter = memoryLimiter
	// The global limit is per server, so it is always in this server's
	// memory, in a table of its own: in the shared table, a flood of client
	// keys could evict its bucket, which would hand it a full one. It holds
	// one bucket, so it needs no cleanup.
	globalLimiter := ratelimit.NewMemory(1)
	// rateLimitStore stays a nil interface without the limits Redis, for
	// /readyz (the same nil-interface rule as cachePinger below).
	var rateLimitStore server.Pinger
	// The login lockout follows the same pattern: always in memory, and in
	// the limits Redis (with memory as its fallback) when it is configured.
	memoryLockout := ratelimit.NewMemoryLockout(cfg.RateLimit.MaxKeys)
	go memoryLockout.RunCleanup(ctx, time.Minute)
	var lockout ratelimit.Lockout = memoryLockout
	// The per-email challenge ceiling has a memory table of its own (decided
	// 2026-11-27, after review): its 24-hour counts would otherwise push the
	// 15-minute lockouts out of a full table (see auth.NewService).
	memoryCeiling := ratelimit.NewMemoryCeiling(cfg.RateLimit.MaxKeys)
	go memoryCeiling.RunCleanup(ctx, time.Minute)
	var ceiling ratelimit.Lockout = memoryCeiling
	// The password-change counts and the current-password lockout get a
	// table each (decided 2026-11-29, after review), so a flood of logins
	// can't push them out; ceiling tables, so a count at its limit is never
	// evicted (see auth.PasswordChangeLimit).
	memoryChanges := ratelimit.NewMemoryCeiling(cfg.RateLimit.MaxKeys)
	go memoryChanges.RunCleanup(ctx, time.Minute)
	var passwordChanges ratelimit.Lockout = memoryChanges
	memoryChecks := ratelimit.NewMemoryCeiling(cfg.RateLimit.MaxKeys)
	go memoryChecks.RunCleanup(ctx, time.Minute)
	var passwordChecks ratelimit.Lockout = memoryChecks
	// The presale lockout (wrong presale codes per fan, event and presale
	// release) gets a
	// ceiling table of its own too, for the same reason (build step 7).
	memoryPresale := ratelimit.NewMemoryCeiling(cfg.RateLimit.MaxKeys)
	go memoryPresale.RunCleanup(ctx, time.Minute)
	var presaleCodes ratelimit.Lockout = memoryPresale
	// limitsClient stays nil without the limits Redis.
	var limitsClient *redis.Client

	// With RATE_LIMIT_REDIS_URL, buckets live in the limits Redis, shared by
	// every API instance and kept across restarts; Fallback answers from
	// memory whenever that Redis fails.
	if cfg.RateLimit.RedisURL != "" {
		// A few connections are kept open and ready: every request checks a
		// limit, so a burst right after startup shouldn't have to open them
		// all at once (measured: that can take longer than a call may wait).
		limitsClient, err = redisx.NewClient(cfg.RateLimit.RedisURL, limitsIdleConns)
		if err != nil {
			return err
		}
		limitsClient.AddHook(tracing.NewRedisHook(tp, "limits"))
		defer func() {
			_ = limitsClient.Close()
			logger.Info("rate limit redis connections closed")
		}()
		redisLimiter := ratelimit.NewRedis(limitsClient)
		fallback := ratelimit.NewFallback(redisLimiter, memoryLimiter)
		// Prepare loads the limit script. Not fatal: limits work in memory
		// until that Redis is back, and the fallback starts in that state,
		// so the first requests don't each wait for it to time out.
		if err := redisLimiter.Prepare(ctx); err != nil {
			logger.Warn("rate limit redis unreachable at startup; limits are in memory until it is back", "error", err)
			fallback.MarkUnavailable(ctx, err)
		}
		limiter = fallback
		rateLimitStore = redisLimiter

		redisLockout := ratelimit.NewRedisLockout(limitsClient)
		lockoutFallback := ratelimit.NewLockoutFallback(redisLockout, memoryLockout)
		// One fallback per memory table, each with its own breaker: when the
		// limits Redis goes down, a login can wait for one store timeout in
		// each of its two (2 × 200ms) before both answer from memory for
		// their cool-down. Accepted (decided 2026-11-27, after review;
		// docs/api-design.md "Rate limits"). A password change uses the
		// changes' and the checks' (the same 2 × 200ms).
		ceilingFallback := ratelimit.NewLockoutFallback(redisLockout, memoryCeiling)
		changesFallback := ratelimit.NewLockoutFallback(redisLockout, memoryChanges)
		checksFallback := ratelimit.NewLockoutFallback(redisLockout, memoryChecks)
		presaleFallback := ratelimit.NewLockoutFallback(redisLockout, memoryPresale)
		if err := redisLockout.Prepare(ctx); err != nil {
			lockoutFallback.MarkUnavailable(ctx, err)
			ceilingFallback.MarkUnavailable(ctx, err)
			changesFallback.MarkUnavailable(ctx, err)
			checksFallback.MarkUnavailable(ctx, err)
			presaleFallback.MarkUnavailable(ctx, err)
		}
		lockout, ceiling = lockoutFallback, ceilingFallback
		passwordChanges, passwordChecks = changesFallback, checksFallback
		presaleCodes = presaleFallback
		breakers = append(breakers,
			app.LimitBreaker("ratelimit_limiter", fallback),
			app.LimitBreaker("ratelimit_login_lockout", lockoutFallback),
			app.LimitBreaker("ratelimit_login_ceiling", ceilingFallback),
			app.LimitBreaker("ratelimit_password_changes", changesFallback),
			app.LimitBreaker("ratelimit_password_checks", checksFallback),
			app.LimitBreaker("ratelimit_presale_codes", presaleFallback),
		)
	}

	// The HMAC key for emails in lockout keys. config requires it with the
	// limits Redis. Without that Redis, every lockout key stays in this
	// process's memory, so a random key made now is enough: nothing has to
	// match across restarts or servers (decided 2026-11-22).
	lockoutKeySecret := cfg.RateLimit.KeySecret
	if lockoutKeySecret == nil {
		lockoutKeySecret = make([]byte, 32)
		_, _ = rand.Read(lockoutKeySecret) // never fails (Go 1.24+)
	}

	// The key that signs session tokens. config requires it in production.
	// Elsewhere a random one is fine: every restart then logs every fan
	// out, which development doesn't mind.
	sessionTokenSecret := cfg.Auth.SessionTokenSecret
	if sessionTokenSecret == nil {
		sessionTokenSecret = make([]byte, 32)
		_, _ = rand.Read(sessionTokenSecret) // never fails (Go 1.24+)
	}

	// The seat map is read through Redis when it is configured, and straight
	// from Postgres when it isn't. (The event page is kept in memory for a
	// second instead: see catalog.EventMicroCache.)
	catalogRepo := catalog.NewRepository(pool)
	var seatMap catalog.Store = catalogRepo

	// cachePinger stays a nil interface when there is no Redis. Assigning a
	// nil *cache.Redis to it would make it non-nil (an interface holding a
	// nil pointer), and /readyz would call Ping on nil and panic.
	var cachePinger server.Pinger
	// sessionCache follows the same rule: a nil interface without Redis,
	// never a nil *cache.Redis (see auth.NewSessions).
	var sessionCache auth.SessionCache
	// rushCache too: without Redis, rush's time rule decides alone. And
	// seatCache: without Redis, there are no seat statuses to clear.
	var rushCache checkout.RushCache
	var seatCache checkout.SeatCache
	var layoutCache organizer.LayoutCache         // nil without Redis
	var eventSalesCache organizer.EventSalesCache // nil without Redis
	var sectionTicketsCache organizer.SectionTicketsCache
	if cfg.RedisURL != "" {
		redisCache, err := cache.NewRedis(cfg.RedisURL)
		if err != nil {
			return err
		}
		redisCache.AddHook(tracing.NewRedisHook(tp, "cache"))
		defer func() {
			_ = redisCache.Close()
			logger.Info("redis connections closed")
		}()
		// Not fatal: the API works without the cache, only more slowly. Ping
		// gives up after 200ms by itself (cache.opTimeout).
		if err := redisCache.Ping(ctx); err != nil {
			logger.Warn("redis unreachable at startup; serving from the database until it is back", "error", err)
		}

		if limitsClient != nil {
			if err := checkRedisServersDiffer(ctx, redisCache, limitsClient); err != nil {
				return err
			}
		}

		breakers = append(breakers, app.CacheBreaker(redisCache))
		seatMap = catalog.NewCachedStore(catalogRepo, redisCache)
		cachePinger = redisCache
		sessionCache = redisCache
		rushCache = redisCache
		// One forgetter for every change to seat statuses: holds and the
		// organizer's releases alike.
		sectionTickets := catalog.NewSectionTicketsForgetter(redisCache)
		seatCache = sectionTickets
		sectionTicketsCache = sectionTickets
		layoutCache = catalog.NewLayoutForgetter(redisCache)
		eventSalesCache = catalog.NewEventSalesForgetter(redisCache)
	}

	// Holds: their length (rush or not) is also on the event page, below.
	// Every change clears the touched sections' cached seat statuses. Wrong
	// presale codes are locked with the login lockout's numbers (decided
	// 2026-12-03, 7A).
	holds, err := checkout.NewService(checkout.NewRepository(pool), rushCache, seatCache, presaleCodes, checkout.HoldPolicy{
		Duration: cfg.Holds.Duration, RushDuration: cfg.Holds.RushDuration,
		RushRate: cfg.Holds.RushRate, RushPeriod: cfg.Holds.RushPeriod,
		SpinLimit:       cfg.Holds.SpinLimit,
		PresaleFailures: cfg.Auth.LockoutFailures, PresaleWindow: cfg.Auth.LockoutDuration,
		PaymentExpiryGrace: cfg.Payments.ExpiryGrace,
	})
	if err != nil {
		return err
	}

	// Payments (step 5): the provider is fakepay's merchant API, its row in
	// payment_providers "fakepay". Without an API key (allowed only with
	// the default URL, outside production) fakepay refuses every session:
	// said once, here.
	if cfg.Payments.ProviderAPIKey == "" {
		logger.Warn("PAYMENT_PROVIDER_API_KEY is empty: the payment provider will refuse every checkout session; set it to fakepay's FAKEPAY_API_KEY")
	}
	if len(cfg.Payments.WebhookSecret) == 0 {
		logger.Warn("PAYMENT_WEBHOOK_SECRET is empty: the payment webhook will refuse every event, so no payment completes; set it to fakepay's FAKEPAY_SECRET")
	}
	// POST /payments expires a hold it finds past its expiry, and the
	// webhook sells or frees a hold's tickets, so both clear the seat
	// cache like the holds do.
	payments, err := checkout.NewPayments(checkout.NewRepository(pool),
		checkout.NewHTTPProvider("fakepay", cfg.Payments.ProviderURL, cfg.Payments.ProviderAPIKey, cfg.Payments.ProviderTimeout).
			WithTransport(tracing.Transport(tp, "fakepay", nil)),
		seatCache,
		checkout.PaymentPolicy{
			HoldExtension: cfg.Payments.HoldExtension, HoldMaxLifetime: cfg.Payments.HoldMaxLifetime,
			MaxAttemptsPerHold: cfg.Payments.MaxAttemptsPerHold, MaxRowsPerHold: cfg.Payments.MaxRowsPerHold,
			ExpiryGrace: cfg.Payments.ExpiryGrace,
		})
	if err != nil {
		return err
	}
	payments.WithRecorder(newCheckoutMetrics(registry))

	// The event page's data, kept in this server's memory for a second
	// (decided 2026-11-27, after review): its five queries run about once a
	// second per event, however many fans load the page. The hold terms
	// (rush, and so the hold length) are added in the same load (decided
	// 2026-12-05). Expired entries are swept every minute.
	eventCache := catalog.NewEventMicroCache(catalog.WithHoldTerms(catalogRepo, holds), catalog.EventMicroCacheTTL, time.Now)
	go eventCache.RunCleanup(ctx, time.Minute)

	// Fan auth: sessions in Postgres with the cache Redis in front, password
	// hashing capped at PASSWORD_HASH_CONCURRENCY, and the login lockout.
	authRepo := auth.NewRepository(pool)
	sessions, err := auth.NewSessions(authRepo, sessionCache,
		// Each user's Postgres session reads are capped at the per-user
		// limit, in the per-client limiter, in buckets of their own (decided
		// 2026-11-26; see SessionReadLimit).
		auth.SessionReadLimit{Limiter: limiter, Rule: cfg.RateLimit.User},
		auth.SessionLifetime{Idle: cfg.Auth.SessionIdle, Absolute: cfg.Auth.SessionAbsolute}, sessionTokenSecret, time.Now)
	if err != nil {
		return err
	}
	// Makes one hash right away (the dummy for logins with unknown emails).
	hasher := auth.NewPasswordHasher(cfg.Auth.PasswordHashConcurrency)
	challenges, err := loginChallenges(cfg.Env)
	if err != nil {
		return err
	}
	authService, err := auth.NewService(authRepo, sessions, hasher, lockout, ceiling,
		auth.LockoutPolicy{
			Failures: cfg.Auth.LockoutFailures, Duration: cfg.Auth.LockoutDuration,
			ChallengeFailures: cfg.Auth.ChallengeFailures, ChallengeWindow: cfg.Auth.ChallengeWindow,
		}, lockoutKeySecret, challenges,
		// Each user's password changes, counted like a lockout so that tries
		// that hashed nothing are refunded (decided 2026-11-29, after
		// review): each costs two argon2 hashes.
		auth.PasswordChangeLimit{Changes: passwordChanges, Checks: passwordChecks, Rule: cfg.RateLimit.PasswordChange})
	if err != nil {
		return err
	}
	// Organizer sessions (step 6, D2 A): the same rules, lifetimes, secret,
	// cache and per-user read cap as the fan sessions, in their own table,
	// cookie and cache keys, with tokens of their own context.
	orgSessions, err := auth.NewOrgSessions(authRepo, sessionCache,
		auth.SessionReadLimit{Limiter: limiter, Rule: cfg.RateLimit.User},
		auth.SessionLifetime{Idle: cfg.Auth.SessionIdle, Absolute: cfg.Auth.SessionAbsolute}, sessionTokenSecret, time.Now)
	if err != nil {
		return err
	}
	if err := authService.EnableOrganizerLogin(orgSessions); err != nil {
		return err
	}

	metrics.RegisterBreakers(registry, breakers...)

	srv := &http.Server{
		Handler: server.New(server.Deps{
			Metrics:        metrics.NewHTTP(registry),
			Tracing:        tp,
			DB:             pool,
			Cache:          cachePinger,
			RateLimitStore: rateLimitStore,
			Limiter:        limiter,
			GlobalLimiter:  globalLimiter,
			TrustedProxies: cfg.TrustedProxies,
			RateLimit:      cfg.RateLimit,
			// Only production is served over HTTPS (see SecurityHeaders).
			HSTS:           cfg.Env == "production",
			CORS:           cfg.CORS,
			RequestTimeout: cfg.RequestTimeout,
			// Each feature is built from the inside out:
			// repository (database) → service (rules) → handler (HTTP).
			Catalog: catalog.NewHandler(catalog.NewService(catalog.Sources{
				Events:   eventCache,
				Layouts:  seatMap,
				Sections: seatMap,
				Sales:    seatMap,
				Tickets:  seatMap,
				// Counting and paging run in SQL and are not cached.
				Availability: catalogRepo,
			}, time.Now)),
			Auth:     auth.NewHandler(authService),
			Holds:    checkout.NewHandler(holds),
			Payments: checkout.NewPaymentsHandler(payments),
			Webhooks: checkout.NewWebhookHandler(payments, cfg.Payments.WebhookSecret, cfg.RateLimit.WebhookConcurrency),
			Orders:   orders.NewHandler(orders.NewService(orders.NewRepository(pool))),
			Sessions: auth.NewMiddleware(sessions),
			// The organizer side (step 6).
			OrgSessions: auth.NewOrgMiddleware(orgSessions),
			Members:     organizer.NewMembersHandler(organizer.NewMembers(organizer.NewRepository(pool), orgSessions)),
			Venues:      organizer.NewVenuesHandler(organizer.NewVenues(organizer.NewRepository(pool))),
			// Organizers read their own layouts straight from Postgres
			// (catalogRepo, never the cache); changes clear the cache.
			Layouts: organizer.NewLayoutsHandler(organizer.NewLayouts(organizer.NewRepository(pool), catalogRepo, layoutCache)),
			Events: organizer.NewEventsHandler(organizer.NewEvents(organizer.NewRepository(pool), eventSalesCache, time.Now).
				WithPublishing(layoutCache, sectionTicketsCache, cfg.Payments.ExpiryGrace)),
			Lookups:  organizer.NewLookupsHandler(organizer.NewLookups(organizer.NewRepository(pool))),
			Releases: organizer.NewReleasesHandler(organizer.NewReleases(organizer.NewRepository(pool), eventSalesCache, sectionTicketsCache)),
		}),

		// Go's server has no timeouts by default. Without them, slow or
		// malicious clients can hold connections open indefinitely.
		ReadHeaderTimeout: 5 * time.Second,     // sending the request headers
		ReadTimeout:       10 * time.Second,    // reading the whole request
		WriteTimeout:      config.WriteTimeout, // writing the response (15s); REQUEST_TIMEOUT stays below it
		IdleTimeout:       60 * time.Second,    // keeping an unused connection open

		// The server's own internal errors go through our logger too.
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	// The port last, once nothing above can fail any more: a taken port
	// fails here (a test passes its own socket, env.Listener).
	ln, err := env.Listen(strconv.Itoa(cfg.Port))
	if err != nil {
		return err
	}
	metricsLn, err := env.ListenMetrics(cfg.MetricsAddr, strconv.Itoa(cfg.MetricsPort))
	if err != nil {
		_ = ln.Close()
		return err
	}
	// Stopped once the server has (deferred after Serve returns, before the
	// pool closes), so a scrape during the shutdown still answers.
	stopMetrics := app.StartMetrics(logger, metricsLn, metrics.Handler(registry))
	defer stopMetrics()
	logger.Info("server starting",
		"addr", ln.Addr().String(),
		"log_level", cfg.LogLevel.String(),
		// With none, the client IP is always the connection's address.
		"trusted_proxies", len(cfg.TrustedProxies),
		"rate_limit_global", cfg.RateLimit.Global.String(),
		"rate_limit_concurrency", cfg.RateLimit.GlobalConcurrency,
		"webhook_max_concurrent", cfg.RateLimit.WebhookConcurrency,
		"rate_limit_anonymous", cfg.RateLimit.Anonymous.String(),
		"rate_limit_user", cfg.RateLimit.User.String(),
		"rate_limit_signup", cfg.RateLimit.Signup.String(),
		"rate_limit_login", cfg.RateLimit.Login.String(),
		"login_lockout", fmt.Sprintf("%d/%s", cfg.Auth.LockoutFailures, cfg.Auth.LockoutDuration),
		"session_idle", cfg.Auth.SessionIdle.String(),
		"session_absolute", cfg.Auth.SessionAbsolute.String(),
		"password_hash_concurrency", cfg.Auth.PasswordHashConcurrency,
		// Only whether it was configured: it is a secret.
		"lockout_key_secret_configured", cfg.RateLimit.KeySecret != nil,
		"session_token_secret_configured", cfg.Auth.SessionTokenSecret != nil,
		// Empty: no browser frontend on another origin can call the API.
		"cors_allowed_origins", cfg.CORS.AllowedOrigins,
		"cors_max_age", cfg.CORS.MaxAge.String(),
		"request_timeout", cfg.RequestTimeout.String(),
		// Only whether they are on: the URLs can contain a password.
		"redis_cache", cfg.RedisURL != "",
		"redis_rate_limits", cfg.RateLimit.RedisURL != "",
	)
	// Serve returns once the server has stopped; returning runs the deferred
	// cleanup, so the database pool closes after the last request.
	return app.Serve(ctx, logger, srv, ln, shutdownTimeout, env.ReportReady)
}

// loginChallenges returns the verifier for the challenge an email over the
// login ceiling must pass. Outside production, the dev verifier (it accepts
// auth.DevChallengeToken). In production it is an error (decided
// 2026-11-27, after review): there is no provider yet (Cloudflare
// Turnstile, decided the same day), and without one a challenge can never
// pass, so anyone could lock a fan out for a day by failing 100 logins for
// their email. Refusing to start makes "the provider comes before the
// first deploy" a rule the code enforces, not a note.
func loginChallenges(env string) (auth.ChallengeVerifier, error) {
	if env != "production" {
		return auth.DevChallenges{}, nil
	}
	return nil, errors.New("no login challenge provider for production (Cloudflare Turnstile, not built yet): " +
		"without one, any fan's logins could be refused for a day; the API doesn't start")
}

// checkRedisServersDiffer refuses to start when the cache Redis and the
// rate limit Redis turn out to be one server (the same run_id, see
// redisx.RunID): the cache evicts keys when full, which would silently reset
// limits and lockouts. config already refuses equal addresses; this catches
// two addresses for one server (localhost and 127.0.0.1, an alias), decided
// 2026-11-26, after review. If either server doesn't answer now, it can't
// tell: it logs that and lets the API start (both Redis are optional), and
// the check runs again at the next start.
func checkRedisServersDiffer(ctx context.Context, cacheRedis *cache.Redis, limits *redis.Client) error {
	checkCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cacheID, cacheErr := cacheRedis.RunID(checkCtx)
	limitsID, limitsErr := redisx.RunID(checkCtx, limits)
	switch {
	case cacheErr != nil || limitsErr != nil:
		// Only the errors there are: a nil one would log as <nil> (found in
		// review, 2026-11-27).
		var attrs []any
		if cacheErr != nil {
			attrs = append(attrs, "cache_error", cacheErr)
		}
		if limitsErr != nil {
			attrs = append(attrs, "limits_error", limitsErr)
		}
		slog.WarnContext(ctx, "couldn't check that the cache Redis and the rate limit Redis are different servers", attrs...)
	case cacheID == limitsID:
		return errors.New("REDIS_URL and RATE_LIMIT_REDIS_URL lead to the same Redis server (the same run_id): " +
			"the cache evicts keys, which would reset limits; use redis-limits")
	}
	return nil
}
