package redisx

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// Both the cache and the rate limiter depend on these settings: without
// them, a Redis outage makes requests wait seconds (retries) or ignore
// their deadlines.
func TestNewClientAppliesTheFailFastSettings(t *testing.T) {
	client, err := NewClient("redis://localhost:6379/2", 3)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	opts := client.Options()
	tests := []struct {
		name      string
		got, want any
	}{
		{"address from the URL", opts.Addr, "localhost:6379"},
		{"database from the URL", opts.DB, 2},
		{"the call's deadline counts", opts.ContextTimeoutEnabled, true},
		// We set -1 ("no retries"); go-redis stores it as 0 once the client
		// is built. An unset 0 would have become its default, 3 retries.
		{"no command retries", opts.MaxRetries, 0},
		{"one connection attempt", opts.DialerRetries, 1},
		{"dial timeout", opts.DialTimeout, dialTimeout},
		{"pool timeout", opts.PoolTimeout, dialTimeout},
		{"read backstop", opts.ReadTimeout, ioTimeout},
		{"write backstop", opts.WriteTimeout, ioTimeout},
		{"idle connections as asked", opts.MinIdleConns, 3},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, tt.got, tt.want)
		}
	}
}

// The cache keeps no idle connections, so it opens none until first use.
func TestNewClientWithoutIdleConnections(t *testing.T) {
	client, err := NewClient("redis://localhost:1/0", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()
	if n := client.Options().MinIdleConns; n != 0 {
		t.Errorf("MinIdleConns = %d, want 0", n)
	}
}

// A Redis URL can contain a password, so a bad one must never be repeated
// in the error (errors end up in logs).
func TestNewClientRejectsABadURLWithoutEchoingIt(t *testing.T) {
	const secret = "s3cret-password"
	_, err := NewClient("http://:"+secret+"@localhost:6379", 0)
	if err == nil {
		t.Fatal("NewClient accepted an http:// URL")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("the error contains the password: %v", err)
	}
}

// go-redis's repeated dial failures during an outage are Debug (our own
// code reports the outage once); anything else it says is a warning.
func TestGoRedisDialFailuresAreDebugOnly(t *testing.T) {
	tests := map[string]slog.Level{
		// The exact line go-redis v9.23 logs (internal/pool/pool.go).
		"redis: connection pool: failed to dial after 1 attempts: dial tcp [::1]:6380: connectex: refused": slog.LevelDebug,
		"redis: failed to close connection: use of closed network connection":                                 slog.LevelWarn,
		"redis: re-authentication failed: WRONGPASS":                                                          slog.LevelWarn,
	}
	for msg, want := range tests {
		if got := logLevel(msg); got != want {
			t.Errorf("logLevel(%q) = %s, want %s", msg, got, want)
		}
	}
}

// The timeouts must stay in this order: a call's own deadline (200ms for
// the cache and the limiter) is the real limit only if the backstops are
// longer.
func TestTimeoutsAreOrdered(t *testing.T) {
	if dialTimeout > 500*time.Millisecond {
		t.Errorf("dialTimeout %s: an unreachable Redis would hold requests too long", dialTimeout)
	}
	if ioTimeout < 2*time.Second {
		t.Errorf("ioTimeout %s is shorter than the cache's bulk deadline (2s)", ioTimeout)
	}
}

// RunID names the server, not the address: the cache Redis reached as
// localhost and as 127.0.0.1 gives one run_id, and the rate limit Redis
// another (needs REDIS_URL and RATE_LIMIT_REDIS_URL, else skipped).
func TestRunIDNamesTheServer(t *testing.T) {
	cacheURL, limitsURL := os.Getenv("REDIS_URL"), os.Getenv("RATE_LIMIT_REDIS_URL")
	if cacheURL == "" || limitsURL == "" {
		t.Skip("REDIS_URL or RATE_LIMIT_REDIS_URL not set; skipping test that needs both Redis servers")
	}
	u, err := url.Parse(cacheURL)
	if err != nil {
		t.Fatal(err)
	}
	other := *u
	switch u.Hostname() {
	case "localhost":
		other.Host = "127.0.0.1:" + u.Port()
	case "127.0.0.1":
		other.Host = "localhost:" + u.Port()
	default:
		t.Skipf("REDIS_URL host %q has no second name to try", u.Hostname())
	}

	runID := func(raw string) string {
		t.Helper()
		c, err := NewClient(raw, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		id, err := RunID(ctx, c)
		if err != nil {
			t.Fatalf("RunID: %v", err)
		}
		return id
	}
	a, b, limits := runID(cacheURL), runID(other.String()), runID(limitsURL)
	if len(a) != 40 || a != b {
		t.Errorf("one server under two names: run_ids %q and %q, want the same 40 characters", a, b)
	}
	if limits == a {
		t.Error("the rate limit Redis has the cache's run_id, want a different server")
	}
}
