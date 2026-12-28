package checkout

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace/noop"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/fakepay"
)

// testRefundPolicy: 1 minute after the first try, doubling, at most 4
// minutes; alert after a day.
var testRefundPolicy = RefundPolicy{RetryMin: time.Minute, RetryMax: 4 * time.Minute, AlertAfter: 24 * time.Hour, CallTimeout: 5 * time.Second}

func newTestRefunder(t *testing.T, conn Conn, provider PaymentProvider) *Refunder {
	t.Helper()
	r, err := NewRefunder(NewRepository(conn), provider, testRefundPolicy)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// owed makes a payment whose money is owed back: paid with another amount
// (decision 4 of 2026-12-15), so it succeeded with refund_due_at set. Its
// session is the fake provider's "cs_" + reference.
func owed(t *testing.T, conn Conn, p *Payments, f fixture, name string, ticket int64) (payment Payment, ref string) {
	t.Helper()
	_, _, payment, ref = paying(t, conn, p, f, name, ticket)
	ev := succeeded("owed-"+ref, ref, payment.AmountCents+1)
	if _, err := p.HandleEvent(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if got := readPayment(t, conn, payment.ID); got.Status != paymentSucceeded || !got.RefundDue {
		t.Fatalf("the owed payment: %+v; want succeeded with a refund owed", got)
	}
	return payment, ref
}

// refundState is a payment's refund columns.
type refundState struct {
	Status   string
	Attempts int
	NextIn   *time.Duration // refund_next_at - now(); nil when unset
	FailedAt bool
	Session  *string
}

func readRefund(t *testing.T, conn db.DBTX, paymentID int64) refundState {
	t.Helper()
	var r refundState
	var nextMs *float64
	var failed *time.Time
	err := conn.QueryRow(context.Background(), `
SELECT payment_status, refund_attempts, extract(epoch FROM refund_next_at - now()) * 1000, refund_failed_at, provider_session_id
FROM payments WHERE payment_id = $1`, paymentID).Scan(&r.Status, &r.Attempts, &nextMs, &failed, &r.Session)
	if err != nil {
		t.Fatal(err)
	}
	if nextMs != nil {
		d := time.Duration(*nextMs) * time.Millisecond
		r.NextIn = &d
	}
	r.FailedAt = failed != nil
	return r
}

// dueNow makes a claimed refund due again at once.
func dueNow(t *testing.T, conn Conn, paymentID int64) {
	t.Helper()
	exec(t, conn, `UPDATE payments SET refund_next_at = now() - interval '1 second' WHERE payment_id = $1`, paymentID)
}

// The provider's "refunded" closes the payment at once (decision 3), with
// the webhook's own refundTookMoney: refunded, nothing owed, one attempt
// counted; its session is the one saved from the session request
// (decision 1). The webhook's payment.refunded, arriving second, is an
// ignored duplicate, logged at INFO, not as an impossible event. Nothing is
// claimed again.
func TestRefunderClosesOnTheProvidersAnswer(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	payment, ref := owed(t, tx, p, f, "refund_answer", f.tickets[0])

	logs := captureLogs(t)
	result, err := newTestRefunder(t, tx, provider).RefundDue(ctx)
	if err != nil || result != (RefundResult{Refunded: 1}) {
		t.Fatalf("RefundDue: %+v, %v; want one refunded", result, err)
	}
	if asked := provider.refundsAsked(); len(asked) != 1 || asked[0] != "cs_"+ref {
		t.Errorf("refunds asked %v; want the payment's session cs_%s", asked, ref)
	}
	if got := readRefund(t, tx, payment.ID); got.Status != paymentRefunded || got.Attempts != 1 || got.FailedAt {
		t.Errorf("the payment: %+v; want refunded after one attempt", got)
	}
	if !strings.Contains(logs.String(), `msg="refunds: payment refunded"`) || !strings.Contains(logs.String(), "attempt=1") {
		t.Errorf("logs %q; want the refund logged with its attempt", logs)
	}

	logs.Reset()
	result2, err := p.HandleEvent(ctx, otherEvent("refunded-"+ref, EventPaymentRefunded, ref, payment.AmountCents))
	if err != nil || result2 != EventIgnored {
		t.Fatalf("the webhook second: %v, %v; want ignored", result2, err)
	}
	if got := logs.String(); !strings.Contains(got, "level=INFO") || !strings.Contains(got, "already refunded; ignored") || strings.Contains(got, "level=WARN") {
		t.Errorf("logs %q; want one INFO, already refunded", got)
	}
	if again, err := newTestRefunder(t, tx, provider).RefundDue(ctx); err != nil || again.Any() {
		t.Errorf("a second run: %+v, %v; want nothing claimed", again, err)
	}
}

// The webhook's payment.refunded arriving during the refund call (the
// other order of decision 3): the webhook refunds the payment; the call's
// "refunded" then finds it closed and changes nothing. One refund.
func TestRefunderWebhookDuringTheCall(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	payment, ref := owed(t, tx, p, f, "refund_webhook_first", f.tickets[0])
	var webhook EventResult
	provider.onRefund = func(string) {
		provider.onRefund = nil
		var err error
		if webhook, err = p.HandleEvent(ctx, otherEvent("refunded-"+ref, EventPaymentRefunded, ref, payment.AmountCents)); err != nil {
			t.Error(err)
		}
	}
	logs := captureLogs(t)
	result, err := newTestRefunder(t, tx, provider).RefundDue(ctx)
	if err != nil || result != (RefundResult{Refunded: 1}) {
		t.Fatalf("RefundDue: %+v, %v; want one refunded", result, err)
	}
	if webhook != EventProcessed {
		t.Errorf("the webhook during the call: %v; want processed (it refunded the payment)", webhook)
	}
	if got := readRefund(t, tx, payment.ID); got.Status != paymentRefunded {
		t.Errorf("the payment: %+v; want refunded", got)
	}
	if !strings.Contains(logs.String(), "its webhook had already closed it") {
		t.Errorf("logs %q; want the answer to find it closed", logs)
	}
}

// An answer that isn't "refunded" waits (decision 3): for the webhook and
// the backoff. The attempt is counted, the next try a minute away, and an
// immediate run claims nothing.
func TestRefunderWaitsWhenNotRefunded(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{refundStatus: "paid"}
	p := newTestPayments(t, tx, provider)
	payment, _ := owed(t, tx, p, f, "refund_waits", f.tickets[0])
	r := newTestRefunder(t, tx, provider)
	result, err := r.RefundDue(ctx)
	if err != nil || result != (RefundResult{Waiting: 1}) {
		t.Fatalf("RefundDue: %+v, %v; want one waiting", result, err)
	}
	got := readRefund(t, tx, payment.ID)
	if got.Status != paymentSucceeded || got.Attempts != 1 || got.NextIn == nil || *got.NextIn < 55*time.Second || *got.NextIn > time.Minute {
		t.Errorf("the payment: %+v; want still owed, one attempt, the next in a minute", got)
	}
	if again, err := r.RefundDue(ctx); err != nil || again.Any() {
		t.Errorf("an immediate run: %+v, %v; want nothing claimed (not due)", again, err)
	}
}

// The provider unavailable: the refund waits for its next try (the
// backoff the claim set), WARN.
func TestRefunderProviderUnavailable(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	payment, _ := owed(t, tx, p, f, "refund_down", f.tickets[0])
	provider.refundErr = providerDown
	logs := captureLogs(t)
	result, err := newTestRefunder(t, tx, provider).RefundDue(ctx)
	if err != nil || result != (RefundResult{Unavailable: 1}) {
		t.Fatalf("RefundDue: %+v, %v; want one unavailable", result, err)
	}
	if got := readRefund(t, tx, payment.ID); got.Status != paymentSucceeded || got.Attempts != 1 || got.FailedAt || got.NextIn == nil {
		t.Errorf("the payment: %+v; want still owed, tried again later", got)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "tried again later") {
		t.Errorf("logs %q; want a WARN", logs)
	}
}

// A refusal gives up (decision 4): refund_failed_at, ERROR once, never
// claimed again, even when due. So does a payment with no session to
// refund, without calling the provider.
func TestRefunderGivesUp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, tx Conn, provider *fakeProvider, paymentID int64)
		reason string
		calls  int
	}{
		{name: "refused", setup: func(t *testing.T, tx Conn, provider *fakeProvider, paymentID int64) {
			provider.refundErr = &ProviderRefusedError{Status: 409, Code: "session_not_paid"}
		}, reason: "reason=provider_refused status=409 code=session_not_paid", calls: 1},
		{name: "no session", setup: func(t *testing.T, tx Conn, provider *fakeProvider, paymentID int64) {
			exec(t, tx, `UPDATE payments SET provider_session_id = NULL WHERE payment_id = $1`, paymentID)
		}, reason: "reason=no_provider_session", calls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			ctx := context.Background()
			f := newFixture(t, tx, 1)
			provider := &fakeProvider{}
			p := newTestPayments(t, tx, provider)
			payment, _ := owed(t, tx, p, f, "refund_given_up", f.tickets[0])
			tc.setup(t, tx, provider, payment.ID)
			logs := captureLogs(t)
			r := newTestRefunder(t, tx, provider)
			result, err := r.RefundDue(ctx)
			if err != nil || result != (RefundResult{GivenUp: 1}) {
				t.Fatalf("RefundDue: %+v, %v; want one given up", result, err)
			}
			if got := readRefund(t, tx, payment.ID); got.Status != paymentSucceeded || !got.FailedAt {
				t.Errorf("the payment: %+v; want still owed, given up on", got)
			}
			if got := logs.String(); strings.Count(got, "level=ERROR") != 1 || !strings.Contains(got, tc.reason) {
				t.Errorf("logs %q; want one ERROR with %s", got, tc.reason)
			}
			dueNow(t, tx, payment.ID)
			if again, err := r.RefundDue(ctx); err != nil || again.Any() {
				t.Errorf("a run after giving up: %+v, %v; want nothing claimed", again, err)
			}
			if n := len(provider.refundsAsked()); n != tc.calls {
				t.Errorf("provider asked %d times; want %d", n, tc.calls)
			}
		})
	}
}

