package fakepay

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	fpdb "github.com/bigmohyy/ticketsmaster-clone/internal/fakepay/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/webhooksig"
)

// merchant is a test webhook receiver: it answers with status (200 unless
// set) and body, after delay, and records each request.
type merchant struct {
	mu       sync.Mutex
	status   int
	body     []byte
	delay    time.Duration
	received []received
	// arrived, when set, is signalled (without blocking) as each send
	// arrives, before the delay: a test cuts a send off at that moment.
	arrived chan struct{}
}

type received struct {
	signature string
	body      []byte
	eventID   string
	eventType string
}

func (m *merchant) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var ev Event
	_ = json.Unmarshal(body, &ev)
	m.mu.Lock()
	m.received = append(m.received, received{r.Header.Get(webhooksig.Header), body, ev.ID, ev.Type})
	status, delay, answer, arrived := m.status, m.delay, m.body, m.arrived
	m.mu.Unlock()
	if arrived != nil {
		select {
		case arrived <- struct{}{}:
		default:
		}
	}
	time.Sleep(delay)
	if status == 0 {
		status = http.StatusOK
	}
	if answer == nil {
		answer = []byte(`{"received":true}`)
	}
	if status == http.StatusFound {
		// Somewhere a client following redirects would get a 200 (the
		// merchant itself): never followed, it stays a failure.
		w.Header().Set("Location", "/elsewhere")
		m.mu.Lock()
		m.status = http.StatusOK
		m.mu.Unlock()
	}
	w.WriteHeader(status)
	_, _ = w.Write(answer)
}

func (m *merchant) got() []received {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]received(nil), m.received...)
}

func (m *merchant) set(status int) {
	m.mu.Lock()
	m.status = status
	m.mu.Unlock()
}

// testPolicy retries for an hour, 1 s then doubling up to 3 s (only the
// computed waits are checked: now() doesn't move in the test's
// transaction; tests move the window's end themselves, or elapse), a 2 s
// timeout, the endpoint disabled after failing for 30 minutes.
var testPolicy = DeliveryPolicy{
	RetryWindow: time.Hour, RetryBase: time.Second, RetryMax: 3 * time.Second, Timeout: 2 * time.Second, DisableAfter: 30 * time.Minute,
}

// defaultPolicy is the production defaults (config.go).
var defaultPolicy = DeliveryPolicy{
	RetryWindow: 10 * time.Minute, RetryBase: time.Second, RetryMax: 2 * time.Minute, Timeout: 10 * time.Second, DisableAfter: 5 * time.Minute,
}

// bounded is a context for a delivery run with a deadline (the review's
// item 11): a bug that keeps an event due ends the run with More set, well
// within the test's time, instead of hanging it. Room for several sends.
func bounded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*testPolicy.Timeout)
	t.Cleanup(cancel)
	return ctx
}

// elapse moves the endpoint's pending events and its failing run by back,
// as if that much time had passed (now() doesn't move inside the test's
// transaction): due times, holds, windows, claims and failing_since.
func elapse(t *testing.T, tx pgx.Tx, endpointID int64, by time.Duration) {
	t.Helper()
	ms := by.Milliseconds()
	exec(t, tx, `UPDATE fakepay.outbox SET next_attempt_at = next_attempt_at - $2::bigint * interval '1 millisecond',
		deliver_until = deliver_until - $2::bigint * interval '1 millisecond',
		held_until = held_until - $2::bigint * interval '1 millisecond',
		claimed_at = claimed_at - $2::bigint * interval '1 millisecond'
		WHERE endpoint_id = $1 AND status = 'pending'`, endpointID, ms)
	exec(t, tx, `UPDATE fakepay.endpoints SET failing_since = failing_since - $2::bigint * interval '1 millisecond' WHERE id = $1`, endpointID, ms)
}

// deliverySetup is a merchant, a service and a deliverer on an endpoint
// sending to it, the jitter fixed at zero (the full wait), the signing
// clock controlled by the test.
func deliverySetup(t *testing.T) (*merchant, *Service, *Deliverer, pgx.Tx, *time.Time) {
	t.Helper()
	m := &merchant{}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	tx := testTx(t)
	s := newTestService(t, tx, srv.URL)
	d := NewDeliverer(tx, s.endpointID, testPolicy)
	clock := time.Now()
	d.now = func() time.Time { return clock }
	d.jitter = func() float64 { return 0 }
	return m, s, d, tx, &clock
}

// paidSession opens a session and completes it with knobs.
func paidSession(t *testing.T, s *Service, reference string, knobs Knobs) Session {
	t.Helper()
	session := openSession(t, s, reference, 12950)
	if _, err := s.CompleteSession(context.Background(), session.ID, OutcomeSucceeded, knobs); err != nil {
		t.Fatal(err)
	}
	return session
}

// deliveries returns the event's recorded attempts: their status codes (0
// for none), errors and kept bodies.
func deliveries(t *testing.T, tx pgx.Tx, eventID string) (codes []int, errs, bodies []string) {
	t.Helper()
	rows, err := tx.Query(context.Background(), `SELECT coalesce(status_code, 0), coalesce(error, ''), coalesce(response_body, '')
		FROM fakepay.deliveries WHERE outbox_id = $1 ORDER BY id`, eventID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var code int32
		var e, body string
		if err := rows.Scan(&code, &e, &body); err != nil {
			t.Fatal(err)
		}
		codes, errs, bodies = append(codes, int(code)), append(errs, e), append(bodies, body)
	}
	return codes, errs, bodies
}

