package api

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/redisx"
)

// Production refuses to start without a login challenge provider (decided
// 2026-11-27, after review): without one, a fan over the login ceiling could
// never log in. Elsewhere the dev verifier is used.
func TestLoginChallenges(t *testing.T) {
	if v, err := loginChallenges("production"); err == nil || v != nil {
		t.Errorf("production: %v, %v; want an error and no verifier", v, err)
	}
	for _, env := range []string{"development", "test"} {
		v, err := loginChallenges(env)
		if err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		if ok, _ := v.Verify(t.Context(), auth.DevChallengeToken, netip.Addr{}); !ok {
			t.Errorf("%s: the dev token was refused; want the dev verifier", env)
		}
	}
}

// When only one Redis can't be asked, the warning names only that error:
// never "<nil>" for the other (found in review, 2026-11-27). Needs the
// cache Redis (skipped without REDIS_URL); the limits Redis is a closed
// port.
func TestCheckRedisServersDifferLogsOnlyTheRealError(t *testing.T) {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set; skipping test that needs the cache Redis")
	}
	// 2 s a call for the cache, not the programs' 200 ms: under the full
	// -race run its INFO timed out (2026-11-29), and this test is about the
	// log line, not the cache's speed (the flaky tests' round, 2026-12-29:
	// no retries).
	cacheRedis, err := cache.NewRedis(url, cache.WithCallTimeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer cacheRedis.Close()
	limits, err := redisx.NewClient("redis://127.0.0.1:1/0", 0) // nothing listens there
	if err != nil {
		t.Fatal(err)
	}
	defer limits.Close()

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	if err := checkRedisServersDiffer(context.Background(), cacheRedis, limits); err != nil {
		t.Fatal(err)
	}
	text := logs.String()
	if !strings.Contains(text, "limits_error=") || strings.Contains(text, "cache_error") || strings.Contains(text, "<nil>") {
		t.Errorf("log %q, want limits_error only, and no <nil>", text)
	}
}
