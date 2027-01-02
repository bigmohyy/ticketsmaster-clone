package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The pay scenario's behaviours (step 4d, P2 A): each fan follows one,
// given by its number in the run, so every run has the same mix and every
// behaviour happens. k6's pay.js acts them out; compare judges the result.
const (
	normal           = "normal"
	doubleTap        = "double_tap"
	sendTwice        = "send_twice"
	failFirst        = "fail_first"
	delayed          = "delayed"
	declinedThenPaid = "declined_then_paid"
	resend           = "resend"
	late             = "late"      // -expiry only
	abandoned        = "abandoned" // -expiry only
)

// behaviours lists them in the order the report shows.
var behaviours = []string{normal, doubleTap, sendTwice, failFirst, delayed, declinedThenPaid, resend, late, abandoned}

// slots gives the behaviour of each fan by (number-1) % 20: normal 45%
// (35% with -expiry), each other 10%, resend, late and abandoned 5%.
var slots = [20]string{
	normal, normal, normal, normal, normal, normal, normal,
	doubleTap, doubleTap, sendTwice, sendTwice, failFirst, failFirst,
	delayed, delayed, declinedThenPaid, declinedThenPaid, resend,
	late, abandoned,
}

// expiryGrace is PAYMENT_EXPIRY_GRACE in loadtest/compose.expiry.yaml; a
// late fan's webhook comes this long plus lateMargin after its page ended
// (less the 5 s it paid early), so the worker has failed the payment first.
const (
	expiryGrace = 15 * time.Second
	lateMargin  = 45 * time.Second
)

// planFan is one fan's part, as pay.js reads it.
type planFan struct {
	UserID       int64  `json:"user_id"`
	Behaviour    string `json:"behaviour"`
	SectionID    int64  `json:"section_id"`
	Tickets      int    `json:"tickets"`
	FailFirst    int    `json:"fail_first,omitempty"`
	DelaySeconds int    `json:"delay_seconds,omitempty"`
}

// payPlan is the file pay.js reads (loadtest/out/pay-plan.json).
type payPlan struct {
	EventID int64     `json:"event_id"`
	Expiry  bool      `json:"expiry"`
	Fans    []planFan `json:"fans"`
}

// makePlan gives each fan its behaviour, section and knobs. userIDs are the
// fans in fans.csv's order; sections the big event's.
func makePlan(eventID int64, userIDs, sections []int64, expiry bool) payPlan {
	p := payPlan{EventID: eventID, Expiry: expiry, Fans: make([]planFan, len(userIDs))}
	for i, id := range userIDs {
		n := i + 1
		f := planFan{
			UserID:    id,
			Behaviour: slots[(n-1)%len(slots)],
			SectionID: sections[i%len(sections)],
			Tickets:   []int{1, 1, 1, 1, 2, 2, 2, 3, 3, 4}[n%10], // 40/30/20/10%
		}
		if !expiry && (f.Behaviour == late || f.Behaviour == abandoned) {
			f.Behaviour = normal
		}
		switch f.Behaviour {
		case failFirst:
			f.FailFirst = 1 + (n/len(slots))%5 // 1 to 5
		case delayed:
			f.DelaySeconds = 5 + n%11 // 5 to 15 s
		case late:
			f.DelaySeconds = int((expiryGrace + lateMargin).Seconds())
		}
		p.Fans[i] = f
	}
	return p
}

// readFanIDs reads the first n user IDs of the generator's fans.csv.
func readFanIDs(path string, n int) ([]int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 64*1024)
	if !sc.Scan() || strings.TrimSpace(sc.Text()) != "user_id,email,cookie" {
		return nil, fmt.Errorf("%s: unexpected header", path)
	}
	ids := make([]int64, 0, n)
	for len(ids) < n && sc.Scan() {
		field, _, _ := strings.Cut(sc.Text(), ",")
		id, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, len(ids)+2, err)
		}
		ids = append(ids, id)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(ids) < n {
		return nil, fmt.Errorf("%s has %d fans, want %d", path, len(ids), n)
	}
	return ids, nil
}

// fanState is what the database says of one fan on the big event.
type fanState struct {
	holds, converted, ended              int64
	succeeded, failed, refunded, pending int64
	refundOwed                           int64 // refund_due_at set
	orders                               int64
}

