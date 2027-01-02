package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMakePlan(t *testing.T) {
	ids := make([]int64, 1000)
	for i := range ids {
		ids[i] = int64(101 + i)
	}
	sections := []int64{11, 12, 13}

	for _, expiry := range []bool{false, true} {
		p := makePlan(7, ids, sections, expiry)
		if p.EventID != 7 || p.Expiry != expiry || len(p.Fans) != len(ids) {
			t.Fatalf("plan: event %d, expiry %v, %d fans", p.EventID, p.Expiry, len(p.Fans))
		}
		count := map[string]int{}
		for i, f := range p.Fans {
			count[f.Behaviour]++
			if f.UserID != ids[i] {
				t.Errorf("fan %d is user %d, want %d", i+1, f.UserID, ids[i])
			}
			if f.SectionID != sections[i%len(sections)] {
				t.Errorf("fan %d in section %d, want %d", i+1, f.SectionID, sections[i%len(sections)])
			}
			if f.Tickets < 1 || f.Tickets > 4 {
				t.Errorf("fan %d wants %d tickets", i+1, f.Tickets)
			}
			switch f.Behaviour {
			case failFirst:
				if f.FailFirst < 1 || f.FailFirst > 5 {
					t.Errorf("fan %d: fail_first %d, want 1 to 5", i+1, f.FailFirst)
				}
			case delayed:
				if f.DelaySeconds < 5 || f.DelaySeconds > 15 {
					t.Errorf("fan %d: delay %d s, want 5 to 15", i+1, f.DelaySeconds)
				}
			case late:
				if f.DelaySeconds != 60 {
					t.Errorf("fan %d: late delay %d s, want the grace + 45 = 60", i+1, f.DelaySeconds)
				}
			default:
				if f.FailFirst != 0 || f.DelaySeconds != 0 {
					t.Errorf("fan %d (%s) has knobs %+v", i+1, f.Behaviour, f)
				}
			}
		}
		// Fixed shares by fan number (P2 A): out of 1,000 fans.
		want := map[string]int{normal: 450, doubleTap: 100, sendTwice: 100, failFirst: 100, delayed: 100, declinedThenPaid: 100, resend: 50}
		if expiry {
			want[normal], want[late], want[abandoned] = 350, 50, 50
		}
		for b, n := range want {
			if count[b] != n {
				t.Errorf("expiry %v: %d %s fans, want %d", expiry, count[b], b, n)
			}
		}
		if len(count) != len(want) {
			t.Errorf("expiry %v: behaviours %v, want %v", expiry, count, want)
		}
		// Every fail_first count happens.
		seen := map[int]bool{}
		for _, f := range p.Fans {
			if f.Behaviour == failFirst {
				seen[f.FailFirst] = true
			}
		}
		if len(seen) != 5 {
			t.Errorf("fail_first counts seen %v, want 1 to 5", seen)
		}
	}
	// The same fans, the same plan.
	a, b := makePlan(7, ids, sections, true), makePlan(7, ids, sections, true)
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Error("two plans of the same fans differ")
	}
}

