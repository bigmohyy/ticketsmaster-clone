package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/check"
)

func TestParseSize(t *testing.T) {
	tests := []struct {
		in   string
		want float64
		ok   bool
	}{
		{"900B", 900, true},
		{"512KiB", 512 << 10, true},
		{"1.5MiB", 1.5 * (1 << 20), true},
		{"1.114GiB", 1.114 * (1 << 30), true},
		{"3kB", 3000, true},
		{"", 0, false},
		{"lots", 0, false},
		{"xMiB", 0, false},
	}
	for _, tt := range tests {
		got, ok := parseSize(tt.in)
		if ok != tt.ok || (ok && got != tt.want) {
			t.Errorf("parseSize(%q) = %v, %v; want %v, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

// summaryJSON is a trimmed k6 summary, in the shape handleSummary writes.
const summaryJSON = `{"metrics": {
	"answers{endpoint:POST /holds,status:201}": {"values": {"count": 195, "rate": 2}},
	"answers{endpoint:POST /holds,status:409}": {"values": {"count": 1601, "rate": 16}},
	"answers{endpoint:POST /holds,status:500}": {"values": {"count": 0, "rate": 0}},
	"answers{endpoint:GET /events/{id},status:200}": {"values": {"count": 500, "rate": 5}},
	"http_req_duration{endpoint:POST /holds}": {"values": {"med": 7826.4, "p(95)": 10294, "p(99)": 10519, "max": 11025}},
	"fans{outcome:bought}": {"values": {"count": 195}},
	"fans{outcome:sold_out}": {"values": {"count": 148}},
	"tickets_bought": {"values": {"count": 299}}
}}`

func TestWriteReport(t *testing.T) {
	var s k6Summary
	if err := json.Unmarshal([]byte(summaryJSON), &s); err != nil {
		t.Fatal(err)
	}
	if got := s.answersByStatus("POST /holds"); len(got) != 2 || got["201"] != 195 || got["409"] != 1601 {
		t.Errorf("answersByStatus = %v, want 201 and 409 only (a zero count is left out)", got)
	}

	var b strings.Builder
	writeReport(&b, reportData{
		scenario: rush, fans: 500, event: eventInfo{Name: "Load Test: The Rush", Tickets: 300}, took: 96 * time.Second,
		summary: s, facts: facts{sold: 299, held: 1, fansWithOrder: 195, orders: 195, activeHolds: 1},
		stats: map[string]*containerStats{"ticketsmaster-loadtest-k6": {samples: 2, cpuSum: 300, cpuPeak: 199, memPeakFormatted: "401.3MiB"}},
	})
	out := b.String()
	for _, want := range []string{
		"The rush: 500 fans",
		"Tickets sold        299 of 300 (held 1, available 0)",
		"Fans with an order  195 (195 orders; 1 holds still active)",
		"195 bought, 148 found it sold out, 0 refused 5 times (taken)",
		"299 tickets bought",
		"POST /holds                           1796      201: 195, 409: 1601",
		fmt.Sprintf("  %-46s %8d %8d %8d %8d", "POST /holds", 7826, 10294, 10519, 11025),
		"k6",
		"150%",
		"199%",
		"401.3MiB",
		"no view: Prometheus wasn't running",
		"ok    the stack settled",
		"PASSED",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the report lacks %q:\n%s", want, out)
		}
	}

	// A problem or an unsettled stack fails the report.
	b.Reset()
	writeReport(&b, reportData{scenario: rush, summary: s, settleErr: errors.New("3 payments still pending"),
		problems: []check.Problem{{Check: check.Checks[0].Name, Count: 1, Examples: []string{"7"}}}})
	out = b.String()
	for _, want := range []string{"FAIL  the stack didn't settle: 3 payments still pending", "FAIL  " + check.Checks[0].Name, "FAILED: the SQL check found 1 problems"} {
		if !strings.Contains(out, want) {
			t.Errorf("the failed report lacks %q:\n%s", want, out)
		}
	}
}

func TestAddStats(t *testing.T) {
	stats := map[string]*containerStats{}
	addStats(stats, "ticketsmaster-loadtest-lt-db-1;310.50%;700MiB / 1GiB\nticketsmaster-redis-1;5.00%;10MiB / 1GiB\nbroken line\n")
	addStats(stats, "ticketsmaster-loadtest-lt-db-1;100.50%;800MiB / 1GiB\nticketsmaster-loadtest-lt-k6;x%;1GiB / 3GiB\n")
	if len(stats) != 1 {
		t.Fatalf("stats = %v, want the stack's one readable container (not the dev one, not a broken line)", stats)
	}
	db := stats["ticketsmaster-loadtest-lt-db-1"]
	if db.samples != 2 || db.cpuSum != 411 || db.cpuPeak != 310.5 || db.memPeakFormatted != "800MiB" {
		t.Errorf("lt-db = %+v", *db)
	}
}

func TestWriteBrowseAndLoginReports(t *testing.T) {
	var s k6Summary
	if err := json.Unmarshal([]byte(`{"metrics": {
		"walks{who:fan}": {"values": {"count": 400}},
		"walks{who:anonymous}": {"values": {"count": 380}},
		"http_req_duration{who:fan}": {"values": {"med": 12, "p(95)": 340}},
		"http_req_duration{who:anonymous}": {"values": {"med": 9, "p(95)": 310}},
		"answers{endpoint:GET /layouts/{id},status:304}": {"values": {"count": 700}},
		"fans{outcome:logged_in}": {"values": {"count": 498}},
		"fans{outcome:gave_up}": {"values": {"count": 2}},
		"answers{endpoint:POST /auth/login,status:429}": {"values": {"count": 31}}
	}}`), &s); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	writeReport(&b, reportData{scenario: browse, fans: 300, took: 165 * time.Second, summary: s, grafana: "http://localhost:3000/d/x?from=1&to=2"})
	out := b.String()
	for _, want := range []string{
		"Browsing: 300 fans (half logged in)",
		"Walks               780 (logged in 400, anonymous 380)",
		"logged in: median 12, p95 340; anonymous: median 9, p95 310",
		"GET /layouts/{id}", "304: 700",
		"Grafana             http://localhost:3000/d/x?from=1&to=2",
		"PASSED",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the browse report lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Tickets sold") {
		t.Errorf("the browse report shows purchase facts:\n%s", out)
	}

	b.Reset()
	writeReport(&b, reportData{scenario: login, fans: 500, summary: s, sessionsMade: 498})
	out = b.String()
	for _, want := range []string{
		"Login: 500 fans within about 10 s",
		"498 logged in and read /me on the other server, 2 gave up on busy answers (3 min), 0 failed",
		"Sessions made       498 during the run",
		"POST /auth/login", "429: 31",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the login report lacks %q:\n%s", want, out)
		}
	}
}