// An event is POSTed as JSON, its body exactly the queued payload, signed
// with the endpoint's secret over "timestamp.body" at send time (the
// merchant verifies it with webhooksig, as our API will); a 2xx delivers
// it, and the attempt is recorded with its status and the merchant's
// answer.
func TestDeliverySignsAndDelivers(t *testing.T) {
	m, s, d, tx, clock := deliverySetup(t)
	session := paidSession(t, s, "pay_ok", Knobs{})
	result, err := d.DeliverDue(bounded(t))
	if err != nil || result.Delivered != 1 {
		t.Fatalf("DeliverDue: %+v, %v; want one delivered", result, err)
	}
	got := m.got()
	ev := events(t, tx, session.ID)[0]
	if len(got) != 1 || got[0].eventID != ev.ID || got[0].eventType != EventSucceeded {
		t.Fatalf("received %+v; want the one event", got)
	}
	key, _ := webhooksig.DecodeSecret(testSecret)
	if err := webhooksig.Verify(key, got[0].signature, got[0].body, *clock, webhooksig.Tolerance); err != nil {
		t.Errorf("the signature doesn't verify: %v", err)
	}
	if ev.Status != "delivered" || ev.Attempts != 1 || ev.Sent != 1 || ev.Claimed {
		t.Errorf("the event after: %+v; want delivered after one attempt, no claim left", ev)
	}
	if codes, _, bodies := deliveries(t, tx, ev.ID); len(codes) != 1 || codes[0] != 200 || bodies[0] != `{"received":true}` {
		t.Errorf("recorded attempts %v %q; want one 200 with the answer", codes, bodies)
	}
	if again, err := d.DeliverDue(bounded(t)); err != nil || again != (DeliveryResult{}) {
		t.Errorf("a second run: %+v, %v; want nothing to send", again, err)
	}
}

// A failure (a non-2xx, a redirect: never followed) is retried after the
// backoff, 1 s then 2 s (the jitter at zero), each attempt signed
// afresh with the same event ID, for as long as the retry window lasts
// (decided in review: a time cutoff, not a number of attempts): a wait
// that would end past the window is cut to the window's end, for a last
// attempt there; a failure at the window's end exhausts the event, never
// sent again.
func TestDeliveryRetriesUntilTheWindowEnds(t *testing.T) {
	m, s, d, tx, clock := deliverySetup(t)
	m.set(http.StatusFound)
	session := paidSession(t, s, "pay_retry", Knobs{})
	if ev := events(t, tx, session.ID)[0]; ev.WindowLeft != testPolicy.RetryWindow {
		t.Fatalf("a new event's window: %s; want %s from now", ev.WindowLeft, testPolicy.RetryWindow)
	}
	step := func(name string, wantStatus string, wantDue time.Duration) {
		t.Helper()
		*clock = clock.Add(time.Minute) // a new signing time
		result, err := d.DeliverDue(bounded(t))
		if err != nil {
			t.Fatal(err)
		}
		ev := events(t, tx, session.ID)[0]
		if ev.Status != wantStatus || (wantStatus == "pending" && (result.Retrying != 1 || ev.DueIn != wantDue)) ||
			(wantStatus == "exhausted" && result.Exhausted != 1) {
			t.Errorf("%s: %+v, the event %+v; want %s, due in %s", name, result, ev, wantStatus, wantDue)
		}
		m.set(http.StatusInternalServerError)
		makeDue(t, tx, s.endpointID)
	}
	step("the first failure", "pending", time.Second)
	step("the second", "pending", 2*time.Second)
	exec(t, tx, `UPDATE fakepay.outbox SET deliver_until = now() + interval '1500 milliseconds' WHERE session_id = $1`, session.ID)
	step("a wait past the window's end", "pending", 1500*time.Millisecond) // 3 s without the cut
	exec(t, tx, `UPDATE fakepay.outbox SET deliver_until = now() WHERE session_id = $1`, session.ID)
	step("the last attempt, at the window's end", "exhausted", 0)

	got := m.got()
	if len(got) != 4 || got[0].eventID != got[3].eventID || got[0].signature == got[1].signature {
		t.Errorf("received %d; want 4 copies of one event, each signed afresh", len(got))
	}
	if codes, _, _ := deliveries(t, tx, events(t, tx, session.ID)[0].ID); len(codes) != 4 || codes[0] != 302 || codes[3] != 500 {
		t.Errorf("recorded %v; want 302, 500, 500, 500", codes)
	}
	if result, _ := d.DeliverDue(bounded(t)); result != (DeliveryResult{}) || len(m.got()) != 4 {
		t.Errorf("after exhaustion: %+v; want nothing sent", result)
	}
}

// The window also stops an event whose attempts are never recorded (a
// worker that dies mid-send, its lease running out again and again): due
// again past its window, claimed before, it is exhausted without being
// sent. Before its window ends, a lapsed lease just makes it due again.
func TestDeliveryWindowStopsUnrecordedAttempts(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	session := paidSession(t, s, "pay_unrecorded", Knobs{})
	if _, err := d.q.ClaimDueEvent(context.Background(), fpdb.ClaimDueEventParams{LeaseMs: 0, EndpointID: s.endpointID}); err != nil {
		t.Fatal(err) // a claim whose worker dies: never recorded
	}
	if ev := events(t, tx, session.ID)[0]; !ev.Claimed {
		t.Fatalf("after the claim: %+v; want claimed", ev)
	}
	exec(t, tx, `UPDATE fakepay.outbox SET deliver_until = now() WHERE session_id = $1`, session.ID)
	result, err := d.DeliverDue(bounded(t))
	if ev := events(t, tx, session.ID)[0]; err != nil || result.Exhausted != 1 || ev.Status != "exhausted" || len(m.got()) != 0 {
		t.Errorf("an unrecorded claim past the window: %+v, %v, the event %+v, %d sent; want exhausted, not sent", result, err, ev, len(m.got()))
	}

	inside := paidSession(t, s, "pay_unrecorded_inside", Knobs{})
	if _, err := d.q.ClaimDueEvent(context.Background(), fpdb.ClaimDueEventParams{LeaseMs: 0, EndpointID: s.endpointID}); err != nil {
		t.Fatal(err)
	}
	if result, err := d.DeliverDue(bounded(t)); err != nil || result.Delivered != 1 || events(t, tx, inside.ID)[0].Status != "delivered" {
		t.Errorf("an unrecorded claim inside the window: %+v, %v; want sent again, delivered", result, err)
	}

	// A claim whose lease is still running isn't the sweep's, even past
	// the window (M41): its worker may be sending right now.
	leased := paidSession(t, s, "pay_unrecorded_leased", Knobs{})
	if _, err := d.q.ClaimDueEvent(context.Background(), fpdb.ClaimDueEventParams{LeaseMs: time.Minute.Milliseconds(), EndpointID: s.endpointID}); err != nil {
		t.Fatal(err)
	}
	exec(t, tx, `UPDATE fakepay.outbox SET deliver_until = now() WHERE session_id = $1`, leased.ID)
	if result, err := d.DeliverDue(bounded(t)); err != nil || result != (DeliveryResult{}) || events(t, tx, leased.ID)[0].Status != "pending" {
		t.Errorf("a leased claim past the window: %+v, %v, the event %+v; want left to its worker", result, err, events(t, tx, leased.ID)[0])
	}
	makeDue(t, tx, s.endpointID) // the lease ran out
	if result, err := d.DeliverDue(bounded(t)); err != nil || result.Exhausted != 1 || events(t, tx, leased.ID)[0].Status != "exhausted" {
		t.Errorf("its lease over: %+v, %v; want exhausted", result, err)
	}
}