func TestCompare(t *testing.T) {
	bought := fanState{holds: 1, converted: 1, succeeded: 1, orders: 1}
	tests := []struct {
		name      string
		behaviour string
		state     fanState
		want      string // "" = as expected; else a part of the verdict
		noHold    bool
	}{
		{"bought", normal, bought, "", false},
		{"every success kind", resend, bought, "", false},
		{"no hold", doubleTap, fanState{}, "", true},
		{"a hold, nothing paid", normal, fanState{holds: 1}, "converted 0 (want 1)", false},
		{"two orders", sendTwice, fanState{holds: 1, converted: 1, succeeded: 1, orders: 2}, "orders 2 (want 1)", false},
		{"two payments", doubleTap, fanState{holds: 1, converted: 1, succeeded: 2, orders: 1}, "succeeded 2 (want 1)", false},
		{"still pending", failFirst, fanState{holds: 1, pending: 1}, "pending 1 (want 0)", false},
		{"declined then paid", declinedThenPaid, fanState{holds: 1, converted: 1, succeeded: 1, failed: 1, orders: 1}, "", false},
		{"declined, never paid", declinedThenPaid, fanState{holds: 1, failed: 1}, "succeeded 0 (want 1)", false},
		{"late, refunded", late, fanState{holds: 1, ended: 1, refunded: 1, refundOwed: 1}, "", false},
		{"late, owed but not refunded", late, fanState{holds: 1, ended: 1, succeeded: 1, refundOwed: 1}, "refunded 0 (want 1)", false},
		{"late, became an order", late, bought, "orders 1 (want 0)", false},
		{"abandoned", abandoned, fanState{holds: 1, ended: 1, failed: 1}, "", false},
		{"abandoned, hold still active", abandoned, fanState{holds: 1, failed: 1}, "ended 0 (want 1)", false},
		{"an order without a hold", normal, fanState{orders: 1}, "holds 0 (want 1)", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, noHold := compare(tt.behaviour, tt.state)
			if noHold != tt.noHold {
				t.Fatalf("noHold = %v, want %v", noHold, tt.noHold)
			}
			if tt.want == "" && got != "" || tt.want != "" && !strings.Contains(got, tt.want) {
				t.Errorf("compare = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTally(t *testing.T) {
	plan := payPlan{Fans: []planFan{
		{UserID: 1, Behaviour: normal}, {UserID: 2, Behaviour: normal}, {UserID: 3, Behaviour: normal},
		{UserID: 4, Behaviour: late},
	}}
	states := map[int64]fanState{
		1: {holds: 1, converted: 1, succeeded: 1, orders: 1},
		2: {holds: 1, pending: 1},
		// 3: no hold, no row
		4: {holds: 1, ended: 1, refunded: 1, refundOwed: 1},
	}
	got := tally(plan, states)
	if len(got) != 2 || got[0].behaviour != normal || got[1].behaviour != late {
		t.Fatalf("tally = %+v, want normal then late", got)
	}
	n := got[0]
	if n.fans != 3 || n.asExpected != 1 || n.noHold != 1 || len(n.notExpected) != 1 || !strings.HasPrefix(n.notExpected[0], "user 2: ") {
		t.Errorf("normal = %+v", n)
	}
	if l := got[1]; l.fans != 1 || l.asExpected != 1 {
		t.Errorf("late = %+v", l)
	}
}

func TestReadFanIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fans.csv")
	if err := os.WriteFile(path, []byte("user_id,email,cookie\n5,a@x.invalid,c1\n9,b@x.invalid,c2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ids, err := readFanIDs(path, 2)
	if err != nil || len(ids) != 2 || ids[0] != 5 || ids[1] != 9 {
		t.Fatalf("readFanIDs = %v, %v", ids, err)
	}
	if _, err := readFanIDs(path, 3); err == nil {
		t.Error("3 fans from a file of 2: no error")
	}
}

func TestReadAPIKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.env")
	if err := os.WriteFile(path, []byte("# c\r\nA=1\r\nFAKEPAY_API_KEY=k3y\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if k, err := readAPIKey(path); err != nil || k != "k3y" {
		t.Errorf("readAPIKey = %q, %v", k, err)
	}
	if _, err := readAPIKey(filepath.Join("..", "loadtest.env")); err != nil { // the tests run in loadtest/run
		t.Errorf("the stack's own settings: %v", err)
	}
}

func TestWritePayReport(t *testing.T) {
	var s k6Summary
	if err := json.Unmarshal([]byte(`{"metrics": {
		"fans{behaviour:normal,outcome:bought}": {"values": {"count": 2}},
		"fans{behaviour:normal,outcome:no_hold}": {"values": {"count": 1}},
		"answers{endpoint:POST /payments (2nd tap),status:200}": {"values": {"count": 50}}
	}}`), &s); err != nil {
		t.Fatal(err)
	}
	d := reportData{
		scenario: pay, fans: 4, event: eventInfo{Name: "Load Test: The Big Show", Tickets: 50000}, summary: s,
		facts:       facts{sold: 3, fansWithOrder: 2, orders: 2},
		byBehaviour: []behaviourResult{{behaviour: normal, fans: 3, asExpected: 2, noHold: 1}},
		webhooks: webhookFacts{events: map[string]int64{"delivered": 2}, attempts: map[string]int64{"200": 2, "429": 7},
			disabled: true, failingFor: "5m3s"},
		resent: "0 events resent ()",
	}
	var b strings.Builder
	writeReport(&b, d)
	out := b.String()
	for _, want := range []string{
		"Payments under load: 4 fans",
		"production settings",
		"Fans with an order  2 (2 orders; 0 holds still active)",
		"bought 2, no hold 1",
		"POST /payments (2nd tap)",
		"events delivered: 2; delivery attempts 200: 2, 429: 7",
		"endpoint DISABLED, failing for 5m3s",
		"ok    every fan's payments are what its behaviour must leave",
		"PASSED",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the report lacks %q:\n%s", want, out)
		}
	}
	if !d.passed() {
		t.Error("a clean run didn't pass")
	}

	// A fan not as expected fails the run.
	d.byBehaviour[0].notExpected = []string{"user 2: pending 1 (want 0)"}
	b.Reset()
	writeReport(&b, d)
	out = b.String()
	for _, want := range []string{"FAIL  1 fans' payments", "normal, user 2: pending 1 (want 0)", "FAILED: fans' payments"} {
		if !strings.Contains(out, want) {
			t.Errorf("the failed report lacks %q:\n%s", want, out)
		}
	}
	if d.passed() {
		t.Error("a run with an unexpected fan passed")
	}
}
