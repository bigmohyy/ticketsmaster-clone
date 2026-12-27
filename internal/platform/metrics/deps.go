package metrics

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// RegisterPool registers the database pool's metrics (db_pool_*), read
// from pgxpool's own statistics at each scrape, so nothing is counted on
// the request path:
//
//   - db_pool_max_connections: the pool's size (DB_MAX_CONNS for the API);
//   - db_pool_connections{state}: connections acquired (in use), idle, or
//     constructing (being opened) right now;
//   - db_pool_acquires_total: connections taken from the pool;
//   - db_pool_empty_acquires_total and db_pool_empty_acquire_wait_seconds_total:
//     the acquires that found no idle connection and had to wait, and how
//     long they waited in all. Their rate is the first sign the pool is too
//     small for the load;
//   - db_pool_canceled_acquires_total: acquires whose caller gave up first.
func RegisterPool(reg prometheus.Registerer, pool *pgxpool.Pool) {
	reg.MustRegister(poolCollector{pool: pool})
}

var (
	poolMaxDesc = prometheus.NewDesc("db_pool_max_connections",
		"The most connections the database pool opens.", nil, nil)
	poolConnsDesc = prometheus.NewDesc("db_pool_connections",
		"The database pool's connections by state: acquired (in use), idle, constructing.", []string{"state"}, nil)
	poolAcquiresDesc = prometheus.NewDesc("db_pool_acquires_total",
		"Connections taken from the database pool.", nil, nil)
	poolEmptyDesc = prometheus.NewDesc("db_pool_empty_acquires_total",
		"Acquires that found no idle connection and waited for one.", nil, nil)
	poolEmptyWaitDesc = prometheus.NewDesc("db_pool_empty_acquire_wait_seconds_total",
		"Time spent waiting by acquires that found no idle connection.", nil, nil)
	poolCanceledDesc = prometheus.NewDesc("db_pool_canceled_acquires_total",
		"Acquires whose caller gave up before getting a connection.", nil, nil)
)

// poolCollector reads one pgxpool.Stat per scrape.
type poolCollector struct{ pool *pgxpool.Pool }

// Describe sends the pool metrics' descriptions.
func (poolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{poolMaxDesc, poolConnsDesc, poolAcquiresDesc, poolEmptyDesc, poolEmptyWaitDesc, poolCanceledDesc} {
		ch <- d
	}
}

// Collect sends the pool's current statistics.
func (c poolCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.pool.Stat()
	ch <- prometheus.MustNewConstMetric(poolMaxDesc, prometheus.GaugeValue, float64(s.MaxConns()))
	ch <- prometheus.MustNewConstMetric(poolConnsDesc, prometheus.GaugeValue, float64(s.AcquiredConns()), "acquired")
	ch <- prometheus.MustNewConstMetric(poolConnsDesc, prometheus.GaugeValue, float64(s.IdleConns()), "idle")
	ch <- prometheus.MustNewConstMetric(poolConnsDesc, prometheus.GaugeValue, float64(s.ConstructingConns()), "constructing")
	ch <- prometheus.MustNewConstMetric(poolAcquiresDesc, prometheus.CounterValue, float64(s.AcquireCount()))
	ch <- prometheus.MustNewConstMetric(poolEmptyDesc, prometheus.CounterValue, float64(s.EmptyAcquireCount()))
	ch <- prometheus.MustNewConstMetric(poolEmptyWaitDesc, prometheus.CounterValue, s.EmptyAcquireWaitTime().Seconds())
	ch <- prometheus.MustNewConstMetric(poolCanceledDesc, prometheus.CounterValue, float64(s.CanceledAcquireCount()))
}

// BreakerState is what a breaker in front of a dependency reports: the
// cache Redis's (platform/cache) or a rate limit fallback's
// (platform/ratelimit), whose own types are converted to it where the
// program wires them.
type BreakerState struct {
	Open     bool   // the dependency failed and calls skip it now
	Openings uint64 // times it opened since the program started
	Skipped  uint64 // calls not sent to the dependency because it was open
}

// Breaker names a breaker and how to read its state.
type Breaker struct {
	Name  string // a fixed name: "cache_redis", "ratelimit_limiter"...
	State func() BreakerState
}

// RegisterBreakers registers the breakers' metrics, read at each scrape:
// dependency_breaker_open{breaker} (1 while open), and the counters
// dependency_breaker_openings_total{breaker} and
// dependency_breaker_skipped_calls_total{breaker}.
func RegisterBreakers(reg prometheus.Registerer, breakers ...Breaker) {
	reg.MustRegister(breakerCollector(breakers))
}

var (
	breakerOpenDesc = prometheus.NewDesc("dependency_breaker_open",
		"1 while the breaker in front of a dependency is open (calls skip it), else 0.", []string{"breaker"}, nil)
	breakerOpeningsDesc = prometheus.NewDesc("dependency_breaker_openings_total",
		"Times the breaker opened.", []string{"breaker"}, nil)
	breakerSkippedDesc = prometheus.NewDesc("dependency_breaker_skipped_calls_total",
		"Calls not sent to the dependency because its breaker was open.", []string{"breaker"}, nil)
)

// breakerCollector reads each breaker's state once per scrape.
type breakerCollector []Breaker

// Describe sends the breaker metrics' descriptions.
func (breakerCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- breakerOpenDesc
	ch <- breakerOpeningsDesc
	ch <- breakerSkippedDesc
}

// Collect sends every breaker's state.
func (c breakerCollector) Collect(ch chan<- prometheus.Metric) {
	for _, b := range c {
		s := b.State()
		open := 0.0
		if s.Open {
			open = 1
		}
		ch <- prometheus.MustNewConstMetric(breakerOpenDesc, prometheus.GaugeValue, open, b.Name)
		ch <- prometheus.MustNewConstMetric(breakerOpeningsDesc, prometheus.CounterValue, float64(s.Openings), b.Name)
		ch <- prometheus.MustNewConstMetric(breakerSkippedDesc, prometheus.CounterValue, float64(s.Skipped), b.Name)
	}
}