// The backoff doubles from RetryBase up to RetryMax (2 minutes by
// default), and jitter only shortens it, by up to 20% (polish round).
func TestBackoff(t *testing.T) {
	d := &Deliverer{policy: DeliveryPolicy{RetryBase: time.Second, RetryMax: 2 * time.Minute}}
	for _, tc := range []struct {
		attempt int
		jitter  float64
		want    time.Duration
	}{
		{1, 0, time.Second}, {2, 0, 2 * time.Second}, {4, 0, 8 * time.Second},
		{7, 0, 64 * time.Second}, {8, 0, 2 * time.Minute}, {30, 0, 2 * time.Minute},
		{1, 0.5, 900 * time.Millisecond}, {1, 0.999999, 800 * time.Millisecond},
		{8, 0.999999, 96 * time.Second},
	} {
		d.jitter = func() float64 { return tc.jitter }
		if got := d.backoff(tc.attempt); got.Round(time.Millisecond) != tc.want {
			t.Errorf("backoff(%d) with jitter %v = %s, want %s", tc.attempt, tc.jitter, got, tc.want)
		}
	}
}

// No wait is ever longer than RetryMax, whatever the attempt and the
// jitter: at the cap a wait is random in [0.8 × RetryMax, RetryMax]. The
// bound DisableAfter ≤ RetryWindow − RetryMax relies on it (polish round).
func TestBackoffNeverExceedsRetryMax(t *testing.T) {
	d := &Deliverer{policy: defaultPolicy}
	for _, j := range []float64{0, 1e-9, 0.25, 0.5, 0.75, 0.999999999} {
		d.jitter = func() float64 { return j }
		for attempt := 1; attempt <= 40; attempt++ {
			got := d.backoff(attempt)
			if got > defaultPolicy.RetryMax || got <= 0 {
				t.Fatalf("backoff(%d) with jitter %v = %s; want in (0, %s]", attempt, j, got, defaultPolicy.RetryMax)
			}
			if attempt >= 8 && got < defaultPolicy.RetryMax*8/10 {
				t.Errorf("backoff(%d) with jitter %v = %s; want at least 0.8 × %s at the cap", attempt, j, got, defaultPolicy.RetryMax)
			}
		}
	}
}

