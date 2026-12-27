package e2e

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// Metrics scrapes a program's /metrics ("api", "worker" or "fakepay") and
// returns its metric families by name.
func (env *Env) Metrics(t testing.TB, program string) map[string]*dto.MetricFamily {
	t.Helper()
	url, ok := env.MetricsURLs[program]
	if !ok {
		t.Fatalf("no metrics server for %q (api, worker or fakepay)", program)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: env.transport}).Do(req)
	if err != nil {
		t.Fatalf("scrape %s: %v", program, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scrape %s: status %d", program, resp.StatusCode)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		t.Fatalf("parse %s's metrics: %v", program, err)
	}
	return families
}

// Metric scrapes a program's metrics and returns the sum of the metric's
// series whose labels include every pair given ("route", "/api/v1/holds",
// "status", "201", ...): a counter's or gauge's value, a histogram's
// sample count. 0 when no series matches: use MetricFound when a missing
// series must not pass for a zero.
func (env *Env) Metric(t testing.TB, program, name string, labelPairs ...string) float64 {
	t.Helper()
	sum, _ := env.MetricFound(t, program, name, labelPairs...)
	return sum
}

// MetricFound is Metric, also reporting whether any series matched.
func (env *Env) MetricFound(t testing.TB, program, name string, labelPairs ...string) (sum float64, found bool) {
	t.Helper()
	if len(labelPairs)%2 != 0 {
		t.Fatalf("Metric %s: labels come in name, value pairs, got %q", name, labelPairs)
	}
	family, ok := env.Metrics(t, program)[name]
	if !ok {
		return 0, false
	}
	for _, m := range family.GetMetric() {
		if !hasLabels(m, labelPairs) {
			continue
		}
		found = true
		switch {
		case m.Counter != nil:
			sum += m.Counter.GetValue()
		case m.Gauge != nil:
			sum += m.Gauge.GetValue()
		case m.Untyped != nil:
			sum += m.Untyped.GetValue()
		case m.Histogram != nil:
			sum += float64(m.Histogram.GetSampleCount())
		default:
			t.Fatalf("Metric %s: a type Metric doesn't read (%s)", name, fmt.Sprint(family.GetType()))
		}
	}
	return sum, found
}

// hasLabels reports whether m has every name, value pair.
func hasLabels(m *dto.Metric, pairs []string) bool {
	for i := 0; i < len(pairs); i += 2 {
		found := false
		for _, l := range m.GetLabel() {
			if l.GetName() == pairs[i] && l.GetValue() == pairs[i+1] {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
