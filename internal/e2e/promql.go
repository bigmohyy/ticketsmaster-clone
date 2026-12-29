package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// The observability files the programs' metrics must satisfy (3e, X1 A):
// the alert rules and the dashboards, read from the repository.
const (
	alertRulesFile = "observability/prometheus/alerts.yml"
	dashboardsDir  = "observability/grafana/dashboards"
)

// PromQL's own words that look like metric names: the binary operators
// and modifiers, and the number literals. Functions and aggregations
// aren't listed: a name followed by "(" is always one of them.
var promqlWords = map[string]bool{
	"and": true, "or": true, "unless": true, "bool": true, "offset": true,
	"by": true, "without": true, "on": true, "ignoring": true,
	"group_left": true, "group_right": true, "inf": true, "nan": true,
}

var (
	promqlString   = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|` + "`[^`]*`")
	promqlSelector = regexp.MustCompile(`\{[^{}]*\}`)
	promqlRange    = regexp.MustCompile(`\[[^\[\]]*\]`)
	// by (job), on (job, breaker), group_left (x): label lists.
	promqlGrouping = regexp.MustCompile(`(?i)\b(?:by|without|on|ignoring|group_left|group_right)\s*\([^()]*\)`)
	promqlIdent    = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)
)

// identChar reports whether c can be part of an identifier or a number,
// so that a match right after one ("e3" in 1e3) isn't a name.
func identChar(c byte) bool {
	return c == '_' || c == ':' || c == '.' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// MetricNames returns the metric names a PromQL expression reads, sorted
// and once each. It is not a parser: it removes strings, label selectors,
// ranges and grouping lists, then keeps every identifier that isn't a
// function (followed by "(") or one of PromQL's words. That is enough for
// the expressions in our rules and dashboards, which a test checks
// against what the programs serve. Two forms it would misread are refused
// by ObservabilityExprs (a name in a __name__ matcher, a # comment, which
// can swallow what follows an apostrophe; review of 3d's fixes), and every
// expression must yield a name (TestObservabilityExprs), so a misread one
// makes that test fail rather than pass.
func MetricNames(expr string) []string {
	s := promqlString.ReplaceAllString(expr, " ")
	s = promqlSelector.ReplaceAllString(s, " ")
	s = promqlRange.ReplaceAllString(s, " ")
	s = promqlGrouping.ReplaceAllString(s, " ")
	var names []string
	for _, m := range promqlIdent.FindAllStringIndex(s, -1) {
		start, end := m[0], m[1]
		if start > 0 && identChar(s[start-1]) {
			continue // the rest of a number (1e3) or of a duration
		}
		name := s[start:end]
		call := strings.HasPrefix(strings.TrimLeft(s[end:], " \t\n"), "(")
		if call || promqlWords[strings.ToLower(name)] {
			continue
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// ObservabilityExpr is one PromQL expression from the observability
// files, with where it came from (for a test's message).
type ObservabilityExpr struct {
	Source string // "alerts.yml: HoldsPastExpiry", "checkout.json"
	Expr   string
}

// unreadable says why MetricNames can't be trusted with expr, or "".
func unreadable(expr string) string {
	s := promqlString.ReplaceAllString(expr, " ")
	switch {
	case strings.Contains(s, "__name__"):
		return "a __name__ matcher (write the metric's name before its braces)"
	case strings.Contains(s, "#"):
		return "a # comment"
	}
	return ""
}

// ObservabilityExprs reads every expression in the alert rules and the
// dashboards. root is the repository's root. An expression MetricNames
// would misread is an error (unreadable).
func ObservabilityExprs(root string) ([]ObservabilityExpr, error) {
	exprs, err := readObservabilityExprs(root)
	if err != nil {
		return nil, err
	}
	for _, e := range exprs {
		if why := unreadable(e.Expr); why != "" {
			return nil, fmt.Errorf("%s: an expression with %s, which the metric names test can't read: %q", e.Source, why, e.Expr)
		}
	}
	return exprs, nil
}

// readObservabilityExprs is ObservabilityExprs without the check.
func readObservabilityExprs(root string) ([]ObservabilityExpr, error) {
	rules, err := alertExprs(filepath.Join(root, alertRulesFile))
	if err != nil {
		return nil, err
	}
	dashboards, err := filepath.Glob(filepath.Join(root, dashboardsDir, "*.json"))
	if err != nil {
		return nil, fmt.Errorf("list the dashboards: %w", err)
	}
	if len(dashboards) == 0 {
		return nil, fmt.Errorf("no dashboards in %s", dashboardsDir)
	}
	exprs := rules
	for _, path := range dashboards {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read a dashboard: %w", err)
		}
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		n := len(exprs)
		exprs = collectExprs(doc, filepath.Base(path), exprs)
		if len(exprs) == n {
			return nil, fmt.Errorf("%s: no expressions found", path)
		}
	}
	return exprs, nil
}

// collectExprs appends every "expr" value in a dashboard's JSON, wherever
// it is (panels, rows' panels).
func collectExprs(v any, source string, exprs []ObservabilityExpr) []ObservabilityExpr {
	switch v := v.(type) {
	case map[string]any:
		if e, ok := v["expr"].(string); ok && e != "" {
			exprs = append(exprs, ObservabilityExpr{Source: source, Expr: e})
		}
		for k, child := range v {
			if k != "expr" {
				exprs = collectExprs(child, source, exprs)
			}
		}
	case []any:
		for _, child := range v {
			exprs = collectExprs(child, source, exprs)
		}
	}
	return exprs
}

// alertExprs reads the rules' expressions from alerts.yml without a YAML
// library: each rule is "- alert: Name" (its first key) followed by
// "expr: <expression>" on one line or "expr: |" (or "|-") and the indented
// lines under it, which is how the file is written. Any other form
// (quoted, folded, a plain value continued on the next line, a rule whose
// first key isn't alert, a flow map) is refused, and it fails unless it
// found exactly one expression per rule, so a change of layout can't make
// rules go unchecked. TestEveryRuleHasARunbookSection relies on the same
// layout.
func alertExprs(path string) ([]ObservabilityExpr, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the alert rules: %w", err)
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	var exprs []ObservabilityExpr
	rules, alert := 0, ""
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if why := otherRuleLayout(trimmed); why != "" {
			return nil, fmt.Errorf("%s:%d: %s: write each rule as \"- alert: Name\" then its keys, one per line", path, i+1, why)
		}
		if name, ok := strings.CutPrefix(trimmed, "- alert:"); ok {
			rules++
			alert = strings.TrimSpace(name)
			continue
		}
		value, ok := strings.CutPrefix(trimmed, "expr:")
		if !ok {
			continue
		}
		if alert == "" {
			return nil, fmt.Errorf("%s:%d: an expr outside a rule", path, i+1)
		}
		value = strings.TrimSpace(value)
		indent := len(lines[i]) - len(strings.TrimLeft(lines[i], " "))
		// The lines under it, more indented: a block's body, or a plain
		// value continued (which YAML allows, and this reader doesn't).
		var under []string
		for i+1 < len(lines) {
			next := lines[i+1]
			if strings.TrimSpace(next) != "" && len(next)-len(strings.TrimLeft(next, " ")) <= indent {
				break
			}
			under = append(under, strings.TrimSpace(next))
			i++
		}
		switch {
		case value == "|" || value == "|-":
			value = strings.TrimSpace(strings.Join(under, " "))
		case strings.HasPrefix(value, "|") || strings.HasPrefix(value, ">") ||
			strings.HasPrefix(value, "'") || strings.HasPrefix(value, `"`):
			// Folded, kept or indented blocks and quoted values are
			// valid YAML, but reading them partly could let a rule go
			// unchecked: refused, so the file stays in the two forms
			// this reader knows.
			return nil, fmt.Errorf("%s:%d: %s's expr is written as %q: use a plain value or a | block", path, i+1, alert, value)
		case strings.Join(under, "") != "":
			return nil, fmt.Errorf("%s:%d: %s's expr continues on the next line: use a | block", path, i+1, alert)
		}
		if value == "" {
			return nil, fmt.Errorf("%s:%d: %s has an empty expr", path, i+1, alert)
		}
		exprs = append(exprs, ObservabilityExpr{Source: "alerts.yml: " + alert, Expr: value})
		alert = ""
	}
	if rules == 0 || len(exprs) != rules {
		return nil, fmt.Errorf("%s: %d rules but %d expressions read", path, rules, len(exprs))
	}
	return exprs, nil
}

// A rule's alert key written any way but "- alert: Name", and a list item
// opening a flow map.
var (
	promqlOtherAlertKey = regexp.MustCompile(`^(?:-\s*)?(?:alert|"alert"|'alert')\s*:`)
	promqlFlowItem      = regexp.MustCompile(`^-\s*[{\[]`)
)

// otherRuleLayout says why a trimmed line of alerts.yml is in a layout
// alertExprs can't read, or "": a rule whose first key isn't alert ("- expr:
// …" then "alert: B" would be skipped), an alert key not starting its rule
// or with other spacing, a flow map.
func otherRuleLayout(trimmed string) string {
	switch {
	case strings.HasPrefix(trimmed, "- alert: "):
		return ""
	case promqlOtherAlertKey.MatchString(trimmed):
		return "an alert key that doesn't start its rule as \"- alert: \""
	case promqlFlowItem.MatchString(trimmed):
		return "a flow-style list item"
	case strings.HasPrefix(trimmed, "- ") && strings.Contains(trimmed, "alert:"):
		return "a list item with an alert key inside"
	}
	return ""
}
