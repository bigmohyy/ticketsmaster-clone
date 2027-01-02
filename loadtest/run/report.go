package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/check"
)

// k6Summary is what the report reads of k6's end-of-test summary (the data
// handleSummary receives): each metric, and each tagged sub-metric a
// threshold names ("answers{endpoint:POST /holds,status:409}"), with its
// values.
type k6Summary struct {
	Metrics map[string]struct {
		Values map[string]float64 `json:"values"`
	} `json:"metrics"`
}

// The endpoints in the order the report lists them, per scenario (the
// scripts' ENDPOINTS).
var endpoints = map[string][]string{
	rush: {
		"GET /events/{id}",
		"GET /events/{id}/tickets",
		"POST /holds",
		"POST /payments",
		"POST fakepay /sessions/{id}/complete",
		"GET /payments/{id}",
	},
	pay: {
		"GET /events/{id}/sections/{id}",
		"POST /holds",
		"POST /payments",
		"POST /payments (2nd tap)",
		"POST fakepay /sessions/{id}/complete",
		"POST fakepay /sessions/{id}/complete (2nd tap)",
		"GET /payments/{id}",
	},
}

// The rush's fans' outcomes (rush.js's OUTCOMES), as the report words them.
var outcomes = []struct{ tag, words string }{
	{"bought", "bought"},
	{"sold_out", "found it sold out"},
	{"refused", "refused 5 times (taken)"},
	{"gave_up", "gave up on busy answers (3 min)"},
	{"failed", "failed while paying"},
}

// payOutcomes are pay.js's OUTCOMES, as the table words them.
var payOutcomes = []struct{ tag, words string }{
	{"bought", "bought"},
	{"refunded", "refunded"},
	{"abandoned", "abandoned"},
	{"no_hold", "no hold"},
	{"gave_up", "gave up"},
	{"failed", "failed"},
}

// reportData is everything the report shows.
type reportData struct {
	scenario  string
	expiry    bool
	fans      int
	event     eventInfo
	took      time.Duration
	summary   k6Summary
	facts     facts
	k6Peak    string
	settleErr error
	problems  []check.Problem

	// pay only
	byBehaviour []behaviourResult
	webhooks    webhookFacts
	resent      string
}

// passed says whether the run passed: settled, the check clean, and (pay)
// every fan as its behaviour must leave it.
func (d reportData) passed() bool {
	return d.settleErr == nil && len(d.problems) == 0 && d.unexpected() == 0
}

// unexpected counts the fans whose payments aren't what their behaviour
// must leave.
func (d reportData) unexpected() int {
	n := 0
	for _, r := range d.byBehaviour {
		n += len(r.notExpected)
	}
	return n
}

// count is a counter's count, 0 when k6 saw none.
func (s k6Summary) count(metric string) int64 {
	return int64(s.Metrics[metric].Values["count"])
}

// answersByStatus returns an endpoint's answers, status → count, for the
// statuses seen.
func (s k6Summary) answersByStatus(endpoint string) map[string]int64 {
	prefix := "answers{endpoint:" + endpoint + ",status:"
	got := map[string]int64{}
	for name, m := range s.Metrics {
		if status, ok := strings.CutPrefix(name, prefix); ok {
			if n := int64(m.Values["count"]); n > 0 {
				got[strings.TrimSuffix(status, "}")] = n
			}
		}
	}
	return got
}