// The backoff (decision 3): each claim counts an attempt and pushes the
// next try RetryMin doubling per attempt, at most RetryMax: 1, 2, 4, 4
// minutes.
func TestRefundBackoff(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	payment, _ := owed(t, tx, p, f, "refund_backoff", f.tickets[0])
	repo := NewRepository(tx)
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 4 * time.Minute} {
		claim, ok, err := repo.claimDueRefund(ctx, testRefundPolicy.RetryMin, testRefundPolicy.RetryMax)
		if err != nil || !ok || claim.PaymentID != payment.ID || claim.Attempts != i+1 {
			t.Fatalf("claim %d: %+v, %v, %v; want the payment, attempt %d", i+1, claim, ok, err, i+1)
		}
		got := readRefund(t, tx, payment.ID)
		if got.NextIn == nil || *got.NextIn < want-5*time.Second || *got.NextIn > want {
			t.Errorf("after claim %d the next try is in %v; want %s", i+1, got.NextIn, want)
		}
		if _, ok, _ := repo.claimDueRefund(ctx, testRefundPolicy.RetryMin, testRefundPolicy.RetryMax); ok {
			t.Fatalf("claimed again at once after claim %d; want not due", i+1)
		}
		dueNow(t, tx, payment.ID)
	}
}

// A run stops claiming when its deadline leaves less than one provider
// call and the margin: nothing claimed, nothing pushed back.
func TestRefunderStopsBeforeItsDeadline(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	payment, _ := owed(t, tx, p, f, "refund_deadline", f.tickets[0])
	ctx, cancel := context.WithTimeout(context.Background(), testRefundPolicy.CallTimeout+refundCallMargin-time.Second)
	defer cancel()
	if result, err := newTestRefunder(t, tx, provider).RefundDue(ctx); err != nil || result.Any() {
		t.Errorf("RefundDue: %+v, %v; want nothing tried", result, err)
	}
	if got := readRefund(t, tx, payment.ID); got.Attempts != 0 || got.NextIn != nil {
		t.Errorf("the payment: %+v; want unclaimed", got)
	}
}