// The endpoint is disabled only once every delivery to it has failed for
// longer than DisableAfter (second review: measured, not a count): a
// success ends a failing run (failing_since cleared); a failure with the
// run older than DisableAfter disables it, reported as a change once (a
// second failure: already disabled, no new report). Its events then wait,
// never sent, until EnableEndpoint.
func TestEndpointDisabledAfterFailingForDisableAfter(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	ctx := bounded(t)
	endpoint := func() (disabled, failing bool) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT disabled, failing_since IS NOT NULL FROM fakepay.endpoints WHERE id = $1`, s.endpointID).
			Scan(&disabled, &failing); err != nil {
			t.Fatal(err)
		}
		return disabled, failing
	}
	m.set(http.StatusServiceUnavailable)
	paidSession(t, s, "pay_a", Knobs{})
	if _, err := d.DeliverDue(ctx); err != nil {
		t.Fatal(err)
	}
	if disabled, failing := endpoint(); disabled || !failing {
		t.Fatalf("after a failure: disabled %v, failing %v; want a failing run, enabled", disabled, failing)
	}
	m.set(http.StatusOK)
	makeDue(t, tx, s.endpointID)
	if _, err := d.DeliverDue(ctx); err != nil {
		t.Fatal(err)
	}
	if disabled, failing := endpoint(); disabled || failing {
		t.Fatalf("after a success: disabled %v, failing %v; want the run ended", disabled, failing)
	}

	m.set(http.StatusServiceUnavailable)
	paidSession(t, s, "pay_b", Knobs{})
	if _, err := d.DeliverDue(ctx); err != nil {
		t.Fatal(err)
	}
	// Failing for exactly DisableAfter is not yet longer than it.
	exec(t, tx, `UPDATE fakepay.endpoints SET failing_since = now() - interval '30 minutes' WHERE id = $1`, s.endpointID)
	makeDue(t, tx, s.endpointID)
	if _, err := d.DeliverDue(ctx); err != nil {
		t.Fatal(err)
	}
	if disabled, _ := endpoint(); disabled {
		t.Fatal("failing for exactly DisableAfter: disabled; want still enabled")
	}
	exec(t, tx, `UPDATE fakepay.endpoints SET failing_since = now() - interval '30 minutes 1 second' WHERE id = $1`, s.endpointID)
	newly, err := d.q.EndpointFailed(ctx, fpdb.EndpointFailedParams{EndpointID: s.endpointID, DisableAfterMs: testPolicy.DisableAfter.Milliseconds()})
	if disabled, _ := endpoint(); err != nil || !newly || !disabled {
		t.Fatalf("failing for longer than DisableAfter: newly %v, disabled %v, %v; want disabled by this failure", newly, disabled, err)
	}
	if again, err := d.q.EndpointFailed(ctx, fpdb.EndpointFailedParams{EndpointID: s.endpointID, DisableAfterMs: testPolicy.DisableAfter.Milliseconds()}); err != nil || again {
		t.Errorf("a failure while disabled: newly %v, %v; want false (reported once)", again, err)
	}

	sent := len(m.got())
	makeDue(t, tx, s.endpointID)
	if result, _ := d.DeliverDue(ctx); result != (DeliveryResult{}) || len(m.got()) != sent {
		t.Errorf("a disabled endpoint: %+v; want nothing sent", result)
	}
	m.set(http.StatusOK)
	if err := s.EnableEndpoint(ctx); err != nil {
		t.Fatal(err)
	}
	if disabled, failing := endpoint(); disabled || failing {
		t.Errorf("after EnableEndpoint: disabled %v, failing %v", disabled, failing)
	}
	if result, err := d.DeliverDue(ctx); err != nil || result.Delivered != 1 {
		t.Errorf("enabled again: %+v, %v; want the waiting event delivered", result, err)
	}
}

// With the defaults (a 10-minute window, disabled after 5 minutes of
// failures, waits from 1 s doubling to 2 min), an endpoint that fails every
// delivery is always disabled, at the first failed retry more than
// DisableAfter after its first failure, while its event is still inside
// its window (time passes by elapse). The review's call 1.
//
// Also with DisableAfter at its bound (RetryWindow − RetryMax, 8 min) and
// the jitter at both ends (the full wait, the shortest): the endpoint is
// still disabled before the event's window ends (polish round).
func TestFailingEndpointIsDisabledAtTheFirstRetryAfterDisableAfter(t *testing.T) {
	for _, tc := range []struct {
		name         string
		disableAfter time.Duration
		jitter       float64
	}{
		{"default, full waits", defaultPolicy.DisableAfter, 0},
		{"default, shortest waits", defaultPolicy.DisableAfter, 0.999999},
		{"at the bound, full waits", defaultPolicy.RetryWindow - defaultPolicy.RetryMax, 0},
		{"at the bound, shortest waits", defaultPolicy.RetryWindow - defaultPolicy.RetryMax, 0.999999},
		{"at the bound, middle waits", defaultPolicy.RetryWindow - defaultPolicy.RetryMax, 0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failUntilDisabled(t, tc.disableAfter, tc.jitter)
		})
	}
}

// failUntilDisabled sends one event to an endpoint failing every delivery,
// with the default waits and the given DisableAfter and jitter, until the
// endpoint is disabled; time passes by elapse.
func failUntilDisabled(t *testing.T, disableAfter time.Duration, jitter float64) {
	t.Helper()
	m, s, d, tx, _ := deliverySetup(t)
	d.policy, s.retryWindow = defaultPolicy, defaultPolicy.RetryWindow
	d.policy.DisableAfter = disableAfter
	d.policy.Timeout = testPolicy.Timeout // the waits are the defaults'; a run's deadline fits the tests'
	d.jitter = func() float64 { return jitter }
	m.set(http.StatusServiceUnavailable)
	session := paidSession(t, s, "pay_disable", Knobs{})
	var elapsed time.Duration
	for attempt := 1; ; attempt++ {
		if attempt > 20 {
			t.Fatal("never disabled")
		}
		result, err := d.DeliverDue(bounded(t))
		if err != nil || result.More || result.Retrying != 1 {
			t.Fatalf("attempt %d: %+v, %v; want one failed attempt", attempt, result, err)
		}
		var disabled bool
		if err := tx.QueryRow(context.Background(), `SELECT disabled FROM fakepay.endpoints WHERE id = $1`, s.endpointID).Scan(&disabled); err != nil {
			t.Fatal(err)
		}
		ev := events(t, tx, session.ID)[0]
		if disabled != (elapsed > disableAfter) {
			t.Fatalf("attempt %d, %s after the first failure: disabled %v; want disabled exactly once past %s",
				attempt, elapsed, disabled, disableAfter)
		}
		if disabled {
			if ev.Status != "pending" || result.Retrying != 1 || elapsed >= defaultPolicy.RetryWindow {
				t.Errorf("disabled at %s: the event %+v, %+v; want it still retrying inside its %s window", elapsed, ev, result, defaultPolicy.RetryWindow)
			}
			return
		}
		if ev.DueIn > defaultPolicy.RetryMax {
			t.Fatalf("attempt %d: the next wait %s; want at most RetryMax %s", attempt, ev.DueIn, defaultPolicy.RetryMax)
		}
		elapse(t, tx, s.endpointID, ev.DueIn)
		elapsed += ev.DueIn
	}
}

// Events that waited on a disabled endpoint past their window are
// exhausted; while the endpoint is disabled, ResendEvent is 409
// endpoint_disabled; enabled, it sends one again (pending, due now, a new
// window, one copy, its attempts, simulated failures and hold reset); a
// pending event can't be resent (409 event_pending), nor one of another
// endpoint or none (404).
func TestResendEvent(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	ctx := bounded(t)
	session := paidSession(t, s, "pay_resend", Knobs{SendTwice: true})
	_, err := s.ResendEvent(ctx, events(t, tx, session.ID)[0].ID)
	wantCode(t, err, "event_pending")

	exec(t, tx, `UPDATE fakepay.endpoints SET disabled = true WHERE id = $1`, s.endpointID)
	exec(t, tx, `UPDATE fakepay.outbox SET deliver_until = now() WHERE session_id = $1`, session.ID)
	if result, err := d.DeliverDue(ctx); err != nil || result.Exhausted != 1 || len(m.got()) != 0 {
		t.Fatalf("past its window on a disabled endpoint: %+v, %v; want exhausted, not sent", result, err)
	}
	id := events(t, tx, session.ID)[0].ID
	_, err = s.ResendEvent(ctx, id)
	wantCode(t, err, "endpoint_disabled")
	if err := s.EnableEndpoint(ctx); err != nil {
		t.Fatal(err)
	}
	// What a resend must reset (M38-M40): attempts made, simulated
	// failures asked for, a hold.
	exec(t, tx, `UPDATE fakepay.outbox SET attempts = 7, fail_first = 5, held_until = now() + interval '1 hour' WHERE id = $1`, id)
	resent, err := s.ResendEvent(ctx, id)
	ev := events(t, tx, session.ID)[0]
	if err != nil || resent.Status != "pending" || resent.Type != EventSucceeded || ev.Status != "pending" || ev.DueIn != 0 ||
		ev.WindowLeft != testPolicy.RetryWindow || ev.Copies != 1 || ev.Attempts != 0 || ev.FailFirst != 0 || ev.Held {
		t.Fatalf("resend: %+v, %v, the event %+v", resent, err, ev)
	}
	if result, err := d.DeliverDue(ctx); err != nil || result.Delivered != 1 || len(m.got()) != 1 || m.got()[0].eventID != id {
		t.Errorf("after the resend: %+v, %v, received %d; want it delivered once", result, err, len(m.got()))
	}
	if _, err := s.ResendEvent(ctx, id); err != nil {
		t.Errorf("a delivered event resent: %v; want allowed", err)
	}
	_, err = s.ResendEvent(ctx, "evt_nope")
	wantCode(t, err, "event_not_found")
	other := NewService(tx, testEndpoint(t, tx, "http://other.test"), "http://fakepay.test", time.Hour)
	_, err = other.ResendEvent(ctx, id)
	wantCode(t, err, "event_not_found")
}

// A merchant slower than the send's timeout is a failed attempt with no
// status code, the error recorded.
func TestDeliveryTimeout(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	m.delay = 300 * time.Millisecond
	d.policy.Timeout = 50 * time.Millisecond
	session := paidSession(t, s, "pay_slow", Knobs{})
	if result, err := d.DeliverDue(bounded(t)); err != nil || result.Retrying != 1 {
		t.Fatalf("DeliverDue: %+v, %v; want one retrying", result, err)
	}
	codes, errs, _ := deliveries(t, tx, events(t, tx, session.ID)[0].ID)
	if len(codes) != 1 || codes[0] != 0 || !strings.Contains(errs[0], "deadline") {
		t.Errorf("recorded %v, %q; want no status and the timeout", codes, errs)
	}
}

// The shutdown (the run's parent cancelled) cutting a send off records
// nothing: the event isn't blamed on the merchant. Its claim is given back
// (second review, call 3): due again now, unclaimed, so after a restart it
// is simply sent, even past its window (an unrecorded claim there would be
// exhausted unsent).
func TestDeliveryCutOffByShutdownRecordsNothing(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	m.delay = time.Second
	session := paidSession(t, s, "pay_shutdown", Knobs{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancelled once the send has reached the merchant, never during a
	// query (a fixed timer could fire while the claim is still being
	// written, under -race load, and pgx then closes the test's
	// connection).
	arrived := make(chan struct{}, 1)
	m.mu.Lock()
	m.arrived = arrived
	m.mu.Unlock()
	go func() {
		select {
		case <-arrived:
			cancel()
		case <-ctx.Done():
		}
	}()
	if _, err := d.DeliverDue(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("DeliverDue cut off: %v; want context.Canceled", err)
	}
	ev := events(t, tx, session.ID)[0]
	if codes, _, _ := deliveries(t, tx, ev.ID); len(codes) != 0 || ev.Attempts != 0 || ev.Status != "pending" || ev.Claimed || ev.DueIn != 0 {
		t.Errorf("after the cut-off: %d recorded, the event %+v; want nothing recorded, pending, unclaimed, due now", len(codes), ev)
	}
	m.mu.Lock()
	m.delay = 0
	m.mu.Unlock()
	exec(t, tx, `UPDATE fakepay.outbox SET deliver_until = now() WHERE id = $1`, ev.ID)
	if result, err := d.DeliverDue(bounded(t)); err != nil || result.Delivered != 1 {
		t.Errorf("after a restart, past its window: %+v, %v; want sent and delivered, not exhausted", result, err)
	}
}

// A send the merchant answered is recorded even when the shutdown comes
// meanwhile (M18), so a delivered event isn't sent again.
func TestDeliveryAnsweredDuringShutdownIsRecorded(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	session := paidSession(t, s, "pay_answered", Knobs{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.afterSend = cancel // the shutdown arrives once the merchant has answered
	if _, err := d.DeliverDue(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("DeliverDue: %v; want it to stop with the shutdown", err)
	}
	ev := events(t, tx, session.ID)[0]
	if codes, _, _ := deliveries(t, tx, ev.ID); len(m.got()) != 1 || len(codes) != 1 || codes[0] != 200 || ev.Status != "delivered" {
		t.Errorf("an answered send during the shutdown: received %d, recorded %v, the event %+v; want one 200, delivered", len(m.got()), codes, ev)
	}
}

// A run's own deadline never cuts a send it claimed (C1): with less than
// one send's timeout left it claims nothing and returns nil, More set (a
// backlog, not a job error); and a deadline reached in a send is a failed
// attempt, recorded (only the parent's cancellation is the shutdown).
func TestDeliveryRunDeadline(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	session := paidSession(t, s, "pay_deadline", Knobs{})
	ctx, cancel := context.WithTimeout(context.Background(), testPolicy.Timeout/2)
	defer cancel()
	result, err := d.DeliverDue(ctx)
	if err != nil || !result.More || len(m.got()) != 0 || events(t, tx, session.ID)[0].Claimed {
		t.Fatalf("less than a send's timeout left: %+v, %v, %d sent; want nothing claimed, More, no error", result, err, len(m.got()))
	}
	// A query cut by the run's deadline: a backlog too, not a job error.
	past, cancelPast := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelPast()
	if result, err := d.DeliverDue(past); err != nil || !result.More {
		t.Errorf("a run past its deadline: %+v, %v; want More, no error", result, err)
	}

	m.delay = 300 * time.Millisecond
	ev := events(t, tx, session.ID)[0]
	claimed, err := d.q.ClaimDueEvent(context.Background(), fpdb.ClaimDueEventParams{LeaseMs: time.Minute.Milliseconds(), EndpointID: s.endpointID})
	if err != nil || claimed.ID != ev.ID {
		t.Fatal(err)
	}
	short, cancelShort := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelShort()
	var r DeliveryResult
	if err := d.attempt(short, claimed, &r); err != nil || r.Retrying != 1 {
		t.Errorf("a send past the run's deadline: %+v, %v; want a failed attempt, recorded", r, err)
	}
	if codes, _, _ := deliveries(t, tx, ev.ID); len(codes) != 1 || codes[0] != 0 {
		t.Errorf("recorded %v; want one attempt with no status", codes)
	}
}

// The delivery job through its real wiring (RunDelivery: jobs.RunScheduled,
// each run RunTimeout long): a merchant answering in 800 ms, slower than
// the old 500 ms run deadline that cut every such send off unrecorded (C1),
// gets the event once, recorded as delivered.
func TestRunDeliveryWithASlowMerchant(t *testing.T) {
	m, s, _, tx, _ := deliverySetup(t)
	// The job's database calls run on the test's transaction: the shutdown
	// must not cancel one (pgx closes a connection whose query is
	// cancelled, and with it the transaction). The sends still see it.
	d := NewDeliverer(uncancelled{tx}, s.endpointID, testPolicy)
	m.delay = 800 * time.Millisecond
	session := paidSession(t, s, "pay_job", Knobs{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { RunDelivery(ctx, d, 50*time.Millisecond); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(m.got()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond) // the answer, its record, and a few more runs
	cancel()
	<-done
	ev := events(t, tx, session.ID)[0]
	codes, _, _ := deliveries(t, tx, ev.ID)
	if len(m.got()) != 1 || ev.Status != "delivered" || len(codes) != 1 || codes[0] != 200 {
		t.Errorf("a slow merchant through the job: received %d, the event %+v, recorded %v; want one send, delivered", len(m.got()), ev, codes)
	}
}

// srvURL returns the endpoint's URL: another endpoint sending to the same
// merchant shows any event of its that is wrongly sent.
func srvURL(t *testing.T, tx pgx.Tx, endpointID int64) string {
	t.Helper()
	var url string
	if err := tx.QueryRow(context.Background(), `SELECT url FROM fakepay.endpoints WHERE id = $1`, endpointID).Scan(&url); err != nil {
		t.Fatal(err)
	}
	return url
}

// uncancelled is a transaction whose calls ignore their context's
// cancellation.
type uncancelled struct{ pgx.Tx }

func (u uncancelled) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return u.Tx.Exec(context.WithoutCancel(ctx), sql, args...)
}

func (u uncancelled) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return u.Tx.Query(context.WithoutCancel(ctx), sql, args...)
}

func (u uncancelled) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return u.Tx.QueryRow(context.WithoutCancel(ctx), sql, args...)
}

func (u uncancelled) Begin(ctx context.Context) (pgx.Tx, error) {
	return u.Tx.Begin(context.WithoutCancel(ctx))
}

// The merchant's answer is stored as text Postgres accepts (the review's
// item 5): gzip bytes, a NUL, a multi-byte character cut at byte 2048.
func TestStorableText(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(strings.Repeat(`{"ok":true}`, 50)))
	_ = zw.Close()
	cut := []byte(strings.Repeat("a", maxResponseBody-1) + "é")[:maxResponseBody] // é's first byte at 2048
	invalidAtEnd := bytes.Repeat([]byte{0xff}, maxResponseBody)
	for name, tc := range map[string]struct {
		in   []byte
		want string // "" when only the properties are checked
	}{
		"plain":                     {[]byte(`{"received":true}`), `{"received":true}`},
		"a NUL":                     {[]byte("a\x00b"), "ab"},
		"a character cut at 2048":   {cut, strings.Repeat("a", maxResponseBody-1)},
		"a whole character at 2048": {[]byte(strings.Repeat("a", maxResponseBody-2) + "é"), strings.Repeat("a", maxResponseBody-2) + "é"},
		// A 4-byte character cut after 3: dropped, not a U+FFFD at the end.
		"an emoji cut at 2048":  {[]byte(strings.Repeat("a", maxResponseBody-3) + "😀")[:maxResponseBody], strings.Repeat("a", maxResponseBody-3)},
		"gzip bytes":            {gz.Bytes(), ""},
		"2 KB of invalid bytes": {invalidAtEnd, ""},
		// Each lone invalid byte becomes a 3-byte U+FFFD: 2 KB grows to
		// 4 KB, cut back to at most 2 KB between characters (M20).
		"invalid bytes between characters": {bytes.Repeat([]byte{0xff, 'a'}, maxResponseBody/2), ""},
	} {
		got := storableText(tc.in)
		if !utf8.ValidString(got) || strings.ContainsRune(got, 0) || len(got) > maxResponseBody || (tc.want != "" && got != tc.want) {
			t.Errorf("%s: %q (%d bytes, valid %v); want %q", name, got, len(got), utf8.ValidString(got), tc.want)
		}
	}
}

// End to end: a merchant answering with gzip bytes and a NUL is recorded
// (Postgres refused such text before, failing the record, so the event was
// sent again and again).
func TestDeliveryStoresABinaryAnswer(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"received":true}`))
	_ = zw.Close()
	m.body = append(gz.Bytes(), 0, 'x')
	session := paidSession(t, s, "pay_gzip", Knobs{})
	if result, err := d.DeliverDue(bounded(t)); err != nil || result.Delivered != 1 {
		t.Fatalf("DeliverDue: %+v, %v; want delivered, its answer recorded", result, err)
	}
	if codes, _, bodies := deliveries(t, tx, events(t, tx, session.ID)[0].ID); len(codes) != 1 || !strings.HasSuffix(bodies[0], "x") {
		t.Errorf("recorded %v %q", codes, bodies)
	}
}

