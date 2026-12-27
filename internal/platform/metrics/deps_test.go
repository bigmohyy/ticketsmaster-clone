package metrics

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// The pool's metrics come from pgxpool's statistics at each scrape. The
// pool here never connects (pgxpool opens connections on first use), so
// only its size is known; the database tests' pools exercise the rest.
func TestRegisterPool(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://nobody@127.0.0.1:1/none?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 7
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	reg := prometheus.NewRegistry()
	RegisterPool(reg, pool)

	if got, ok := series(t, reg, "db_pool_max_connections", map[string]string{}); !ok || got != 7 {
		t.Errorf("db_pool_max_connections = %v (exists %v), want 7", got, ok)
	}
	for _, state := range []string{"acquired", "idle", "constructing"} {
		if got, ok := series(t, reg, "db_pool_connections", map[string]string{"state": state}); !ok || got != 0 {
			t.Errorf("db_pool_connections{%s} = %v (exists %v), want 0", state, got, ok)
		}
	}
	for _, name := range []string{"db_pool_acquires_total", "db_pool_empty_acquires_total",
		"db_pool_empty_acquire_wait_seconds_total", "db_pool_canceled_acquires_total"} {
		if _, ok := series(t, reg, name, map[string]string{}); !ok {
			t.Errorf("%s missing", name)
		}
	}
}

// Each breaker's state is read at every scrape, under its own name.
func TestRegisterBreakers(t *testing.T) {
	state := BreakerState{Open: true, Openings: 2, Skipped: 40}
	reg := prometheus.NewRegistry()
	RegisterBreakers(reg,
		Breaker{Name: "cache_redis", State: func() BreakerState { return state }},
		Breaker{Name: "ratelimit_limiter", State: func() BreakerState { return BreakerState{} }},
	)
	check := func(name, breaker string, want float64) {
		t.Helper()
		if got, ok := series(t, reg, name, map[string]string{"breaker": breaker}); !ok || got != want {
			t.Errorf("%s{%s} = %v (exists %v), want %v", name, breaker, got, ok, want)
		}
	}
	check("dependency_breaker_open", "cache_redis", 1)
	check("dependency_breaker_openings_total", "cache_redis", 2)
	check("dependency_breaker_skipped_calls_total", "cache_redis", 40)
	check("dependency_breaker_open", "ratelimit_limiter", 0)

	state = BreakerState{Openings: 2, Skipped: 41} // closed again: read anew
	check("dependency_breaker_open", "cache_redis", 0)
	check("dependency_breaker_skipped_calls_total", "cache_redis", 41)
}