// The overdue alert (decision 4, REFUND_ALERT_AFTER): refunds owed longer
// than AlertAfter and those given up on, in one ERROR naming them (a
// refund owed for less long is not named); at most once an hour.
func TestRefunderOverdueAlert(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	old, _ := owed(t, tx, p, f, "refund_old", f.tickets[0])
	gaveUp, _ := owed(t, tx, p, f, "refund_gave_up", f.tickets[1])
	fresh, _ := owed(t, tx, p, f, "refund_fresh", f.tickets[2])
	exec(t, tx, `UPDATE payments SET refund_due_at = now() - interval '25 hours' WHERE payment_id = $1`, old.ID)
	exec(t, tx, `UPDATE payments SET refund_failed_at = now() WHERE payment_id = $1`, gaveUp.ID)
	r := newTestRefunder(t, tx, provider)
	clock := time.Now()
	r.now = func() time.Time { return clock }

	logs := captureLogs(t)
	if err := r.CheckOverdue(ctx); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if !strings.Contains(got, "level=ERROR") || !strings.Contains(got, fmt.Sprint(old.ID)) ||
		!strings.Contains(got, fmt.Sprintf("given_up_ids=[%d]", gaveUp.ID)) || strings.Contains(got, fmt.Sprintf(" %d]", fresh.ID)) {
		t.Errorf("logs %q; want one ERROR naming %d and %d (given up), not %d", got, old.ID, gaveUp.ID, fresh.ID)
	}
	logs.Reset()
	clock = clock.Add(refundAlertEvery - time.Second)
	if err := r.CheckOverdue(ctx); err != nil || logs.Len() != 0 {
		t.Errorf("within the hour: %v, %q; want nothing logged", err, logs)
	}
	clock = clock.Add(time.Second)
	if err := r.CheckOverdue(ctx); err != nil || !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("an hour later: %v, %q; want the ERROR again", err, logs)
	}
}

// NextRefund: due now before the first claim; a minute away after it.
func TestRefunderNextRefund(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{refundStatus: "paid"}
	p := newTestPayments(t, tx, provider)
	owed(t, tx, p, f, "refund_next", f.tickets[0])
	r := newTestRefunder(t, tx, provider)
	if wait, ok, err := r.NextRefund(ctx); err != nil || !ok || wait > 0 {
		t.Errorf("before the first try: %v, %v, %v; want due", wait, ok, err)
	}
	if _, err := r.RefundDue(ctx); err != nil {
		t.Fatal(err)
	}
	// Other refunds in the database (committed by nobody in these tests)
	// would be due sooner; ours is a minute away.
	if wait, ok, err := r.NextRefund(ctx); err != nil || !ok || wait < 55*time.Second || wait > time.Minute {
		t.Errorf("after it: %v, %v, %v; want about a minute", wait, ok, err)
	}
}

func TestNewRefunderPolicy(t *testing.T) {
	repo := NewRepository(nil)
	provider := &fakeProvider{}
	for name, policy := range map[string]RefundPolicy{
		"no min":         {RetryMax: time.Hour, AlertAfter: time.Hour, CallTimeout: time.Second},
		"max under min":  {RetryMin: time.Hour, RetryMax: time.Minute, AlertAfter: time.Hour, CallTimeout: time.Second},
		"no alert":       {RetryMin: time.Minute, RetryMax: time.Hour, CallTimeout: time.Second},
		"no timeout":     {RetryMin: time.Minute, RetryMax: time.Hour, AlertAfter: time.Hour},
		"negative min":   {RetryMin: -time.Minute, RetryMax: time.Hour, AlertAfter: time.Hour, CallTimeout: time.Second},
		"negative alert": {RetryMin: time.Minute, RetryMax: time.Hour, AlertAfter: -time.Hour, CallTimeout: time.Second},
	} {
		if _, err := NewRefunder(repo, provider, policy); err == nil {
			t.Errorf("%s: accepted; want refused", name)
		}
	}
	if _, err := NewRefunder(repo, provider, RefundPolicy{RetryMin: time.Minute, RetryMax: time.Minute, AlertAfter: time.Hour, CallTimeout: time.Second}); err != nil {
		t.Errorf("min = max: %v; want accepted", err)
	}
	if _, err := NewRefunder(nil, provider, testRefundPolicy); err == nil {
		t.Error("no repository: accepted")
	}
	if _, err := NewRefunder(repo, nil, testRefundPolicy); err == nil {
		t.Error("no provider: accepted")
	}
}