// The knobs (decided 2026-12-14, (d)): send_twice delivers the same event
// (same ID) twice; fail_first_deliveries fails the first n attempts
// without sending them, recorded, the endpoint not blamed; a delayed event
// isn't due before its delay.
func TestDeliveryKnobs(t *testing.T) {
	t.Run("send twice", func(t *testing.T) {
		m, s, d, tx, _ := deliverySetup(t)
		session := paidSession(t, s, "pay_twice", Knobs{SendTwice: true})
		if result, err := d.DeliverDue(bounded(t)); err != nil || result.Delivered != 1 {
			t.Fatalf("DeliverDue: %+v, %v", result, err)
		}
		got := m.got()
		if ev := events(t, tx, session.ID)[0]; len(got) != 2 || got[0].eventID != got[1].eventID || ev.Status != "delivered" || ev.Sent != 2 {
			t.Errorf("received %d, the event %+v; want the same event twice, then delivered", len(got), ev)
		}
	})
	t.Run("fail the first deliveries", func(t *testing.T) {
		m, s, d, tx, _ := deliverySetup(t)
		// Failing for longer than DisableAfter already: one blamed failure
		// would disable the endpoint at once.
		exec(t, tx, `UPDATE fakepay.endpoints SET failing_since = now() - interval '2 hours' WHERE id = $1`, s.endpointID)
		session := paidSession(t, s, "pay_fail_first", Knobs{FailFirst: 2})
		for range 2 {
			if result, err := d.DeliverDue(bounded(t)); err != nil || result.Retrying != 1 {
				t.Fatalf("a simulated failure: %+v, %v", result, err)
			}
			makeDue(t, tx, s.endpointID)
		}
		if len(m.got()) != 0 {
			t.Fatalf("received %d during the simulated failures; want none", len(m.got()))
		}
		if result, err := d.DeliverDue(bounded(t)); err != nil || result.Delivered != 1 || len(m.got()) != 1 {
			t.Errorf("the third attempt: %+v, %v, received %d; want delivered (the endpoint never disabled)", result, err, len(m.got()))
		}
		_, errs, _ := deliveries(t, tx, events(t, tx, session.ID)[0].ID)
		if len(errs) != 3 || !strings.Contains(errs[0], "simulated") || errs[2] != "" {
			t.Errorf("recorded errors %q; want two simulated, then none", errs)
		}
	})
	t.Run("fail first ends in a real send, whatever the settings", func(t *testing.T) {
		// RETRY_BASE=1m, a 10-minute window, five simulated failures asked
		// for: the waits 1, 2, 4 min fit (at 0, 1 and 3 min); the fourth
		// attempt, at 7 min, would wait 8 min, past the window's end, so it
		// sends for real (call 2). Without that, the fifth simulated failure
		// came at the window's end and exhausted the event unsent.
		m, s, d, tx, _ := deliverySetup(t)
		d.policy = DeliveryPolicy{RetryWindow: 10 * time.Minute, RetryBase: time.Minute, RetryMax: time.Hour, Timeout: 2 * time.Second, DisableAfter: 5 * time.Minute}
		s.retryWindow = d.policy.RetryWindow
		session := paidSession(t, s, "pay_fail_first_window", Knobs{FailFirst: 5})
		for range 10 {
			if _, err := d.DeliverDue(bounded(t)); err != nil {
				t.Fatal(err)
			}
			ev := events(t, tx, session.ID)[0]
			if ev.Status != "pending" {
				break
			}
			elapse(t, tx, s.endpointID, ev.DueIn)
		}
		ev := events(t, tx, session.ID)[0]
		_, errs, _ := deliveries(t, tx, ev.ID)
		if ev.Status != "delivered" || len(m.got()) != 1 || len(errs) != 4 || !strings.Contains(errs[2], "simulated") || errs[3] != "" {
			t.Errorf("the event %+v, received %d, recorded errors %q; want three simulated failures, then a real send, delivered", ev, len(m.got()), errs)
		}
	})
	t.Run("a delay", func(t *testing.T) {
		m, s, d, _, _ := deliverySetup(t)
		paidSession(t, s, "pay_delayed", Knobs{WebhookDelay: time.Minute})
		if result, _ := d.DeliverDue(bounded(t)); result != (DeliveryResult{}) || len(m.got()) != 0 {
			t.Errorf("a delayed event: %+v; want nothing sent yet", result)
		}
	})
}

