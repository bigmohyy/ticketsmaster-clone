package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMetricNames(t *testing.T) {
	for _, c := range []struct {
		expr string
		want []string
	}{
		{`up`, []string{"up"}},
		{`max(checkout_oldest_hold_past_expiry_seconds) > 60`, []string{"checkout_oldest_hold_past_expiry_seconds"}},
		// Label names and values, strings with braces or operators in
		// them, ranges and Grafana's variables are never names.
		{`sum by (method, route) (rate(http_requests_total{job="api", route=~"/api/v1/holds|/api/v1/holds/{hold_id}"}[$__rate_interval])) * 60`,
			[]string{"http_requests_total"}},
		{`count(ALERTS{alertstate="firing"}) or vector(0)`, []string{"ALERTS"}},
		{`histogram_quantile(0.95, sum by (le, job_name) (rate(worker_job_run_duration_seconds_bucket[5m])))`,
			[]string{"worker_job_run_duration_seconds_bucket"}},
		// Two names, joined on labels; the function time() isn't one.
		{`time() - max by (job_name) (worker_job_last_success_timestamp_seconds)
            > 3 * max by (job_name) (worker_job_interval_seconds)`,
			[]string{"worker_job_interval_seconds", "worker_job_last_success_timestamp_seconds"}},
		{`max by (job, breaker) (dependency_breaker_open) > 0
          and on (job, breaker)
          sum by (job, breaker) (increase(dependency_breaker_skipped_calls_total[2m])) > 0`,
			[]string{"dependency_breaker_open", "dependency_breaker_skipped_calls_total"}},
		{`redis_memory_used_bytes{job="redis-limits"} / (redis_memory_max_bytes{job="redis-limits"} > 0) > 0.8`,
			[]string{"redis_memory_max_bytes", "redis_memory_used_bytes"}},
		// Numbers (with exponents), bool, offset, without and Inf.
		{`rate(a_total[5m] offset 1h) > bool 1e3 or sum without (x) (b) > Inf`, []string{"a_total", "b"}},
		{`(max(up{job="api"}) == 1) * 0`, []string{"up"}},
		// A name used twice is listed once; a colon is part of a name.
		{`job:rate5m:sum / job:rate5m:sum`, []string{"job:rate5m:sum"}},
		{`'single {quoted}' and ` + "`raw {x}`", nil},
	} {
		if got := MetricNames(c.expr); !slices.Equal(got, c.want) {
			t.Errorf("MetricNames(%q) = %q, want %q", c.expr, got, c.want)
		}
	}
}

// The reader finds one expression per rule in the real alerts.yml, block
// expressions joined into one line, and every dashboard's expressions.
func TestObservabilityExprs(t *testing.T) {
	exprs, err := ObservabilityExprs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	rules, dashboards := 0, map[string]int{}
	for _, e := range exprs {
		if strings.Contains(e.Expr, "\n") {
			t.Errorf("%s: expression not joined into one line: %q", e.Source, e.Expr)
		}
		if strings.HasPrefix(e.Source, "alerts.yml: ") {
			rules++
		} else {
			dashboards[e.Source]++
		}
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", alertRulesFile))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Count(string(raw), "- alert:"); rules != want {
		t.Errorf("%d rule expressions read, want %d", rules, want)
	}
	for _, name := range []string{"api.json", "checkout.json", "worker.json"} {
		if dashboards[name] == 0 {
			t.Errorf("no expressions read from %s", name)
		}
	}
	// Every expression reads at least one metric: one the extractor reads
	// nothing from would go unchecked by the end-to-end test.
	for _, e := range exprs {
		if len(MetricNames(e.Expr)) == 0 {
			t.Errorf("%s: no metric names read from %q", e.Source, e.Expr)
		}
	}
	// A block expression keeps every line: the breaker rule's two names.
	for _, e := range exprs {
		if e.Source == "alerts.yml: DependencyBreakerOpen" {
			if got := MetricNames(e.Expr); !slices.Equal(got, []string{"dependency_breaker_open", "dependency_breaker_skipped_calls_total"}) {
				t.Errorf("DependencyBreakerOpen reads %q", got)
			}
		}
	}
}