// Decision 1: the session's ID is saved from the session request's answer
// even when the page can't be stored (the hold released during the call,
// so the payment failed); a success arriving later (its event without a
// session_id) owes the money back, and the refund still finds the session.
func TestRefundFindsTheSessionOfAPageNeverStored(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	userID, hold := heldFor(t, tx, f, "late_page", f.tickets[0])
	provider := &fakeProvider{}
	provider.onCall = func() {
		provider.onCall = nil
		if err := newTestService(t, tx).ReleaseHold(ctx, userID, hold.ID); err != nil {
			t.Error(err)
		}
	}
	p := newTestPayments(t, tx, provider)
	_, _, err := p.StartPayment(ctx, userID, hold.ID)
	wantCode(t, err, "payment_not_started")
	var paymentID int64
	if err := tx.QueryRow(ctx, `SELECT payment_id FROM payments WHERE hold_id = $1`, hold.ID).Scan(&paymentID); err != nil {
		t.Fatal(err)
	}
	ref := paymentReference(t, tx, paymentID)
	if got := readRefund(t, tx, paymentID); got.Status != paymentFailed || got.Session == nil || *got.Session != "cs_"+ref {
		t.Fatalf("the payment: %+v; want failed, its session cs_%s saved anyway", got, ref)
	}
	if _, err := p.HandleEvent(ctx, succeeded("late-page-paid", ref, 5000)); err != nil {
		t.Fatal(err)
	}
	if got := readPayment(t, tx, paymentID); got.Status != paymentFailed || !got.RefundDue {
		t.Fatalf("after the late success: %+v; want failed, a refund owed", got)
	}
	result, err := newTestRefunder(t, tx, provider).RefundDue(ctx)
	if err != nil || result != (RefundResult{Refunded: 1}) {
		t.Fatalf("RefundDue: %+v, %v; want one refunded", result, err)
	}
	if asked := provider.refundsAsked(); len(asked) != 1 || asked[0] != "cs_"+ref {
		t.Errorf("refunds asked %v; want cs_%s", asked, ref)
	}
	if got := readRefund(t, tx, paymentID); got.Status != paymentRefunded {
		t.Errorf("the payment: %+v; want refunded", got)
	}
}

// Decision 1: a webhook event's session_id is saved while the payment has
// none (its session request's answer lost), and never replaces one saved
// before.
func TestWebhookSavesTheSessionID(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, _, payment, ref := paying(t, tx, p, f, "event_session", f.tickets[0])
	exec(t, tx, `UPDATE payments SET provider_session_id = NULL WHERE payment_id = $1`, payment.ID)
	ev := otherEvent("session-declined", EventPaymentFailed, ref, payment.AmountCents)
	ev.SessionID = "cs_from_event"
	if _, err := p.HandleEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if got := readRefund(t, tx, payment.ID); got.Session == nil || *got.Session != "cs_from_event" {
		t.Errorf("after the event: %+v; want its session saved", got)
	}
	ev2 := succeeded("session-paid", ref, payment.AmountCents)
	ev2.SessionID = "cs_another"
	if _, err := p.HandleEvent(ctx, ev2); err != nil {
		t.Fatal(err)
	}
	if got := readRefund(t, tx, payment.ID); got.Session == nil || *got.Session != "cs_from_event" {
		t.Errorf("after a second event: %+v; want the first session kept", got)
	}
}

// The refunds job end to end against the real fakepay router (in
// process, on the test's transaction): a payment opened through
// HTTPProvider, paid on fakepay, its success unable to become an order
// (the event cancelled meanwhile); the job's refund call refunds the
// fakepay session and closes our payment.
func TestRefunderAgainstFakepay(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	var endpointID int64
	secret := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("s", 32)))
	if err := tx.QueryRow(ctx, `INSERT INTO fakepay.endpoints (url, secret) VALUES ('http://merchant.test/webhook', $1) RETURNING id`, secret).Scan(&endpointID); err != nil {
		t.Fatalf("fakepay's schema (its migrations applied?): %v", err)
	}
	apiKey := strings.Repeat("k", 32)
	srv := httptest.NewServer(fakepay.NewRouter(fakepay.NewService(tx, endpointID, "http://fakepay.test", 10*time.Minute), apiKey, noPing{}, noop.NewTracerProvider()))
	defer srv.Close()
	provider := NewHTTPProvider("fakepay", srv.URL, apiKey, 5*time.Second)

	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, provider)
	_, _, payment, ref := paying(t, tx, p, f, "fakepay_refund", f.tickets[0])
	session := readRefund(t, tx, payment.ID).Session
	if session == nil {
		t.Fatal("no session saved from fakepay's answer")
	}
	resp, err := http.Post(srv.URL+"/sessions/"+*session+"/complete", "application/json", strings.NewReader(`{"outcome":"succeeded"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("complete on fakepay: %v, %v", resp, err)
	}
	_ = resp.Body.Close()
	exec(t, tx, `UPDATE events SET event_status = 'cancelled' WHERE event_id = $1`, f.eventID)
	ev := succeeded("fakepay-paid-"+ref, ref, payment.AmountCents)
	ev.SessionID = *session
	if _, err := p.HandleEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	result, err := newTestRefunder(t, tx, provider).RefundDue(ctx)
	if err != nil || result != (RefundResult{Refunded: 1}) {
		t.Fatalf("RefundDue: %+v, %v; want one refunded", result, err)
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM fakepay.sessions WHERE id = $1`, *session).Scan(&status); err != nil || status != "refunded" {
		t.Errorf("fakepay's session: %q, %v; want refunded", status, err)
	}
	if got := readRefund(t, tx, payment.ID); got.Status != paymentRefunded {
		t.Errorf("our payment: %+v; want refunded", got)
	}
}