// Out of order: the success event held back is sent only after a later
// event of its session (here the refund) has been delivered, so the
// merchant sees payment.refunded before payment.succeeded.
func TestDeliveryHeldBackGoesOutAfterTheNextEvent(t *testing.T) {
	m, s, d, _, _ := deliverySetup(t)
	session := paidSession(t, s, "pay_held", Knobs{HoldBack: time.Minute})
	if result, _ := d.DeliverDue(bounded(t)); result != (DeliveryResult{}) {
		t.Fatalf("a held-back event alone: %+v; want nothing sent", result)
	}
	if _, err := s.RefundSession(context.Background(), session.ID); err != nil {
		t.Fatal(err)
	}
	if result, err := d.DeliverDue(bounded(t)); err != nil || result.Delivered != 2 {
		t.Fatalf("DeliverDue: %+v, %v; want both delivered", result, err)
	}
	if got := m.got(); len(got) != 2 || got[0].eventType != EventRefunded || got[1].eventType != EventSucceeded {
		t.Errorf("received %+v; want refunded, then succeeded", got)
	}
}

// Nothing stays held forever (decided in review): with no later event, a
// held event is sent once its hold_back_seconds have passed.
func TestDeliveryHeldBackIsSentWhenItsHoldEnds(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	session := paidSession(t, s, "pay_held_alone", Knobs{HoldBack: time.Minute})
	if ev := events(t, tx, session.ID)[0]; !ev.Held || ev.HeldFor != time.Minute || ev.WindowLeft != time.Minute+testPolicy.RetryWindow {
		t.Fatalf("a held event: %+v; want held a minute, its window from then", ev)
	}
	exec(t, tx, `UPDATE fakepay.outbox SET held_until = now() WHERE session_id = $1`, session.ID)
	if result, err := d.DeliverDue(bounded(t)); err != nil || result.Delivered != 1 || len(m.got()) != 1 {
		t.Errorf("its hold over: %+v, %v; want it sent anyway", result, err)
	}
}

