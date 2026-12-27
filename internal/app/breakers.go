package app

import (
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/metrics"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// CacheBreaker reports the cache Redis client's breaker to the metrics,
// as "cache_redis".
func CacheBreaker(c *cache.Redis) metrics.Breaker {
	return metrics.Breaker{Name: "cache_redis", State: func() metrics.BreakerState {
		s := c.BreakerStats()
		return metrics.BreakerState{Open: s.Open, Openings: s.Openings, Skipped: s.Skipped}
	}}
}

// LimitBreaker reports a rate limit fallback's breaker (ratelimit.Fallback,
// ratelimit.LockoutFallback) to the metrics under name: open while the
// limits Redis is left alone and memory answers.
func LimitBreaker(name string, f interface{ Stats() ratelimit.BreakerStats }) metrics.Breaker {
	return metrics.Breaker{Name: name, State: func() metrics.BreakerState {
		s := f.Stats()
		return metrics.BreakerState{Open: s.Down, Openings: s.Outages, Skipped: s.Skipped}
	}}
}