// The grace period (build step 5, D9 and D15, the owner's extra tests):
// the session ended less than PAYMENT_EXPIRY_GRACE ago, the payment still
// in progress, so the hold stays: PATCH and DELETE answer 409
// payment_in_progress, POST /holds for the event hold_exists, the worker
// leaves it. After the grace the payment is abandoned: POST /holds fails
// it (its page kept), expires the old hold (WARN) and creates the new one.
func TestGracePeriodKeepsThePayingHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	holds := newTestService(t, tx)
	p := newTestPayments(t, tx, &fakeProvider{})
	userID, hold, payment, _ := paying(t, tx, p, f, "grace", f.tickets[0])
	sessionEnded(t, tx, hold.ID, time.Second)

	_, err := holds.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
	wantCode(t, err, "payment_in_progress")
	wantCode(t, holds.ReleaseHold(ctx, userID, hold.ID), "payment_in_progress")
	_, err = holds.CreateHold(ctx, CreateHoldInput{UserID: userID, EventID: f.eventID, TicketIDs: []int64{f.tickets[1]}})
	wantCode(t, err, "hold_exists")
	if _, expired, err := mustExpirer(NewRepository(tx), nil).expire(ctx, hold.ID); err != nil || expired {
		t.Errorf("the worker within the grace: %v, %v; want the hold left", expired, err)
	}
	if again, created, err := p.StartPayment(ctx, userID, hold.ID); err != nil || created || again.ID != payment.ID {
		t.Errorf("POST /payments within the grace: %+v, %v, %v; want 200, the same payment", again, created, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
		t.Fatalf("the hold within the grace: %s; want active", st)
	}

	sessionEnded(t, tx, hold.ID, testPaymentGrace+time.Second)
	logs := captureLogs(t)
	fresh, err := holds.CreateHold(ctx, CreateHoldInput{UserID: userID, EventID: f.eventID, TicketIDs: []int64{f.tickets[1]}})
	if err != nil || fresh.ID == hold.ID {
		t.Fatalf("POST /holds after the grace: %+v, %v; want a new hold", fresh, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusExpired {
		t.Errorf("the old hold: %s; want expired", st)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentFailed || got.CheckoutURL == nil {
		t.Errorf("the abandoned payment: %+v; want failed, its page kept", got)
	}
	wantAbandonedLogged(t, logs, hold.ID, holdExpired)
}

// After the grace, the other paths fail an abandoned payment too: PATCH
// (the hold past its expiry: 410, expired), DELETE (204, expired) and
// POST /payments (410, expired).
func TestAfterTheGraceTheHoldIsUsableOnEveryPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(ctx context.Context, holds *Service, p *Payments, userID int64, hold Hold, other int64) error
		code string // "" for success
	}{
		{"PATCH", func(ctx context.Context, holds *Service, p *Payments, userID int64, hold Hold, other int64) error {
			_, err := holds.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{other}})
			return err
		}, "hold_expired"},
		{"DELETE", func(ctx context.Context, holds *Service, p *Payments, userID int64, hold Hold, other int64) error {
			return holds.ReleaseHold(ctx, userID, hold.ID)
		}, ""},
		{"POST /payments", func(ctx context.Context, holds *Service, p *Payments, userID int64, hold Hold, other int64) error {
			_, _, err := p.StartPayment(ctx, userID, hold.ID)
			return err
		}, "hold_expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			ctx := context.Background()
			f := newFixture(t, tx, 2)
			p := newTestPayments(t, tx, &fakeProvider{})
			userID, hold, payment, _ := paying(t, tx, p, f, "after_grace", f.tickets[0])
			sessionEnded(t, tx, hold.ID, testPaymentGrace+time.Second)
			logs := captureLogs(t)
			err := tc.call(ctx, newTestService(t, tx), p, userID, hold, f.tickets[1])
			if tc.code == "" && err != nil {
				t.Fatalf("%s: %v; want done", tc.name, err)
			} else if tc.code != "" {
				wantCode(t, err, tc.code)
			}
			if st, _ := holdStatus(t, tx, hold.ID); st != statusExpired {
				t.Errorf("the hold: %s; want expired", st)
			}
			if got := readPayment(t, tx, payment.ID); got.Status != paymentFailed || got.CheckoutURL == nil {
				t.Errorf("the payment: %+v; want failed, its page kept", got)
			}
			if status, _ := ticketState(t, tx, f.tickets[0]); status != "available" {
				t.Errorf("the ticket: %s; want available", status)
			}
			wantAbandonedLogged(t, logs, hold.ID, holdExpired)
		})
	}
}