// writeReport writes the run's report.
func writeReport(w io.Writer, d reportData) {
	if d.scenario == pay {
		mode := "production settings"
		if d.expiry {
			mode = "-expiry: short holds and grace"
		}
		fmt.Fprintf(w, "\nPayments under load: %d fans, %q (%d tickets), both API servers, %s; k6 ran %s\n\n",
			d.fans, d.event.Name, d.event.Tickets, mode, d.took.Round(time.Second))
		fmt.Fprintf(w, "Tickets sold        %d (held %d)\n", d.facts.sold, d.facts.held)
		fmt.Fprintf(w, "Fans with an order  %d (%d orders; %d holds still active)\n\n", d.facts.fansWithOrder, d.facts.orders, d.facts.activeHolds)
		writeBehaviours(w, d)
	} else {
		fmt.Fprintf(w, "\nThe rush: %d fans, %q (%d tickets), both API servers; k6 ran %s\n\n",
			d.fans, d.event.Name, d.event.Tickets, d.took.Round(time.Second))
		fmt.Fprintf(w, "Tickets sold        %d of %d (held %d, available %d)\n", d.facts.sold, d.event.Tickets, d.facts.held, d.facts.available)
		fmt.Fprintf(w, "Fans with an order  %d (%d orders; %d holds still active)\n", d.facts.fansWithOrder, d.facts.orders, d.facts.activeHolds)
		var parts []string
		for _, o := range outcomes {
			parts = append(parts, fmt.Sprintf("%d %s", d.summary.count("fans{outcome:"+o.tag+"}"), o.words))
		}
		fmt.Fprintf(w, "Fans, as k6 saw it  %s; %d tickets bought\n\n", strings.Join(parts, ", "), d.summary.count("tickets_bought"))
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "Answers\trequests\tby status")
	for _, e := range endpoints[d.scenario] {
		by := d.summary.answersByStatus(e)
		statuses := make([]string, 0, len(by))
		var total int64
		for st, n := range by {
			statuses = append(statuses, st)
			total += n
		}
		sort.Strings(statuses)
		var cells []string
		for _, st := range statuses {
			cells = append(cells, fmt.Sprintf("%s: %d", st, by[st]))
		}
		fmt.Fprintf(tw, "  %s\t%d\t%s\n", e, total, strings.Join(cells, ", "))
	}
	_ = tw.Flush()
	fmt.Fprintln(w)

	fmt.Fprintf(w, "%-48s %8s %8s %8s %8s\n", "Response times (ms)", "median", "p95", "p99", "max")
	for _, e := range endpoints[d.scenario] {
		v := d.summary.Metrics["http_req_duration{endpoint:"+e+"}"].Values
		fmt.Fprintf(w, "  %-46s %8.0f %8.0f %8.0f %8.0f\n", e, v["med"], v["p(95)"], v["p(99)"], v["max"])
	}
	fmt.Fprintln(w)

	if d.scenario == pay {
		writeWebhooks(w, d)
	}

	peak := d.k6Peak
	if peak == "" {
		peak = "not read"
	}
	fmt.Fprintf(w, "k6's peak memory    %s (its cap: 3 GiB)\n\n", peak)

	if d.settleErr != nil {
		fmt.Fprintf(w, "FAIL  the stack didn't settle: %v\n", d.settleErr)
	} else {
		fmt.Fprintln(w, "ok    the stack settled (no payment in progress, no webhook left to send, no refund owed)")
	}
	if d.scenario == pay {
		if n := d.unexpected(); n > 0 {
			fmt.Fprintf(w, "FAIL  %d fans' payments aren't what their behaviour must leave:\n", n)
			for _, r := range d.byBehaviour {
				for i, line := range r.notExpected {
					if i == examples {
						fmt.Fprintf(w, "        %s: %d more\n", r.behaviour, len(r.notExpected)-examples)
						break
					}
					fmt.Fprintf(w, "        %s, %s\n", r.behaviour, line)
				}
			}
		} else {
			fmt.Fprintln(w, "ok    every fan's payments are what its behaviour must leave")
		}
	}
	fmt.Fprintln(w, "The SQL check:")
	check.Print(w, d.problems)
	switch {
	case len(d.problems) > 0:
		fmt.Fprintf(w, "FAILED: the SQL check found %d problems\n", len(d.problems))
	case d.settleErr != nil:
		fmt.Fprintln(w, "FAILED: the stack didn't settle")
	case d.unexpected() > 0:
		fmt.Fprintln(w, "FAILED: fans' payments not as their behaviour must leave")
	default:
		fmt.Fprintln(w, "PASSED")
	}
}

// examples is how many unexpected fans the report lists per behaviour.
const examples = 10

// writeBehaviours writes the table by behaviour: how many fans, what the
// database says of them against what the behaviour must leave, and what
// k6 saw.
func writeBehaviours(w io.Writer, d reportData) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "By behaviour\tfans\tas expected\tnot\tno hold\t\tk6 saw\t")
	for _, r := range d.byBehaviour {
		var seen []string
		for _, o := range payOutcomes {
			if n := d.summary.count("fans{behaviour:" + r.behaviour + ",outcome:" + o.tag + "}"); n > 0 {
				seen = append(seen, fmt.Sprintf("%s %d", o.words, n))
			}
		}
		fmt.Fprintf(tw, "  %s\t%d\t%d\t%d\t%d\t\t%s\t\n", r.behaviour, r.fans, r.asExpected, len(r.notExpected), r.noHold, strings.Join(seen, ", "))
	}
	_ = tw.Flush()
	if n := d.summary.count("double_tap_two_payments"); n > 0 {
		fmt.Fprintf(w, "  double taps that got two payments: %d\n", n)
	}
	fmt.Fprintln(w)
}

// writeWebhooks writes fakepay's side: events and delivery attempts by
// answer, the endpoint's state, the resends.
func writeWebhooks(w io.Writer, d reportData) {
	wf := d.webhooks
	fmt.Fprintf(w, "fakepay's webhooks  events %s; delivery attempts %s\n", formatCounts(wf.events), formatCounts(wf.attempts))
	state := "enabled"
	if wf.disabled {
		state = "DISABLED"
	}
	if wf.failingFor != "" {
		state += ", failing for " + wf.failingFor
	}
	fmt.Fprintf(w, "                    endpoint %s; %s\n\n", state, d.resent)
}

// formatCounts is "a: 1, b: 2" in key order, "none" when empty.
func formatCounts(m map[string]int64) string {
	if len(m) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s: %d", k, m[k])
	}
	return strings.Join(parts, ", ")
}