// compare says how a fan's state differs from what its behaviour must
// leave: "" when as expected. A fan without a hold (refused as taken) did
// nothing to judge: noHold.
func compare(behaviour string, s fanState) (verdict string, noHold bool) {
	if s.holds == 0 && s.succeeded+s.failed+s.refunded+s.pending+s.orders == 0 {
		return "", true
	}
	type want struct{ converted, ended, succeeded, failed, refunded, refundOwed, orders int64 }
	var w want
	switch behaviour {
	case declinedThenPaid:
		w = want{converted: 1, succeeded: 1, failed: 1, orders: 1}
	case late:
		w = want{ended: 1, refunded: 1, refundOwed: 1}
	case abandoned:
		w = want{ended: 1, failed: 1}
	default:
		w = want{converted: 1, succeeded: 1, orders: 1}
	}
	var diffs []string
	check := func(name string, got, want int64) {
		if got != want {
			diffs = append(diffs, fmt.Sprintf("%s %d (want %d)", name, got, want))
		}
	}
	check("holds", s.holds, 1)
	check("converted", s.converted, w.converted)
	check("ended", s.ended, w.ended)
	check("succeeded", s.succeeded, w.succeeded)
	check("failed", s.failed, w.failed)
	check("refunded", s.refunded, w.refunded)
	check("pending", s.pending, 0)
	check("refund owed", s.refundOwed, w.refundOwed)
	check("orders", s.orders, w.orders)
	return strings.Join(diffs, ", "), false
}

// behaviourResult is one row of the report's table by behaviour.
type behaviourResult struct {
	behaviour   string
	fans        int
	noHold      int
	asExpected  int
	notExpected []string // "user N: what differs", sorted
}

// judge reads every planned fan's state and compares it with its behaviour.
func judge(ctx context.Context, pool *pgxpool.Pool, plan payPlan) ([]behaviourResult, error) {
	ids := make([]int64, len(plan.Fans))
	for i, f := range plan.Fans {
		ids[i] = f.UserID
	}
	rows, err := pool.Query(ctx, `SELECT u.user_id,
			count(DISTINCT h.hold_id),
			count(DISTINCT h.hold_id) FILTER (WHERE h.hold_status = 'converted'),
			count(DISTINCT h.hold_id) FILTER (WHERE h.hold_status IN ('expired', 'released')),
			count(DISTINCT p.payment_id) FILTER (WHERE p.payment_status = 'succeeded'),
			count(DISTINCT p.payment_id) FILTER (WHERE p.payment_status = 'failed'),
			count(DISTINCT p.payment_id) FILTER (WHERE p.payment_status = 'refunded'),
			count(DISTINCT p.payment_id) FILTER (WHERE p.payment_status = 'pending'),
			count(DISTINCT p.payment_id) FILTER (WHERE p.refund_due_at IS NOT NULL),
			count(DISTINCT o.order_id)
		FROM unnest($1::bigint[]) AS u (user_id)
		LEFT JOIN holds h ON h.user_id = u.user_id AND h.event_id = $2
		LEFT JOIN payments p ON p.hold_id = h.hold_id
		LEFT JOIN orders o ON o.payment_id = p.payment_id
		GROUP BY u.user_id`, ids, plan.EventID)
	if err != nil {
		return nil, fmt.Errorf("read the fans' payments: %w", err)
	}
	defer rows.Close()
	states := map[int64]fanState{}
	for rows.Next() {
		var id int64
		var s fanState
		if err := rows.Scan(&id, &s.holds, &s.converted, &s.ended, &s.succeeded, &s.failed, &s.refunded, &s.pending, &s.refundOwed, &s.orders); err != nil {
			return nil, err
		}
		states[id] = s
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the fans' payments: %w", err)
	}
	return tally(plan, states), nil
}

// tally compares every fan and groups the verdicts by behaviour, in the
// report's order, leaving out behaviours no fan had.
func tally(plan payPlan, states map[int64]fanState) []behaviourResult {
	by := map[string]*behaviourResult{}
	for _, f := range plan.Fans {
		r := by[f.Behaviour]
		if r == nil {
			r = &behaviourResult{behaviour: f.Behaviour}
			by[f.Behaviour] = r
		}
		r.fans++
		verdict, noHold := compare(f.Behaviour, states[f.UserID])
		switch {
		case noHold:
			r.noHold++
		case verdict == "":
			r.asExpected++
		default:
			r.notExpected = append(r.notExpected, fmt.Sprintf("user %d: %s", f.UserID, verdict))
		}
	}
	var out []behaviourResult
	for _, b := range behaviours {
		if r := by[b]; r != nil {
			sort.Strings(r.notExpected)
			out = append(out, *r)
		}
	}
	return out
}

// resender resends, once each, every delivered payment.succeeded event of
// the resend fans' payments (fakepay's POST /events/{id}/resend, with the
// API key), as a merchant's operator would after an incident. It runs while
// k6 runs, and once more after.
type resender struct {
	pool    *pgxpool.Pool
	fakepay string // fakepay's URL from this machine
	apiKey  string
	fans    []int64
	client  *http.Client

	mu       sync.Mutex
	sent     map[string]bool
	statuses map[int]int // fakepay's answers by status (0: no answer)
}