// A success during the grace (the worker hasn't taken the hold): paid in
// time (paid_at <= expires_at) it converts; paid after the hold's expiry
// the money is owed back (paid_after_hold_expiry), the hold expired and
// its ticket freed (the owner's extra test).
func TestSuccessDuringTheGrace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		paidAgo time.Duration // before now; the session ended 30 s ago
		convert bool
	}{
		{"paid in time", time.Minute, true},
		{"paid after the hold's expiry", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			ctx := context.Background()
			f := newFixture(t, tx, 1)
			p := newTestPayments(t, tx, &fakeProvider{})
			_, hold, payment, ref := paying(t, tx, p, f, "in_grace", f.tickets[0])
			sessionEnded(t, tx, hold.ID, 30*time.Second)
			ev := succeeded("grace-"+ref, ref, payment.AmountCents)
			paid := time.Now().Add(-tc.paidAgo)
			ev.PaidAt = &paid
			logs := captureLogs(t)
			if result, err := p.HandleEvent(ctx, ev); err != nil || result != EventProcessed {
				t.Fatalf("HandleEvent: %v, %v", result, err)
			}
			got := readPayment(t, tx, payment.ID)
			st, _ := holdStatus(t, tx, hold.ID)
			ticket, _ := ticketState(t, tx, f.tickets[0])
			if tc.convert {
				if st != statusConverted || got.Orders != 1 || got.RefundDue || ticket != "sold" {
					t.Errorf("hold %s, payment %+v, ticket %s; want converted", st, got, ticket)
				}
				return
			}
			if st != statusExpired || got.Status != paymentSucceeded || !got.RefundDue || got.Orders != 0 || ticket != "available" {
				t.Errorf("hold %s, payment %+v, ticket %s; want expired, succeeded with a refund owed, the ticket free", st, got, ticket)
			}
			if !strings.Contains(logs.String(), "reason="+refundPaidLate) {
				t.Errorf("logs %q; want reason=%s", logs, refundPaidLate)
			}
		})
	}
}

// The worker doesn't spin on a paying hold (decision 2): past its expiry
// but within the grace, it isn't listed, isn't counted as skipped, and the
// next wake-up is the end of the grace, not now. Past the grace it is due.
// Other active holds of the database are pushed a day out in the test's
// transaction, so only ours decide.
func TestExpirerWaitsForThePaymentsGrace(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	_, hold, _, _ := paying(t, tx, p, f, "no_spin", f.tickets[0])
	exec(t, tx, `UPDATE holds SET expires_at = now() + interval '1 day' WHERE hold_status = 'active' AND hold_id <> $1`, hold.ID)
	sessionEnded(t, tx, hold.ID, 10*time.Second)
	e := mustExpirer(NewRepository(tx), nil)
	result, err := e.ExpireDue(ctx)
	if err != nil || result.Expired != 0 || result.Skipped != 0 || result.Failed != 0 {
		t.Errorf("ExpireDue within the grace: %+v, %v; want nothing listed", result, err)
	}
	wait, ok, err := e.NextExpiry(ctx)
	if want := testPaymentGrace - 10*time.Second; err != nil || !ok || wait < want-5*time.Second || wait > want {
		t.Errorf("NextExpiry within the grace: %v, %v, %v; want about %s (the end of the grace)", wait, ok, err, want)
	}
	sessionEnded(t, tx, hold.ID, testPaymentGrace+time.Second)
	if wait, ok, err := e.NextExpiry(ctx); err != nil || !ok || wait > 0 {
		t.Errorf("NextExpiry past the grace: %v, %v, %v; want due", wait, ok, err)
	}
	if result, err := e.ExpireDue(ctx); err != nil || result.Expired < 1 {
		t.Errorf("ExpireDue past the grace: %+v, %v; want the hold expired", result, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusExpired {
		t.Errorf("the hold: %s; want expired", st)
	}
}

// A 401 or 403 means our key is wrong, not that the refund is impossible
// (build step 5 fixes, item 2; follow-up 2, item 2): the refund stays
// queued with its normal backoff, no refund_failed_at, one ERROR
// (throttled) for both. Once the key is fixed, a refund goes through when
// its backoff is over, like any other.
func TestRefunderUnauthorizedStaysQueued(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			tx := testTx(t)
			ctx := context.Background()
			f := newFixture(t, tx, 2)
			provider := &fakeProvider{}
			p := newTestPayments(t, tx, provider)
			first, _ := owed(t, tx, p, f, "refund_key_a", f.tickets[0])
			second, _ := owed(t, tx, p, f, "refund_key_b", f.tickets[1])
			provider.refundErr = &ProviderRefusedError{Status: status, Code: "invalid_api_key"}

			logs := captureLogs(t)
			r := newTestRefunder(t, tx, provider)
			result, err := r.RefundDue(ctx)
			if err != nil || result != (RefundResult{Unauthorized: 2}) {
				t.Fatalf("RefundDue with a bad key: %+v, %v; want two unauthorized", result, err)
			}
			for _, id := range []int64{first.ID, second.ID} {
				if got := readRefund(t, tx, id); got.Status != paymentSucceeded || got.FailedAt || got.NextIn == nil || *got.NextIn <= 0 {
					t.Errorf("payment %d: %+v; want still owed, not given up, waiting its backoff", id, got)
				}
			}
			if got := logs.String(); strings.Count(got, "level=ERROR") != 1 || !strings.Contains(got, "PAYMENT_PROVIDER_API_KEY") ||
				strings.Contains(got, "given up") {
				t.Errorf("logs %q; want one ERROR (throttled) naming the key, nothing given up", got)
			}

			// The key fixed: only the refund whose backoff is over is tried;
			// the other waits its own.
			provider.refundErr = nil
			dueNow(t, tx, first.ID)
			result, err = r.RefundDue(ctx)
			if err != nil || result != (RefundResult{Refunded: 1}) {
				t.Fatalf("RefundDue with the key fixed: %+v, %v; want the due one refunded", result, err)
			}
			if got := readRefund(t, tx, first.ID); got.Status != paymentRefunded || got.FailedAt {
				t.Errorf("payment %d: %+v; want refunded", first.ID, got)
			}
			if got := readRefund(t, tx, second.ID); got.Status != paymentSucceeded || got.NextIn == nil || *got.NextIn <= 0 {
				t.Errorf("payment %d: %+v; want still waiting its backoff", second.ID, got)
			}
		})
	}
}