// A rule without an expression, or an expression outside a rule, is an
// error, not a rule silently left unchecked.
func TestAlertExprsRefusesAnotherLayout(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"missing.yml": "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: up == 0\n      - alert: B\n        for: 1m\n",
		"outside.yml": "groups:\n  - name: g\n    expr: up\n",
		"empty.yml":   "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: |\n      - alert: B\n        expr: up\n",
		"none.yml":    "groups: []\n",
		// Valid YAML this reader would misread: refused.
		"quoted.yml":    "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: 'max(x) > 0'\n",
		"dquoted.yml":   "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: \"max(x) > 0\"\n",
		"folded.yml":    "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: >-\n          max(x) > 0\n",
		"kept.yml":      "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: |+\n          max(x) > 0\n",
		"indented.yml":  "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: |2\n            max(x) > 0\n",
		"continued.yml": "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: max(x)\n          > 0\n",
		// A rule whose first key isn't alert, other spacing, a flow map: the
		// rule would be skipped (review of 3d's fixes).
		"exprfirst.yml": "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: up\n      - expr: missed > 0\n        alert: B\n",
		"spaced.yml":    "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: up\n      -   alert: B\n        expr: missed\n",
		"quotedkey.yml": "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: up\n      - \"alert\": B\n        expr: missed\n",
		"flow.yml":      "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: up\n      - {alert: B, expr: missed > 0}\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if exprs, err := alertExprs(path); err == nil {
			t.Errorf("%s: read %v, want an error", name, exprs)
		}
	}
}

// Expressions MetricNames would misread are refused: a __name__ matcher
// (its name is in a string, so it would be missed next to another name)
// and a # comment (an apostrophe in it swallows what follows).
func TestObservabilityExprsRefusesWhatItCantRead(t *testing.T) {
	for name, expr := range map[string]string{
		"name matcher":   `a_total and ignoring(instance) {__name__="b_total"}`,
		"comment":        "|\n          sum(a_total) # don't\n          / sum(b_total)",
		"inline comment": `up # it's fine`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for path, content := range map[string]string{
				alertRulesFile:                         "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: " + expr + "\n",
				filepath.Join(dashboardsDir, "d.json"): `{"panels": [{"targets": [{"expr": "up"}]}]}`,
			} {
				full := filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if exprs, err := ObservabilityExprs(root); err == nil {
				t.Errorf("read %v, want an error", exprs)
			}
		})
	}
	// A # or __name__ inside a string is a label value: read.
	if why := unreadable(`a_total{route="/x#y", n="__name__"}`); why != "" {
		t.Errorf("a # and __name__ in strings refused: %s", why)
	}
}

// Every rule has a runbook_url to its own section of docs/runbook.md
// (3e, X2 A), and every section there is for a rule, so the two can't
// drift apart: a rule added, renamed or removed fails here until the
// runbook follows.
func TestEveryRuleHasARunbookSection(t *testing.T) {
	const base = "https://github.com/bigmohyy/ticketsmaster-clone/blob/main/docs/runbook.md#"
	rules, err := os.ReadFile(filepath.Join("..", "..", alertRulesFile))
	if err != nil {
		t.Fatal(err)
	}
	book, err := os.ReadFile(filepath.Join("..", "..", "docs", "runbook.md"))
	if err != nil {
		t.Fatal(err)
	}
	sections := map[string]bool{}
	for _, line := range strings.Split(strings.ReplaceAll(string(book), "\r\n", "\n"), "\n") {
		if name, ok := strings.CutPrefix(line, "## "); ok {
			sections[strings.TrimSpace(name)] = true
		}
	}
	// Each rule's text runs from its "- alert:" line to the next one.
	blocks := strings.Split(strings.ReplaceAll(string(rules), "\r\n", "\n"), "- alert: ")[1:]
	if len(blocks) == 0 {
		t.Fatal("no rules read")
	}
	for _, block := range blocks {
		name, _, _ := strings.Cut(block, "\n")
		name = strings.TrimSpace(name)
		want := `runbook_url: "` + base + strings.ToLower(name) + `"`
		if !strings.Contains(block, want) {
			t.Errorf("%s: no %s", name, want)
		}
		if !sections[name] {
			t.Errorf("%s: no section \"## %s\" in docs/runbook.md", name, name)
		}
		delete(sections, name)
	}
	for name := range sections {
		t.Errorf("docs/runbook.md has a section for %s, which isn't a rule", name)
	}
}
