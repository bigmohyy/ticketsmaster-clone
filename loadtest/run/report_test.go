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
		k6Peak: "401.3MiB",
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
		"k6's peak memory    401.3MiB",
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
