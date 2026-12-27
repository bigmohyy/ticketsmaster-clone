// Package metrics holds the Prometheus metrics every program shares: a
// registry per program with the Go runtime and process metrics, the
// /metrics handler, and the HTTP middleware counting requests by route
// (docs/api-design.md 7.3, M1 B: the Prometheus client for metrics).
//
// Each program builds its own registry rather than using the client's
// global one, so the three programs can run in one process (the
// end-to-end tests) without registering a metric twice, and tests read
// only what their own code recorded.
//
// Labels never hold a raw path, an ID, a user or anything else unbounded:
// every label value comes from a short, fixed set (a route pattern, a
// method, a status code), so the number of series stays small whatever
// the traffic.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewRegistry returns a registry holding the Go runtime metrics (go_*:
// goroutines, memory, GC) and this process's (process_*: CPU, memory,
// open files), for one program.
func NewRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return reg
}

// Handler serves the registry in Prometheus's text format, for the
// program's metrics server (never the public API's router, M2 A). A
// metric that fails to collect is left out and the rest are served.
//
// The handler counts its own scrapes and their failures
// (promhttp_metric_handler_*), so a failing scrape shows.
func Handler(reg *prometheus.Registry) http.Handler {
	return promhttp.InstrumentMetricHandler(reg, promhttp.HandlerFor(reg, promhttp.HandlerOpts{
		ErrorHandling: promhttp.ContinueOnError,
		Registry:      reg,
	}))
}
