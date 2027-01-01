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

// The endpoints in the order the report lists them (rush.js's ENDPOINTS).
var endpoints = []string{
	"GET /events/{id}",
	"GET /events/{id}/tickets",
	"POST /holds",
	"POST /payments",
	"POST fakepay /sessions/{id}/complete",
	"GET /payments/{id}",
}

// The fans' outcomes (rush.js's OUTCOMES), as the report words them.
var outcomes = []struct{ tag, words string }{
	{"bought", "bought"},
	{"sold_out", "found it sold out"},
	{"refused", "refused 5 times (taken)"},
	{"gave_up", "gave up on busy answers (3 min)"},
	{"failed", "failed while paying"},
}

// reportData is everything the report shows.
type reportData struct {
	fans      int
	event     eventInfo
	took      time.Duration
	summary   k6Summary
	facts     facts
	k6Peak    string
	settleErr error
	problems  []check.Problem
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
	fmt.Fprintf(w, "\nThe rush: %d fans, %q (%d tickets), both API servers; k6 ran %s\n\n",
		d.fans, d.event.Name, d.event.Tickets, d.took.Round(time.Second))

	fmt.Fprintf(w, "Tickets sold        %d of %d (held %d, available %d)\n", d.facts.sold, d.event.Tickets, d.facts.held, d.facts.available)
	fmt.Fprintf(w, "Fans with an order  %d (%d orders; %d holds still active)\n", d.facts.fansWithOrder, d.facts.orders, d.facts.activeHolds)
	var parts []string
	for _, o := range outcomes {
		parts = append(parts, fmt.Sprintf("%d %s", d.summary.count("fans{outcome:"+o.tag+"}"), o.words))
	}
	fmt.Fprintf(w, "Fans, as k6 saw it  %s; %d tickets bought\n\n", strings.Join(parts, ", "), d.summary.count("tickets_bought"))

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "Answers\trequests\tby status")
	for _, e := range endpoints {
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

	fmt.Fprintf(w, "%-40s %8s %8s %8s %8s\n", "Response times (ms)", "median", "p95", "p99", "max")
	for _, e := range endpoints {
		v := d.summary.Metrics["http_req_duration{endpoint:"+e+"}"].Values
		fmt.Fprintf(w, "  %-38s %8.0f %8.0f %8.0f %8.0f\n", e, v["med"], v["p(95)"], v["p(99)"], v["max"])
	}
	fmt.Fprintln(w)

	peak := d.k6Peak
	if peak == "" {
		peak = "not read"
	}
	fmt.Fprintf(w, "k6's peak memory    %s (its cap: 3 GiB)\n\n", peak)

	if d.settleErr != nil {
		fmt.Fprintf(w, "FAIL  the stack didn't settle: %v\n", d.settleErr)
	} else {
		fmt.Fprintln(w, "ok    the stack settled (no payment in progress, no webhook left to send)")
	}
	fmt.Fprintln(w, "The SQL check:")
	check.Print(w, d.problems)
	switch {
	case len(d.problems) > 0:
		fmt.Fprintf(w, "FAILED: the SQL check found %d problems\n", len(d.problems))
	case d.settleErr != nil:
		fmt.Fprintln(w, "FAILED: the stack didn't settle")
	default:
		fmt.Fprintln(w, "PASSED")
	}
}
