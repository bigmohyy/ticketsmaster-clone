// Package redisx creates Redis clients with the settings every Redis user in
// this project needs: fail fast, never retry, and log through slog.
//
// There are two Redis servers, with different jobs: the cache (package
// cache), whose data can always be rebuilt from Postgres, and the rate limit
// store (package ratelimit), whose counters exist nowhere else. Both are
// optional, so both must fail fast when their server is down; this package
// gives them the same client setup instead of two copies of it.
package redisx

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Client timeouts. Each caller also sets its own deadline per call (the
// context), which is the real limit: these are only the backstop.
const (
	// dialTimeout bounds opening one connection. A local or same-datacenter
	// Redis connects in well under a millisecond.
	dialTimeout = 200 * time.Millisecond
	// ioTimeout bounds one network read or write. It is the longest any
	// caller allows for a whole call (the cache's bulk writes, 2s), so that
	// the caller's own deadline is what decides.
	ioTimeout = 2 * time.Second
)

// NewClient returns a client for the Redis server at url, e.g.
// "redis://localhost:6379/0". A Redis outage at startup never stops the
// program: with minIdleConns 0, no connection is opened until first use;
// with minIdleConns > 0, go-redis opens that many in the background right
// away and keeps them ready (failures there are only logged), so a burst of
// requests doesn't have to open them all at the same moment.
//
// Callers should give every call a context with a deadline: with
// ContextTimeoutEnabled, go-redis applies it to dialing, writing and reading
// together, so the deadline bounds the whole call.
//
// The options are for tests (WithDialTimeout); the programs pass none.
func NewClient(url string, minIdleConns int, opts ...Option) (*redis.Client, error) {
	o, err := redis.ParseURL(url)
	if err != nil {
		// The URL can hold a password, so it is not part of the error.
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	// Without ContextTimeoutEnabled, go-redis ignores the context's deadline
	// for network reads and writes, and only Read/WriteTimeout count.
	o.ContextTimeoutEnabled = true
	o.DialTimeout = dialTimeout
	o.ReadTimeout = ioTimeout
	o.WriteTimeout = ioTimeout
	o.PoolTimeout = dialTimeout
	// go-redis retries in two places, and either would multiply the wait
	// when Redis is down:
	//   - MaxRetries: resending a failed command. -1 means none (0 would mean
	//     the default, 3).
	//   - DialerRetries: opening a connection. 1 means one attempt; 0 or
	//     less would mean the default, 5 attempts with 100ms pauses, which
	//     made a request wait seconds for an unreachable Redis.
	o.MaxRetries = -1
	o.DialerRetries = 1
	o.MinIdleConns = minIdleConns
	for _, opt := range opts {
		opt(o)
	}
	routeLogsToSlog()
	return redis.NewClient(o), nil
}

// Option changes one of NewClient's settings.
type Option func(*redis.Options)

// WithDialTimeout lets opening a connection, and waiting for one from the
// pool, take up to d instead of 200 ms. It is for tests that check what
// a real Redis does, not how fast, while the whole suite loads the machine
// (decided 2026-12-29, the flaky tests' round); the programs never use it.
func WithDialTimeout(d time.Duration) Option {
	return func(o *redis.Options) {
		o.DialTimeout, o.PoolTimeout = d, d
		o.ReadTimeout, o.WriteTimeout = max(ioTimeout, d), max(ioTimeout, d)
	}
}

// RunID returns the run_id of the Redis server c talks to: a random ID the
// server picks at each start (INFO server). Two clients with the same
// run_id talk to the same server, whatever their addresses say
// (localhost:6380 and 127.0.0.1:6380, or a DNS alias). main uses it to
// refuse a cache Redis and a rate limit Redis that are one server.
func RunID(ctx context.Context, c *redis.Client) (string, error) {
	info, err := c.Info(ctx, "server").Result()
	if err != nil {
		return "", fmt.Errorf("redis info: %w", err)
	}
	for _, line := range strings.Split(info, "\n") {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "run_id:"); ok && id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("redis info: no run_id")
}

// slogAdapter sends go-redis's own log lines to slog, so they get our
// format (JSON in production) instead of being printed to stderr in
// go-redis's own format. They rarely carry a request ID: go-redis opens
// connections with its own context, not the request's.
type slogAdapter struct{}

func (slogAdapter) Printf(ctx context.Context, format string, v ...any) {
	msg := fmt.Sprintf(format, v...)
	slog.Log(ctx, logLevel(msg), msg, "component", "go-redis")
}

// dialFailurePrefix starts the line go-redis logs each time it can't open
// a connection.
const dialFailurePrefix = "redis: connection pool: failed to dial"

// logLevel is Debug for dial failures and Warn for everything else.
//
// During an outage go-redis fails to dial again and again (every request
// that tries, and for the limits client the idle connections it keeps
// trying to reopen), one line each time. Our own code already reports the
// outage, once: ratelimit.Fallback warns at its first failure and says when
// Redis is back, and the cache warns on each failed read. So these lines
// add nothing but noise; they stay visible with LOG_LEVEL=debug.
func logLevel(msg string) slog.Level {
	if strings.HasPrefix(msg, dialFailurePrefix) {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}

var routeLogsOnce sync.Once

// routeLogsToSlog installs slogAdapter. go-redis has one logger for the
// whole program, so it is set once, however many clients are created.
func routeLogsToSlog() {
	routeLogsOnce.Do(func() { redis.SetLogger(slogAdapter{}) })
}