// Two workers can't both claim one refund (decision 5, SKIP LOCKED). A
// connection holding the payment's row: another's claim doesn't wait for
// it and doesn't return it. Two claims racing: exactly one returns it.
// (Other refunds owed in the database may be claimed meanwhile; only this
// payment is checked.)
func TestRefundClaimIsExclusive(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 1)
	p := newTestPayments(t, pool, &fakeProvider{})
	payment, _ := owed(t, pool, p, f, "refund_claim", f.tickets[0])
	repo := NewRepository(pool)

	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SELECT 1 FROM payments WHERE payment_id = $1 FOR UPDATE`, payment.ID); err != nil {
		t.Fatal(err)
	}
	quick, cancel := context.WithTimeout(ctx, 2*time.Second)
	for {
		c, ok, err := repo.claimDueRefund(quick, time.Minute, time.Hour)
		if err != nil {
			cancel()
			_ = holder.Rollback(ctx)
			t.Fatalf("a claim while the row is held: %v; want no wait", err)
		}
		if ok && c.PaymentID == payment.ID {
			t.Error("a claim returned the payment another connection holds")
		}
		if !ok || c.PaymentID == payment.ID {
			break
		}
	}
	cancel()
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	for round := range 5 {
		exec(t, pool, `UPDATE payments SET refund_next_at = now() - interval '1 second' WHERE payment_id = $1`, payment.ID)
		start := make(chan struct{})
		got := make(chan bool, 2)
		for range 2 {
			go func() {
				<-start
				claimedIt := false
				for {
					c, ok, err := repo.claimDueRefund(ctx, time.Minute, time.Hour)
					if err != nil {
						t.Error(err)
						break
					}
					if !ok {
						break
					}
					if c.PaymentID == payment.ID {
						claimedIt = true
						break
					}
				}
				got <- claimedIt
			}()
		}
		close(start)
		if n := btoi(<-got) + btoi(<-got); n != 1 {
			t.Fatalf("round %d: the payment claimed %d times; want exactly once", round, n)
		}
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// A refunded payment is never claimed again, even with its refund_next_at
// in the past.
func TestRefundedPaymentNotClaimed(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	payment, _ := owed(t, tx, p, f, "refund_done", f.tickets[0])
	r := newTestRefunder(t, tx, provider)
	if result, err := r.RefundDue(ctx); err != nil || result.Refunded != 1 {
		t.Fatalf("RefundDue: %+v, %v", result, err)
	}
	dueNow(t, tx, payment.ID)
	if c, ok, err := NewRepository(tx).claimDueRefund(ctx, time.Minute, time.Hour); err != nil || (ok && c.PaymentID == payment.ID) {
		t.Errorf("claim after the refund: %+v, %v, %v; want the refunded payment not claimed", c, ok, err)
	}
}

// A call cut by the shutdown (the context cancelled during it) and a call
// failing with a plain error both count as Failed and wait their backoff:
// no refund_failed_at. Only the plain error is logged at ERROR.
func TestRefunderFailedCallWaits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cancel    bool
		wantError bool
	}{
		{name: "cancelled during the call", cancel: true},
		{name: "plain error", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			f := newFixture(t, tx, 1)
			provider := &fakeProvider{}
			p := newTestPayments(t, tx, provider)
			payment, _ := owed(t, tx, p, f, "refund_cut", f.tickets[0])
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				provider.onRefund = func(string) { cancel() }
				provider.refundErr = context.Canceled
			} else {
				provider.refundErr = fmt.Errorf("refund: unreadable answer")
			}
			logs := captureLogs(t)
			result, err := newTestRefunder(t, tx, provider).RefundDue(ctx)
			if result.Failed != 1 || result.GivenUp != 0 || result.Refunded != 0 {
				t.Errorf("RefundDue: %+v; want one failed", result)
			}
			if tc.cancel != (err != nil) {
				t.Errorf("err = %v; want an error only when cancelled", err)
			}
			if got := readRefund(t, tx, payment.ID); got.Status != paymentSucceeded || got.FailedAt || got.NextIn == nil || *got.NextIn <= 0 {
				t.Errorf("the payment: %+v; want still owed, not given up, waiting its backoff", got)
			}
			if hasError := strings.Contains(logs.String(), "level=ERROR"); hasError != tc.wantError {
				t.Errorf("logs %q; ERROR logged %v, want %v", logs, hasError, tc.wantError)
			}
		})
	}
}

// The webhook refunds the payment during the refund call, and the call
// then answers with a refusal (a 4xx): the payment is refunded, not given
// up on, and no "given up" ERROR is logged; the run counts it refunded.
func TestRefunderWebhookDuringARefusedCall(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{refundErr: &ProviderRefusedError{Status: 409, Code: "session_refunded"}}
	p := newTestPayments(t, tx, provider)
	payment, ref := owed(t, tx, p, f, "refund_refused_late", f.tickets[0])
	provider.onRefund = func(string) {
		provider.onRefund = nil
		if _, err := p.HandleEvent(ctx, otherEvent("refunded-"+ref, EventPaymentRefunded, ref, payment.AmountCents)); err != nil {
			t.Error(err)
		}
	}
	logs := captureLogs(t)
	result, err := newTestRefunder(t, tx, provider).RefundDue(ctx)
	if err != nil || result != (RefundResult{Refunded: 1}) {
		t.Fatalf("RefundDue: %+v, %v; want one refunded (by its webhook)", result, err)
	}
	if got := readRefund(t, tx, payment.ID); got.Status != paymentRefunded || got.FailedAt {
		t.Errorf("the payment: %+v; want refunded, not given up on", got)
	}
	if got := logs.String(); strings.Contains(got, "level=ERROR") || strings.Contains(got, "given up") {
		t.Errorf("logs %q; want no ERROR, nothing given up", got)
	}
}

// The provider answers "refunded" but the shutdown cancels the run before
// the answer is saved (build step 5 fixes, item 6): counted as failed, no
// ERROR (the webhook or the next try closes it), the payment still owed.
func TestRefunderShutdownDuringTheSave(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	payment, _ := owed(t, tx, p, f, "refund_save_cut", f.tickets[0])
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	provider.onRefund = func(string) { cancel() } // the call still answers "refunded"
	logs := captureLogs(t)
	result, _ := newTestRefunder(t, tx, provider).RefundDue(ctx)
	if result.Failed != 1 || result.Refunded != 0 {
		t.Errorf("RefundDue: %+v; want one failed", result)
	}
	if got := readRefund(t, tx, payment.ID); got.Status != paymentSucceeded || got.FailedAt {
		t.Errorf("the payment: %+v; want still owed", got)
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("logs %q; want no ERROR on shutdown", logs)
	}
}

// The webhook refunds the payment during a call the provider answers 401
// (follow-up, item 4): no longer owed, so not counted unauthorized:
// refunded, at INFO, no key ERROR.
func TestRefunderWebhookDuringAnUnauthorizedCall(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{refundErr: &ProviderRefusedError{Status: http.StatusUnauthorized, Code: "invalid_api_key"}}
	p := newTestPayments(t, tx, provider)
	payment, ref := owed(t, tx, p, f, "refund_401_late", f.tickets[0])
	provider.onRefund = func(string) {
		provider.onRefund = nil
		if _, err := p.HandleEvent(ctx, otherEvent("refunded-"+ref, EventPaymentRefunded, ref, payment.AmountCents)); err != nil {
			t.Error(err)
		}
	}
	logs := captureLogs(t)
	result, err := newTestRefunder(t, tx, provider).RefundDue(ctx)
	if err != nil || result != (RefundResult{Refunded: 1}) {
		t.Fatalf("RefundDue: %+v, %v; want one refunded (by its webhook)", result, err)
	}
	if got := readRefund(t, tx, payment.ID); got.Status != paymentRefunded {
		t.Errorf("the payment: %+v; want refunded", got)
	}
	if got := logs.String(); strings.Contains(got, "level=ERROR") || !strings.Contains(got, "its webhook had already closed it") {
		t.Errorf("logs %q; want the INFO, no ERROR", got)
	}
}

// close() refunds only a payment that owes money back (follow-up, item 5):
// a succeeded payment that paid for an order, refund_due_at NULL, is an
// error and stays succeeded. One with an order that somehow owes a refund
// is refunded, logged at ERROR (the order and its tickets unchanged).
func TestRefunderCloseNeedsARefundOwed(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	_, hold, payment, ref := paying(t, tx, p, f, "refund_close_order", f.tickets[0])
	if _, err := p.HandleEvent(ctx, succeeded("paid-"+ref, ref, payment.AmountCents)); err != nil {
		t.Fatal(err)
	}
	r := newTestRefunder(t, tx, provider)
	claim := refundClaim{PaymentID: payment.ID, HoldID: hold.ID}
	if closed, err := r.close(ctx, claim); err == nil || closed {
		t.Errorf("close of a payment owing nothing: %v, %v; want an error", closed, err)
	}
	if got := readPayment(t, tx, payment.ID); got.Status != paymentSucceeded {
		t.Errorf("the payment: %+v; want still succeeded", got)
	}

	exec(t, tx, `UPDATE payments SET refund_due_at = now() WHERE payment_id = $1`, payment.ID)
	logs := captureLogs(t)
	if closed, err := r.close(ctx, claim); err != nil || !closed {
		t.Fatalf("close of an order's payment owing a refund: %v, %v; want refunded", closed, err)
	}
	if got := logs.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "has an order") {
		t.Errorf("logs %q; want the ERROR about the order", got)
	}
}