// A worker whose lease ran out can't change a settled event (the first
// review's item 8): recording a failure or a delivery on an event that is
// no longer pending changes nothing (no row), so a delivered event never
// goes back to pending, nor gets more copies than asked for.
func TestRecordingOnASettledEventChangesNothing(t *testing.T) {
	_, s, d, tx, _ := deliverySetup(t)
	ctx := bounded(t)
	session := paidSession(t, s, "pay_settled", Knobs{})
	claim, err := d.q.ClaimDueEvent(ctx, fpdb.ClaimDueEventParams{LeaseMs: time.Minute.Milliseconds(), EndpointID: s.endpointID})
	if err != nil {
		t.Fatal(err)
	}
	var r DeliveryResult
	if err := d.record(ctx, claim, okOutcome(), time.Second, true, &r); err != nil || r.Delivered != 1 {
		t.Fatal(r, err)
	}
	if _, err := d.q.EventFailed(ctx, fpdb.EventFailedParams{ID: claim.ID, RetryMs: 1000, ClaimedAt: claim.ClaimedAt}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("EventFailed on a delivered event: %v; want no row", err)
	}
	if _, err := d.q.EventDelivered(ctx, fpdb.EventDeliveredParams{ID: claim.ID, ClaimedAt: claim.ClaimedAt}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("EventDelivered on a delivered event: %v; want no row", err)
	}
	if ev := events(t, tx, session.ID)[0]; ev.Status != "delivered" || ev.Sent != 1 || ev.Attempts != 1 {
		t.Errorf("the event after: %+v; want delivered, one copy, unchanged", ev)
	}

	// A 2xx is still the endpoint's success (call 8): it answered.
	exec(t, tx, `UPDATE fakepay.endpoints SET failing_since = now() - interval '1 minute' WHERE id = $1`, s.endpointID)
	r = DeliveryResult{}
	if err := d.record(ctx, claim, okOutcome(), time.Second, true, &r); err != nil || r != (DeliveryResult{}) {
		t.Errorf("a 2xx recorded on a settled event: %+v, %v; want nothing counted", r, err)
	}
	var failing bool
	if err := tx.QueryRow(ctx, `SELECT failing_since IS NOT NULL FROM fakepay.endpoints WHERE id = $1`, s.endpointID).Scan(&failing); err != nil || failing {
		t.Errorf("after a 2xx on a settled event: failing %v, %v; want the failing run ended", failing, err)
	}
}