func newResender(pool *pgxpool.Pool, fakepay, apiKey string, plan payPlan) *resender {
	r := &resender{pool: pool, fakepay: fakepay, apiKey: apiKey, client: &http.Client{Timeout: 10 * time.Second},
		sent: map[string]bool{}, statuses: map[int]int{}}
	for _, f := range plan.Fans {
		if f.Behaviour == resend {
			r.fans = append(r.fans, f.UserID)
		}
	}
	return r
}

// run resends every 2 s until stop is closed, then once more.
func (r *resender) run(ctx context.Context, stop <-chan struct{}) error {
	for {
		if err := r.pass(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stop:
			return r.pass(ctx)
		case <-time.After(2 * time.Second):
		}
	}
}

// pass resends the events delivered since the last pass.
func (r *resender) pass(ctx context.Context) error {
	if len(r.fans) == 0 {
		return nil
	}
	rows, err := r.pool.Query(ctx, `SELECT o.id FROM fakepay.outbox o
		JOIN fakepay.sessions s ON s.id = o.session_id
		JOIN payments p ON p.provider_payment_id = s.reference
		WHERE p.user_id = ANY($1) AND o.event_type = 'payment.succeeded' AND o.status = 'delivered'`, r.fans)
	if err != nil {
		return fmt.Errorf("find events to resend: %w", err)
	}
	var due []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		r.mu.Lock()
		if !r.sent[id] {
			due = append(due, id)
		}
		r.mu.Unlock()
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("find events to resend: %w", err)
	}
	for _, id := range due {
		status := r.send(ctx, id)
		r.mu.Lock()
		r.sent[id] = true
		r.statuses[status]++
		r.mu.Unlock()
	}
	return nil
}

// send asks fakepay to resend one event; returns its status (0: no answer).
func (r *resender) send(ctx context.Context, id string) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.fakepay+"/events/"+id+"/resend", nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+r.apiKey)
	resp, err := r.client.Do(req)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// summary is "N events resent (200: N)".
func (r *resender) summary() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	codes := make([]int, 0, len(r.statuses))
	for c := range r.statuses {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	var parts []string
	for _, c := range codes {
		parts = append(parts, fmt.Sprintf("%d: %d", c, r.statuses[c]))
	}
	return fmt.Sprintf("%d events resent (%s)", len(r.sent), strings.Join(parts, ", "))
}

// webhookFacts are fakepay's side of the webhooks after the run: the
// numbers a disabled endpoint would be reported with.
type webhookFacts struct {
	events     map[string]int64 // outbox rows by status
	attempts   map[string]int64 // delivery attempts by answer ("200", "429", "error")
	disabled   bool
	failingFor string // since failing_since, "" when not failing
}

func readWebhookFacts(ctx context.Context, pool *pgxpool.Pool) (webhookFacts, error) {
	f := webhookFacts{events: map[string]int64{}, attempts: map[string]int64{}}
	for _, q := range []struct {
		sql  string
		into map[string]int64
	}{
		{`SELECT status, count(*) FROM fakepay.outbox GROUP BY status`, f.events},
		{`SELECT coalesce(status_code::text, 'error'), count(*) FROM fakepay.deliveries GROUP BY 1`, f.attempts},
	} {
		rows, err := pool.Query(ctx, q.sql)
		if err != nil {
			return f, fmt.Errorf("read fakepay's webhooks: %w", err)
		}
		for rows.Next() {
			var k string
			var n int64
			if err := rows.Scan(&k, &n); err != nil {
				rows.Close()
				return f, err
			}
			q.into[k] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return f, err
		}
	}
	var secs *float64
	if err := pool.QueryRow(ctx, `SELECT disabled, extract(epoch FROM now() - failing_since)::float8
		FROM fakepay.endpoints ORDER BY id LIMIT 1`).Scan(&f.disabled, &secs); err != nil {
		return f, fmt.Errorf("read fakepay's endpoint: %w", err)
	}
	if secs != nil {
		f.failingFor = time.Duration(*secs * float64(time.Second)).Round(time.Second).String()
	}
	return f, nil
}

// readAPIKey reads FAKEPAY_API_KEY from the stack's settings file.
func readAPIKey(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "FAKEPAY_API_KEY="); ok {
			return v, nil
		}
	}
	return "", fmt.Errorf("%s has no FAKEPAY_API_KEY", path)
}

// writePlan writes the plan where k6 reads it.
func writePlan(path string, p payPlan) error {
	b, err := json.MarshalIndent(p, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}