// The recording queries match the claim (call 6): a worker stalled past
// its lease, the event claimed again by another, can neither count an
// attempt (failure or delivery) nor clear the other's claim.
func TestRecordingNeedsTheClaim(t *testing.T) {
	_, s, d, tx, _ := deliverySetup(t)
	ctx := bounded(t)
	session := paidSession(t, s, "pay_stale_claim", Knobs{})
	stale, err := d.q.ClaimDueEvent(ctx, fpdb.ClaimDueEventParams{LeaseMs: 0, EndpointID: s.endpointID})
	if err != nil {
		t.Fatal(err)
	}
	// Another worker's claim (now() doesn't move in the test's
	// transaction, so the second claim's time is set by hand).
	exec(t, tx, `UPDATE fakepay.outbox SET claimed_at = now() + interval '1 second', next_attempt_at = now() + interval '1 minute' WHERE id = $1`, stale.ID)
	msg := "a 500 the stalled worker saw"
	for name, out := range map[string]outcome{"a delivery": okOutcome(), "a failure": {err: &msg}} {
		var r DeliveryResult
		if err := d.record(ctx, stale, out, time.Second, true, &r); err != nil || r != (DeliveryResult{}) {
			t.Errorf("%s under a stale claim: %+v, %v; want nothing counted", name, r, err)
		}
		if ev := events(t, tx, session.ID)[0]; ev.Status != "pending" || ev.Attempts != 0 || ev.Sent != 0 || !ev.Claimed || ev.DueIn != time.Minute {
			t.Errorf("%s under a stale claim: the event %+v; want the other claim's, untouched", name, ev)
		}
	}
	d.releaseClaim(ctx, stale)
	if ev := events(t, tx, session.ID)[0]; !ev.Claimed || ev.DueIn != time.Minute {
		t.Errorf("a stale claim released: the event %+v; want the other claim kept", ev)
	}
}

// okOutcome is a 200 answer.
func okOutcome() outcome {
	status, body, ms := int32(200), `{"received":true}`, int32(1)
	return outcome{status: &status, body: &body, duration: &ms}
}

// One claim leases exactly one event, even with several due at the same
// moment; and a run sends every due event. (Found in build step 2: the
// pick, as a FROM subquery, was rescanned per outer row and leased every
// due event while returning one. That plan was the planner's choice on the
// data at hand, so this test catches the old query only when the planner
// picks it.)
func TestClaimLeasesOneEvent(t *testing.T) {
	m, s, d, tx, _ := deliverySetup(t)
	a, b := paidSession(t, s, "pay_tie_a", Knobs{}), paidSession(t, s, "pay_tie_b", Knobs{})
	claimed, err := d.q.ClaimDueEvent(context.Background(), fpdb.ClaimDueEventParams{LeaseMs: time.Minute.Milliseconds(), EndpointID: s.endpointID})
	if err != nil {
		t.Fatal(err)
	}
	leased := 0
	for _, id := range []string{a.ID, b.ID} {
		if ev := events(t, tx, id)[0]; ev.DueIn > 0 {
			leased++
			if ev.ID != claimed.ID {
				t.Errorf("leased %s, but the claim returned %s", ev.ID, claimed.ID)
			}
		}
	}
	if leased != 1 {
		t.Fatalf("%d events leased by one claim; want exactly 1", leased)
	}
	makeDue(t, tx, s.endpointID)
	if result, err := d.DeliverDue(bounded(t)); err != nil || result.Delivered != 2 || len(m.got()) != 2 {
		t.Errorf("a run with two due: %+v, %v, received %d; want both delivered", result, err, len(m.got()))
	}
}

// A deliverer works on its own endpoint's events only (a running fakepay's
// and a test's never touch each other's): another endpoint's due event,
// even one past its window, is neither sent nor exhausted.
func TestDeliveryStaysOnItsEndpoint(t *testing.T) {
	m, _, d, tx, _ := deliverySetup(t)
	other := NewService(tx, testEndpoint(t, tx, srvURL(t, tx, d.endpointID)), "http://fakepay.test", time.Hour)
	due := paidSession(t, other, "pay_other_due", Knobs{}) // due now: the claim's to skip
	stale := paidSession(t, other, "pay_other_stale", Knobs{})
	exec(t, tx, `UPDATE fakepay.outbox SET deliver_until = now(), claimed_at = now() WHERE session_id = $1`, stale.ID) // the sweep's
	if result, err := d.DeliverDue(bounded(t)); err != nil || result != (DeliveryResult{}) || len(m.got()) != 0 {
		t.Errorf("another endpoint's events: %+v, %v, %d sent; want untouched", result, err, len(m.got()))
	}
	for _, id := range []string{due.ID, stale.ID} {
		if ev := events(t, tx, id)[0]; ev.Status != "pending" || ev.Claimed != (id == stale.ID) {
			t.Errorf("another endpoint's event after the run: %+v; want as it was", ev)
		}
	}
}
