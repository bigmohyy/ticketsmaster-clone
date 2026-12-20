package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// fakeProvider is the in-memory PaymentProvider of the unit tests (D1):
// one session per reference, as fakepay does; err, when set, is every
// call's answer; onCall runs at the start of each call.
type fakeProvider struct {
	mu       sync.Mutex
	err      error
	onCall   func()
	calls    []ProviderSessionInput
	sessions map[string]ProviderSession

	// Refunds: refundErr fails every refund call; refundStatus is the
	// answer's status ("" → refunded); onRefund runs before each call.
	refundErr    error
	refundStatus string
	onRefund     func(sessionID string)
	refunds      []string // the session IDs asked
}

func (p *fakeProvider) RefundSession(_ context.Context, sessionID string) (ProviderRefund, error) {
	if p.onRefund != nil {
		p.onRefund(sessionID)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refunds = append(p.refunds, sessionID)
	if p.refundErr != nil {
		return ProviderRefund{}, p.refundErr
	}
	if p.refundStatus != "" {
		return ProviderRefund{Status: p.refundStatus}, nil
	}
	return ProviderRefund{Status: ProviderRefunded}, nil
}

func (p *fakeProvider) refundsAsked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.refunds...)
}

func (p *fakeProvider) Name() string { return "fakepay" }

func (p *fakeProvider) CreateSession(_ context.Context, in ProviderSessionInput) (ProviderSession, error) {
	if p.onCall != nil {
		p.onCall()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, in)
	if p.err != nil {
		return ProviderSession{}, p.err
	}
	if p.sessions == nil {
		p.sessions = map[string]ProviderSession{}
	}
	s, ok := p.sessions[in.Reference]
	if !ok {
		s = ProviderSession{ID: "cs_" + in.Reference, URL: "https://pay.test/sessions/cs_" + in.Reference, ExpiresAt: in.ExpiresAt}
		p.sessions[in.Reference] = s
	}
	return s, nil
}

func (p *fakeProvider) setErr(err error) {
	p.mu.Lock()
	p.err = err
	p.mu.Unlock()
}

func (p *fakeProvider) callsMade() []ProviderSessionInput {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ProviderSessionInput(nil), p.calls...)
}

// testPaymentPolicy extends a hold to 15 minutes from now (longer than
// the tests' 10-minute holds, so the extension shows), capped at 30
// minutes from its creation, 3 attempts, 6 payment rows.
var testPaymentPolicy = PaymentPolicy{HoldExtension: 15 * time.Minute, HoldMaxLifetime: 30 * time.Minute, MaxAttemptsPerHold: 3, MaxRowsPerHold: 6, ExpiryGrace: testPaymentGrace}

// testPaymentGrace is the tests' PAYMENT_EXPIRY_GRACE.
const testPaymentGrace = 2 * time.Minute

// mustExpirer is NewExpirer with the tests' grace.
func mustExpirer(repo *Repository, seats SeatCache) *Expirer {
	e, err := NewExpirer(repo, seats, testPaymentGrace)
	if err != nil {
		panic(err)
	}
	return e
}

func newTestPayments(t *testing.T, conn Conn, provider PaymentProvider) *Payments {
	t.Helper()
	p, err := NewPayments(NewRepository(conn), provider, nil, testPaymentPolicy)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// heldFor makes a fan and a hold of tickets for them.
func heldFor(t *testing.T, conn Conn, f fixture, name string, tickets ...int64) (userID int64, hold Hold) {
	t.Helper()
	userID = f.user(t, conn, name)
	hold, err := newTestService(t, conn).CreateHold(context.Background(), CreateHoldInput{UserID: userID, EventID: f.eventID, TicketIDs: tickets})
	if err != nil {
		t.Fatalf("CreateHold: %v", err)
	}
	return userID, hold
}

// holdExpiresIn is the hold's expires_at - now(), by Postgres's clock.
func holdExpiresIn(t *testing.T, conn db.DBTX, holdID int64) time.Duration {
	t.Helper()
	var ms float64
	if err := conn.QueryRow(context.Background(), `SELECT extract(epoch FROM expires_at - now()) * 1000 FROM holds WHERE hold_id = $1`, holdID).Scan(&ms); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ms * float64(time.Millisecond)).Round(time.Millisecond)
}

// Starting a payment (5.0, D5, D6): a pending payment of the hold's held
// prices, a new pay_ reference sent to the provider as its idempotency
// key, the hold extended to now + the extension and the session ending
// with it, the checkout URL stored. A repeat returns the same payment
// without calling the provider again (D7).
func TestStartPayment(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	userID, hold := heldFor(t, tx, f, "payer", f.tickets[0], f.tickets[1])
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)

	payment, created, err := p.StartPayment(ctx, userID, hold.ID)
	if err != nil || !created {
		t.Fatalf("StartPayment: %+v, created %v, %v", payment, created, err)
	}
	if payment.Status != "pending" || payment.AmountCents != 10000 || payment.Currency != "USD" || payment.HoldID != hold.ID ||
		payment.CheckoutURL == nil || payment.ExpiresAt == nil {
		t.Fatalf("the payment: %+v; want pending, $100.00, its checkout URL and expiry", payment)
	}
	if in := holdExpiresIn(t, tx, hold.ID); in != 15*time.Minute {
		t.Errorf("the hold expires in %s; want extended to 15m from now", in)
	}
	calls := provider.callsMade()
	if len(calls) != 1 || !strings.HasPrefix(calls[0].Reference, "pay_") || len(calls[0].Reference) != 4+26 ||
		calls[0].AmountCents != 10000 || calls[0].Currency != "USD" || !calls[0].ExpiresAt.Equal(*payment.ExpiresAt) {
		t.Fatalf("provider calls %+v; want one, a pay_ reference, $100.00, ending with the hold", calls)
	}
	var stored struct {
		ref, url string
		expiry   bool
	}
	if err := tx.QueryRow(ctx, `SELECT p.provider_payment_id, p.checkout_url, p.session_expires_at = h.expires_at
		FROM payments p JOIN holds h USING (hold_id) WHERE p.payment_id = $1`, payment.ID).Scan(&stored.ref, &stored.url, &stored.expiry); err != nil {
		t.Fatal(err)
	}
	if stored.ref != calls[0].Reference || stored.url != *payment.CheckoutURL || !stored.expiry {
		t.Errorf("stored %+v; want the reference sent, the URL, the session ending with the hold", stored)
	}

	again, created, err := p.StartPayment(ctx, userID, hold.ID)
	if err != nil || created || again.ID != payment.ID || *again.CheckoutURL != *payment.CheckoutURL || len(provider.callsMade()) != 1 {
		t.Errorf("a repeat: %+v, created %v, %v, %d calls; want the same payment, the provider not called again", again, created, err, len(provider.callsMade()))
	}

	got, err := p.GetPayment(ctx, userID, payment.ID)
	if err != nil || got.ID != payment.ID || got.Status != "pending" || got.AmountCents != 10000 {
		t.Errorf("GetPayment: %+v, %v", got, err)
	}
	other := f.user(t, tx, "other")
	_, err = p.GetPayment(ctx, other, payment.ID)
	wantCode(t, err, "payment_not_found")
}

// The extension (D6) never goes past created_at + HOLD_MAX_LIFETIME, and
// never shortens a hold that already lasts longer.
func TestStartPaymentExtension(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	p := newTestPayments(t, tx, &fakeProvider{})

	capped, hold := heldFor(t, tx, f, "capped", f.tickets[0])
	exec(t, tx, `UPDATE holds SET created_at = now() - interval '28 minutes', expires_at = now() + interval '1 minute' WHERE hold_id = $1`, hold.ID)
	if _, _, err := p.StartPayment(ctx, capped, hold.ID); err != nil {
		t.Fatal(err)
	}
	if in := holdExpiresIn(t, tx, hold.ID); in != 2*time.Minute {
		t.Errorf("a hold made 28 minutes ago expires in %s; want extended only to 2m (its 30 minutes)", in)
	}

	longer, hold2 := heldFor(t, tx, f, "longer", f.tickets[1])
	exec(t, tx, `UPDATE holds SET expires_at = now() + interval '20 minutes' WHERE hold_id = $1`, hold2.ID)
	payment, _, err := p.StartPayment(ctx, longer, hold2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if in := holdExpiresIn(t, tx, hold2.ID); in != 20*time.Minute || payment.ExpiresAt == nil {
		t.Errorf("a hold lasting 20 more minutes expires in %s; want kept at 20m", in)
	}
}

// What StartPayment refuses, under the hold's lock (5.1, D7): another
// fan's hold (404), an ended or past-expiry one (410, the extension racing
// an expiry loses), a cancelled event (409), and a hold whose attempts are
// used up (409). After a failed payment a new one may start. The sale
// window isn't checked again: a hold made inside it is paid after it.
func TestStartPaymentRefusals(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 6)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)

	owner, hold := heldFor(t, tx, f, "owner", f.tickets[0])
	stranger := f.user(t, tx, "stranger")
	_, _, err := p.StartPayment(ctx, stranger, hold.ID)
	wantCode(t, err, "hold_not_found")
	_, _, err = p.StartPayment(ctx, owner, hold.ID+1_000_000)
	wantCode(t, err, "hold_not_found")

	released, rh := heldFor(t, tx, f, "released", f.tickets[1])
	if err := newTestService(t, tx).ReleaseHold(ctx, released, rh.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err = p.StartPayment(ctx, released, rh.ID)
	wantCode(t, err, "hold_released")

	late, lh := heldFor(t, tx, f, "late", f.tickets[2])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, lh.ID)
	_, _, err = p.StartPayment(ctx, late, lh.ID)
	wantCode(t, err, "hold_expired")
	if in := holdExpiresIn(t, tx, lh.ID); in != -time.Second {
		t.Errorf("a past-expiry hold expires in %s after the refusal; want not extended", in)
	}

	tries, th := heldFor(t, tx, f, "tries", f.tickets[4])
	for i := range testPaymentPolicy.MaxAttemptsPerHold {
		if _, created, err := p.StartPayment(ctx, tries, th.ID); err != nil || !created {
			t.Fatalf("attempt %d: created %v, %v; want a new payment after the failed one", i+1, created, err)
		}
		exec(t, tx, `UPDATE payments SET payment_status = 'failed' WHERE hold_id = $1`, th.ID)
	}
	_, _, err = p.StartPayment(ctx, tries, th.ID)
	wantCode(t, err, "payment_attempts_exhausted")

	// The window closed after the hold was made: still paid for.
	afterWindow, ah := heldFor(t, tx, f, "after_window", f.tickets[3])
	exec(t, tx, `UPDATE release_windows SET ends_at = now() - interval '1 second', starts_at = now() - interval '2 hours' WHERE release_id = $1`, f.releaseID)
	if _, created, err := p.StartPayment(ctx, afterWindow, ah.ID); err != nil || !created {
		t.Errorf("a hold whose window has closed: created %v, %v; want paid for (5.1)", created, err)
	}

	exec(t, tx, `UPDATE events SET event_status = 'cancelled' WHERE event_id = $1`, f.eventID)
	_, _, err = p.StartPayment(ctx, owner, hold.ID)
	wantCode(t, err, "event_cancelled")
	if n := len(provider.callsMade()); n != 4 {
		t.Errorf("%d provider calls; want 4 (one per payment started, none for a refusal)", n)
	}
}

// A provider that can't be reached (D14): 503 payment_provider_unavailable
// with Retry-After; the payment stays pending with its reference and no
// URL, and the retry calls the provider again with the same reference,
// returning the same payment. An error that is neither unavailable nor a
// refusal (an unreadable answer) is ours: a 500.
func TestStartPaymentProviderDown(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	provider := &fakeProvider{err: errors.Join(ErrProviderUnavailable, errors.New("connection refused"))}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "down", f.tickets[0])

	_, _, err := p.StartPayment(ctx, userID, hold.ID)
	if e := wantCode(t, err, "payment_provider_unavailable"); e.Kind != apperr.KindUnavailable || e.RetryAfter != providerRetryAfter {
		t.Errorf("the answer: kind %v, Retry-After %s; want unavailable (503), %s", e.Kind, e.RetryAfter, providerRetryAfter)
	}
	var status string
	var url *string
	if err := tx.QueryRow(ctx, `SELECT payment_status, checkout_url FROM payments WHERE hold_id = $1`, hold.ID).Scan(&status, &url); err != nil || status != "pending" || url != nil {
		t.Fatalf("after the outage: %s, %v, %v; want one pending payment without a URL", status, url, err)
	}

	provider.setErr(nil)
	payment, created, err := p.StartPayment(ctx, userID, hold.ID)
	calls := provider.callsMade()
	if err != nil || created || payment.CheckoutURL == nil || len(calls) != 2 || calls[0].Reference != calls[1].Reference {
		t.Errorf("the retry: %+v, created %v, %v, calls %+v; want the same payment, the same reference, its URL", payment, created, err, calls)
	}

	provider.setErr(errors.New("payment provider: an unreadable session (status 200)"))
	other, oh := heldFor(t, tx, f, "unreadable", f.tickets[1])
	_, _, err = p.StartPayment(ctx, other, oh.ID)
	if _, isAppErr := apperr.As(err); err == nil || isAppErr {
		t.Errorf("an unreadable answer: %v; want an internal error (a 500), not an API answer", err)
	}
}

// A provider refusing the session (third review, call 1a; a 4xx: a bad
// key, a session ending too soon): the payment fails, not counted as an
// attempt (it never had a page); 409 payment_not_started; the hold is
// usable again: PATCH works, and a new payment may start.
func TestStartPaymentRefusedSession(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	provider := &fakeProvider{err: &ProviderRefusedError{Status: 400, Code: "invalid_fields"}}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "refused", f.tickets[0])

	logs := captureLogs(t)
	_, _, err := p.StartPayment(ctx, userID, hold.ID)
	if e := wantCode(t, err, "payment_not_started"); e.Kind != apperr.KindConflict || !strings.Contains(e.Message, "may have been extended") {
		t.Errorf("kind %v, %q; want a conflict (409) saying the hold may have been extended", e.Kind, e.Message)
	}
	if got := logs.String(); !strings.Contains(got, "the payment failed") || !strings.Contains(got, "code=invalid_fields") {
		t.Errorf("logs %q; want the refusal, the payment failed", got)
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT payment_status FROM payments WHERE hold_id = $1`, hold.ID).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("the refused payment: %s, %v; want failed", status, err)
	}
	if _, err := newTestService(t, tx).UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}}); err != nil {
		t.Errorf("PATCH after the refusal: %v; want the hold usable", err)
	}
	provider.setErr(nil)
	payment, created, err := p.StartPayment(ctx, userID, hold.ID)
	if err != nil || !created || payment.CheckoutURL == nil || payment.AmountCents != 10000 {
		t.Errorf("paying again: %+v, created %v, %v; want a new payment for both tickets", payment, created, err)
	}
	var payments, attempts int
	if err := tx.QueryRow(ctx, `SELECT count(*), count(checkout_url) FROM payments WHERE hold_id = $1`, hold.ID).Scan(&payments, &attempts); err != nil || payments != 2 || attempts != 1 {
		t.Errorf("%d payments, %d with a page, %v; want 2 and 1: the refusal is kept, failed, but isn't an attempt", payments, attempts, err)
	}
}

// Payments failed before they had a page don't count toward
// PAYMENT_MAX_ATTEMPTS_PER_HOLD (review of build step 3, item 1): more
// than the limit of them, failed by PATCH while the provider was down or
// refused by the provider, and POST /payments still starts a payment.
func TestUnstartedPaymentsAreNotAttempts(t *testing.T) {
	ctx := context.Background()
	over := testPaymentPolicy.MaxAttemptsPerHold + 1
	t.Run("failed by PATCH", func(t *testing.T) {
		tx := testTx(t)
		f := newFixture(t, tx, 2)
		userID, hold := heldFor(t, tx, f, "patched", f.tickets[0])
		down := newTestPayments(t, tx, &fakeProvider{err: errors.Join(ErrProviderUnavailable, errors.New("connection refused"))})
		holds := newTestService(t, tx)
		for i := range over {
			_, _, err := down.StartPayment(ctx, userID, hold.ID)
			wantCode(t, err, "payment_provider_unavailable")
			change := UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}}
			if i%2 == 1 {
				change = UpdateHoldInput{UserID: userID, HoldID: hold.ID, Remove: []int64{f.tickets[1]}}
			}
			if _, err := holds.UpdateHold(ctx, change); err != nil {
				t.Fatalf("PATCH %d: %v; want allowed, the unstarted payment failed", i+1, err)
			}
		}
		var failed int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM payments WHERE hold_id = $1 AND payment_status = 'failed' AND checkout_url IS NULL`, hold.ID).Scan(&failed); err != nil || failed != over {
			t.Fatalf("%d payments failed without a page, %v; want %d", failed, err, over)
		}
		if payment, created, err := newTestPayments(t, tx, &fakeProvider{}).StartPayment(ctx, userID, hold.ID); err != nil || !created || payment.CheckoutURL == nil {
			t.Errorf("POST /payments after %d unstarted payments: %+v, created %v, %v; want a new payment with its page", over, payment, created, err)
		}
	})
	t.Run("refused by the provider", func(t *testing.T) {
		tx := testTx(t)
		f := newFixture(t, tx, 1)
		userID, hold := heldFor(t, tx, f, "refused_often", f.tickets[0])
		provider := &fakeProvider{err: &ProviderRefusedError{Status: 400, Code: "invalid_fields"}}
		p := newTestPayments(t, tx, provider)
		for range over {
			_, _, err := p.StartPayment(ctx, userID, hold.ID)
			wantCode(t, err, "payment_not_started")
		}
		provider.setErr(nil)
		if _, created, err := p.StartPayment(ctx, userID, hold.ID); err != nil || !created {
			t.Errorf("POST /payments after %d refusals: created %v, %v; want a new payment", over, created, err)
		}
	})
}

// A refusal for a payment whose page another call stored meanwhile: the
// payment is in progress; it isn't failed, and the stored page is returned
// (only a payment still without a page fails, call 1a).
func TestStartPaymentRefusedAfterAnotherCallsPage(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	userID, hold := heldFor(t, tx, f, "refused_late", f.tickets[0])
	provider := &fakeProvider{err: &ProviderRefusedError{Status: 409, Code: "idempotency_conflict"}}
	provider.onCall = func() {
		exec(t, tx, `UPDATE payments SET checkout_url = 'https://pay.test/other' WHERE hold_id = $1`, hold.ID)
	}
	logs := captureLogs(t)
	payment, _, err := newTestPayments(t, tx, provider).StartPayment(ctx, userID, hold.ID)
	if err != nil || payment.CheckoutURL == nil || *payment.CheckoutURL != "https://pay.test/other" {
		t.Fatalf("StartPayment: %+v, %v; want the page the other call stored", payment, err)
	}
	if got := logs.String(); strings.Contains(got, "the payment failed") || !strings.Contains(got, "another call had already stored") {
		t.Errorf("logs %q; want the other call's page reported, not a failed payment", got)
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT payment_status FROM payments WHERE hold_id = $1`, hold.ID).Scan(&status); err != nil || status != "pending" {
		t.Errorf("the payment: %s, %v; want still pending", status, err)
	}
}

// A hold whose tickets are all free is 409 free_order_not_supported
// before any payment is stored (call 1b): no row, no attempt, no
// extension, no provider call.
func TestStartPaymentFreeHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "free", f.tickets[0])
	exec(t, tx, `UPDATE tickets SET held_price = 0 WHERE hold_id = $1`, hold.ID)
	before := holdExpiresIn(t, tx, hold.ID)

	_, _, err := p.StartPayment(ctx, userID, hold.ID)
	wantCode(t, err, "free_order_not_supported")
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM payments WHERE hold_id = $1`, hold.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d payments, %v; want none stored", n, err)
	}
	if after := holdExpiresIn(t, tx, hold.ID); after != before || len(provider.callsMade()) != 0 {
		t.Errorf("the hold expires in %s (was %s), %d provider calls; want unchanged, none", after, before, len(provider.callsMade()))
	}
}

// The first checkout page stands (B18): when another call stored a page
// for the payment meanwhile, StartPayment returns the stored one, not the
// one it just got.
func TestStartPaymentFirstPageStands(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	userID, hold := heldFor(t, tx, f, "first", f.tickets[0])
	provider := &fakeProvider{}
	provider.onCall = func() {
		exec(t, tx, `UPDATE payments SET checkout_url = 'https://pay.test/first' WHERE hold_id = $1`, hold.ID)
	}
	payment, _, err := newTestPayments(t, tx, provider).StartPayment(ctx, userID, hold.ID)
	if err != nil || payment.CheckoutURL == nil || *payment.CheckoutURL != "https://pay.test/first" {
		t.Fatalf("StartPayment: %+v, %v; want the page stored first", payment, err)
	}
	var url string
	if err := tx.QueryRow(ctx, `SELECT checkout_url FROM payments WHERE hold_id = $1`, hold.ID).Scan(&url); err != nil || url != "https://pay.test/first" {
		t.Errorf("stored %q, %v; want the first page kept", url, err)
	}
}

// PATCH and DELETE on a hold whose payment is pending are 409
// payment_in_progress (D8), also when the hold is past its expiry (the
// payment's outcome decides); once the payment failed they work again.
func TestHoldChangesWhilePaying(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	s := newTestService(t, tx)
	p := newTestPayments(t, tx, &fakeProvider{})
	userID, hold := heldFor(t, tx, f, "paying", f.tickets[0])
	if _, _, err := p.StartPayment(ctx, userID, hold.ID); err != nil {
		t.Fatal(err)
	}
	_, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
	wantCode(t, err, "payment_in_progress")
	wantCode(t, s.ReleaseHold(ctx, userID, hold.ID), "payment_in_progress")

	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
	wantCode(t, s.ReleaseHold(ctx, userID, hold.ID), "payment_in_progress")
	_, err = s.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Remove: []int64{f.tickets[0]}, Add: []int64{f.tickets[2]}})
	wantCode(t, err, "payment_in_progress")
	if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
		t.Errorf("a paying hold past its expiry after PATCH and DELETE: %s; want still active", st)
	}

	exec(t, tx, `UPDATE payments SET payment_status = 'failed' WHERE hold_id = $1`, hold.ID)
	exec(t, tx, `UPDATE holds SET expires_at = now() + interval '1 minute' WHERE hold_id = $1`, hold.ID)
	if _, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}}); err != nil {
		t.Errorf("PATCH after the payment failed: %v; want allowed", err)
	}
	if err := s.ReleaseHold(ctx, userID, hold.ID); err != nil {
		t.Errorf("DELETE after the payment failed: %v; want allowed", err)
	}
}

// A pending payment without a checkout page (the provider never answered)
// doesn't block the hold (third review): PATCH, DELETE, PATCH past the
// expiry and POST /holds' stale-hold path each go on, failing that payment
// in the same transaction.
// wantFailedLogged: refuseWhilePaying's INFO line, written once, after
// the commit (final fixes of build step 3, item 4).
// The line names the reason (polish round): changed, released or expired.
func wantFailedLogged(t *testing.T, logs *bytes.Buffer, holdID int64, reason stopReason) {
	t.Helper()
	got := logs.String()
	if n := strings.Count(got, "never opened its checkout page failed"); n != 1 || !strings.Contains(got, fmt.Sprintf("hold_id=%d", holdID)) ||
		!strings.Contains(got, "reason="+string(reason)) || !strings.Contains(got, "its hold "+string(reason)) {
		t.Errorf("logged %d times, %q; want once, with the hold and the reason %q", n, got, reason)
	}
}

func TestUnstartedPaymentDoesNotBlockTheHold(t *testing.T) {
	ctx := context.Background()
	down := errors.Join(ErrProviderUnavailable, errors.New("connection refused"))
	// unstarted makes a hold with a pending payment that has no page.
	unstarted := func(t *testing.T, tx Conn, f fixture, name string, ticket int64) (int64, Hold) {
		t.Helper()
		userID, hold := heldFor(t, tx, f, name, ticket)
		_, _, err := newTestPayments(t, tx, &fakeProvider{err: down}).StartPayment(ctx, userID, hold.ID)
		wantCode(t, err, "payment_provider_unavailable")
		return userID, hold
	}
	wantFailed := func(t *testing.T, tx Conn, holdID int64) {
		t.Helper()
		var status string
		if err := tx.QueryRow(ctx, `SELECT payment_status FROM payments WHERE hold_id = $1`, holdID).Scan(&status); err != nil || status != "failed" {
			t.Errorf("the unstarted payment: %s, %v; want failed", status, err)
		}
	}

	t.Run("PATCH", func(t *testing.T) {
		tx := testTx(t)
		f := newFixture(t, tx, 2)
		userID, hold := unstarted(t, tx, f, "patch", f.tickets[0])
		logs := captureLogs(t)
		if _, err := newTestService(t, tx).UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}}); err != nil {
			t.Fatalf("PATCH: %v; want allowed", err)
		}
		wantFailed(t, tx, hold.ID)
		wantFailedLogged(t, logs, hold.ID, holdChanged)
	})
	t.Run("DELETE", func(t *testing.T) {
		tx := testTx(t)
		f := newFixture(t, tx, 1)
		userID, hold := unstarted(t, tx, f, "delete", f.tickets[0])
		logs := captureLogs(t)
		if err := newTestService(t, tx).ReleaseHold(ctx, userID, hold.ID); err != nil {
			t.Fatalf("DELETE: %v; want allowed", err)
		}
		wantFailed(t, tx, hold.ID)
		wantFailedLogged(t, logs, hold.ID, holdReleased)
		if st, _ := holdStatus(t, tx, hold.ID); st != statusReleased {
			t.Errorf("the hold: %s; want released", st)
		}
	})
	t.Run("PATCH past the expiry", func(t *testing.T) {
		tx := testTx(t)
		f := newFixture(t, tx, 2)
		userID, hold := unstarted(t, tx, f, "patch_late", f.tickets[0])
		exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
		// PATCH reads the hold past its expiry before its transaction and
		// goes straight to expirePastHold, which fails the payment and
		// commits: one line. (Found past its expiry only under the lock, the
		// PATCH's transaction rolls back first: TestPatchFindsTheHoldExpiredUnderItsLock.)
		logs := captureLogs(t)
		_, err := newTestService(t, tx).UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
		wantCode(t, err, "hold_expired")
		wantFailed(t, tx, hold.ID)
		wantFailedLogged(t, logs, hold.ID, holdExpired)
		if st, _ := holdStatus(t, tx, hold.ID); st != statusExpired {
			t.Errorf("the hold: %s; want expired", st)
		}
	})
	t.Run("POST /holds' stale hold", func(t *testing.T) {
		tx := testTx(t)
		f := newFixture(t, tx, 2)
		userID, hold := unstarted(t, tx, f, "stale", f.tickets[0])
		exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
		logs := captureLogs(t)
		if _, err := newTestService(t, tx).CreateHold(ctx, CreateHoldInput{UserID: userID, EventID: f.eventID, TicketIDs: []int64{f.tickets[1]}}); err != nil {
			t.Fatalf("POST /holds: %v; want the stale hold expired and a new one made", err)
		}
		wantFailed(t, tx, hold.ID)
		wantFailedLogged(t, logs, hold.ID, holdExpired)
	})
	// With a page, the stale hold stays: hold_exists, its payment pending.
	t.Run("POST /holds' stale hold paying", func(t *testing.T) {
		tx := testTx(t)
		f := newFixture(t, tx, 2)
		userID, hold := heldFor(t, tx, f, "stale_paying", f.tickets[0])
		if _, _, err := newTestPayments(t, tx, &fakeProvider{}).StartPayment(ctx, userID, hold.ID); err != nil {
			t.Fatal(err)
		}
		exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
		_, err := newTestService(t, tx).CreateHold(ctx, CreateHoldInput{UserID: userID, EventID: f.eventID, TicketIDs: []int64{f.tickets[1]}})
		if e := wantCode(t, err, "hold_exists"); e.Details["hold_id"] != hold.ID {
			t.Errorf("details %v; want the paying hold's ID", e.Details)
		}
		var status string
		if err := tx.QueryRow(ctx, `SELECT payment_status FROM payments WHERE hold_id = $1`, hold.ID).Scan(&status); err != nil || status != "pending" {
			t.Errorf("the payment: %s, %v; want still pending", status, err)
		}
		if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
			t.Errorf("the hold: %s; want still active", st)
		}
	})
}

// The provider is called after the commit, never under the hold's lock
// (5.1): during the call another connection can lock the hold at once
// (NOWAIT).
func TestStartPaymentCallsTheProviderWithoutTheLock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 1)
	userID, hold := heldFor(t, pool, f, "unlocked", f.tickets[0])
	var (
		lockErr error
		called  bool
	)
	provider := &fakeProvider{onCall: func() {
		called = true
		if lockErr != nil {
			return // the first error stands
		}
		lockErr = func() error {
			tx, err := pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(ctx) }()
			_, err = tx.Exec(ctx, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE NOWAIT`, hold.ID)
			return err
		}()
	}}
	if _, _, err := newTestPayments(t, pool, provider).StartPayment(ctx, userID, hold.ID); err != nil {
		t.Fatal(err)
	}
	if !called || lockErr != nil {
		t.Errorf("locking the hold during the provider call: called %v, %v; want called, the hold free", called, lockErr)
	}
}

// Two POST /payments at once (5.3): the hold's lock serializes them; one
// creates the payment, the other returns it (the same ID), and the hold
// has exactly one payment.
func TestStartPaymentTwiceAtOnce(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 1)
	userID, hold := heldFor(t, pool, f, "twice", f.tickets[0])
	p := newTestPayments(t, pool, &fakeProvider{})
	type result struct {
		payment Payment
		created bool
		err     error
	}
	results := make([]result, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			<-start
			r := &results[i]
			r.payment, r.created, r.err = p.StartPayment(ctx, userID, hold.ID)
		})
	}
	close(start)
	wg.Wait()
	if results[0].err != nil || results[1].err != nil || results[0].payment.ID != results[1].payment.ID ||
		results[0].created == results[1].created {
		t.Errorf("two at once: %+v; want one created, the other the same payment", results)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payments WHERE hold_id = $1`, hold.ID).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d payments for the hold, %v; want 1", n, err)
	}
}

// PATCH racing POST /payments (5.3, third review). Three outcomes, each
// leaving no payment in progress for other seats than the hold's:
//   - PATCH first: the payment charges both tickets;
//   - the payment's page stored first: PATCH is 409 payment_in_progress;
//   - PATCH between the payment's commit and its page: PATCH goes on and
//     fails the payment; StartPayment is 409 payment_not_started, its page
//     never handed out.
//
// Run many times.
func TestPatchRacingStartPayment(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	for i := range 10 {
		f := committedFixture(t, pool, 2)
		userID, hold := heldFor(t, pool, f, "race"+itoa(int64(i)), f.tickets[0])
		s := newTestService(t, pool)
		p := newTestPayments(t, pool, &fakeProvider{})
		var patchErr, payErr error
		var payment Payment
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			_, patchErr = s.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
		})
		wg.Go(func() {
			<-start
			payment, _, payErr = p.StartPayment(ctx, userID, hold.ID)
		})
		close(start)
		wg.Wait()
		var held int64
		if err := pool.QueryRow(ctx, `SELECT (sum(held_price) * 100)::bigint FROM tickets WHERE hold_id = $1 AND ticket_status = 'held'`, hold.ID).Scan(&held); err != nil {
			t.Fatal(err)
		}
		switch {
		case payErr == nil:
			if patchErr != nil {
				wantCode(t, patchErr, "payment_in_progress")
			}
			if payment.CheckoutURL == nil || payment.AmountCents != held {
				t.Errorf("run %d: PATCH %v, the payment %+v; want its page, charging the %d cents held", i, patchErr, payment, held)
			}
		default:
			wantCode(t, payErr, "payment_not_started")
			var status string
			var url *string
			if err := pool.QueryRow(ctx, `SELECT payment_status, checkout_url FROM payments WHERE hold_id = $1`, hold.ID).Scan(&status, &url); err != nil ||
				patchErr != nil || status != "failed" || url != nil {
				t.Errorf("run %d: PATCH %v, the payment %s %v, %v; want PATCH done, the payment failed without a page", i, patchErr, status, url, err)
			}
		}
	}
}

// DELETE while the provider opens the session (third review): the payment
// has no page yet, so DELETE releases the hold and fails it; the page that
// arrives afterwards is never stored or handed out (409
// payment_not_started).
func TestReleaseWhileTheSessionOpens(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 1)
	userID, hold := heldFor(t, pool, f, "gone", f.tickets[0])
	var releaseErr error
	provider := &fakeProvider{onCall: func() {
		releaseErr = newTestService(t, pool).ReleaseHold(ctx, userID, hold.ID)
	}}
	payment, _, err := newTestPayments(t, pool, provider).StartPayment(ctx, userID, hold.ID)
	if releaseErr != nil {
		t.Fatalf("DELETE during the provider call: %v; want allowed", releaseErr)
	}
	wantCode(t, err, "payment_not_started")
	if payment.CheckoutURL != nil {
		t.Errorf("the page %q was handed out", *payment.CheckoutURL)
	}
	var status string
	var url *string
	if err := pool.QueryRow(ctx, `SELECT payment_status, checkout_url FROM payments WHERE hold_id = $1`, hold.ID).Scan(&status, &url); err != nil || status != "failed" || url != nil {
		t.Errorf("the payment: %s %v, %v; want failed, no page stored", status, url, err)
	}
	if st, _ := holdStatus(t, pool, hold.ID); st != statusReleased {
		t.Errorf("the hold: %s; want released", st)
	}
}

// The worker expiring the hold during the provider call (polish round,
// item 5; the same hook as TestReleaseWhileTheSessionOpens): the hold has
// run out under the payment, the worker expires it and fails the payment,
// which has no page yet; the page arriving afterwards is never stored or
// returned (409 payment_not_started, whose message names the expiry).
func TestExpiryWhileTheSessionOpens(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 1)
	userID, hold := heldFor(t, pool, f, "expired_meanwhile", f.tickets[0])
	var expired bool
	var expireErr error
	provider := &fakeProvider{onCall: func() {
		exec(t, pool, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
		_, expired, expireErr = mustExpirer(NewRepository(pool), nil).expire(ctx, hold.ID)
	}}
	payment, _, err := newTestPayments(t, pool, provider).StartPayment(ctx, userID, hold.ID)
	if expireErr != nil || !expired {
		t.Fatalf("the worker during the provider call: expired %v, %v; want the hold expired", expired, expireErr)
	}
	wantCode(t, err, "payment_not_started")
	if !strings.Contains(err.Error(), "expired") {
		t.Errorf("the message %q; want it to name the expiry", err)
	}
	if payment.CheckoutURL != nil {
		t.Errorf("the page %q was handed out", *payment.CheckoutURL)
	}
	if status, hasPage := paymentState(t, pool, hold.ID); status != "failed" || hasPage {
		t.Errorf("the payment: %s, page %v; want failed, no page stored", status, hasPage)
	}
	if st, _ := holdStatus(t, pool, hold.ID); st != statusExpired {
		t.Errorf("the hold: %s; want expired", st)
	}
	if state, _ := ticketState(t, pool, f.tickets[0]); state != "available" {
		t.Errorf("the ticket: %s; want available again", state)
	}
}

// A PATCH during the provider call (the same hook as
// TestReleaseWhileTheSessionOpens): the payment has no page yet, so the
// PATCH goes on and fails it; the page arriving afterwards is never
// stored or returned (409 payment_not_started), and the hold keeps the
// PATCH's tickets.
func TestPatchWhileTheSessionOpens(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	userID, hold := heldFor(t, pool, f, "patched_meanwhile", f.tickets[0])
	var patchErr error
	provider := &fakeProvider{onCall: func() {
		_, patchErr = newTestService(t, pool).UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
	}}
	payment, _, err := newTestPayments(t, pool, provider).StartPayment(ctx, userID, hold.ID)
	if patchErr != nil {
		t.Fatalf("PATCH during the provider call: %v; want allowed", patchErr)
	}
	wantCode(t, err, "payment_not_started")
	if payment.CheckoutURL != nil {
		t.Errorf("the page %q was handed out", *payment.CheckoutURL)
	}
	var status string
	var url *string
	if err := pool.QueryRow(ctx, `SELECT payment_status, checkout_url FROM payments WHERE hold_id = $1`, hold.ID).Scan(&status, &url); err != nil || status != "failed" || url != nil {
		t.Errorf("the payment: %s %v, %v; want failed, no page stored", status, url, err)
	}
	var tickets int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE hold_id = $1 AND ticket_status = 'held'`, hold.ID).Scan(&tickets); err != nil || tickets != 2 {
		t.Errorf("the hold holds %d tickets, %v; want 2, the PATCH's", tickets, err)
	}
	if st, _ := holdStatus(t, pool, hold.ID); st != statusActive {
		t.Errorf("the hold: %s; want still active", st)
	}
}

// NewPayments refuses a policy it can't run (B22).
func TestNewPaymentsPolicy(t *testing.T) {
	repo, provider := NewRepository(nil), &fakeProvider{}
	for name, policy := range map[string]PaymentPolicy{
		"no extension":             {HoldExtension: 0, HoldMaxLifetime: time.Hour, MaxAttemptsPerHold: 1, MaxRowsPerHold: 1},
		"lifetime under extension": {HoldExtension: 2 * time.Minute, HoldMaxLifetime: time.Minute, MaxAttemptsPerHold: 1, MaxRowsPerHold: 1},
		"no attempts":              {HoldExtension: time.Minute, HoldMaxLifetime: time.Hour, MaxAttemptsPerHold: 0, MaxRowsPerHold: 1},
		"rows under attempts":      {HoldExtension: time.Minute, HoldMaxLifetime: time.Hour, MaxAttemptsPerHold: 3, MaxRowsPerHold: 2},
		"negative extension":       {HoldExtension: -time.Minute, HoldMaxLifetime: time.Hour, MaxAttemptsPerHold: 1, MaxRowsPerHold: 1, ExpiryGrace: time.Minute},
		"no grace":                 {HoldExtension: time.Minute, HoldMaxLifetime: time.Hour, MaxAttemptsPerHold: 1, MaxRowsPerHold: 1},
	} {
		if _, err := NewPayments(repo, provider, nil, policy); err == nil {
			t.Errorf("%s: accepted; want refused", name)
		}
	}
	if _, err := NewPayments(repo, provider, nil, PaymentPolicy{HoldExtension: time.Minute, HoldMaxLifetime: time.Minute, MaxAttemptsPerHold: 1, MaxRowsPerHold: 1, ExpiryGrace: time.Second}); err != nil {
		t.Errorf("extension = lifetime: %v; want accepted", err)
	}
	if _, err := NewPayments(nil, provider, nil, testPaymentPolicy); err == nil {
		t.Error("no repository: accepted")
	}
	if _, err := NewPayments(repo, nil, nil, testPaymentPolicy); err == nil {
		t.Error("no provider: accepted")
	}
}

// providerDown is a provider that can't be reached: POST /payments leaves
// its payment pending without a page.
var providerDown = errors.Join(ErrProviderUnavailable, errors.New("connection refused"))

// paymentState is the hold's only payment: its status and whether it has
// a page.
func paymentState(t *testing.T, conn db.DBTX, holdID int64) (status string, hasPage bool) {
	t.Helper()
	var url *string
	if err := conn.QueryRow(context.Background(), `SELECT payment_status, checkout_url FROM payments WHERE hold_id = $1`, holdID).Scan(&status, &url); err != nil {
		t.Fatalf("the hold's payment: %v", err)
	}
	return status, url != nil
}

// PATCH finding the hold past its expiry only under its lock (expired at
// beforeLock, after the unlocked reads): its transaction fails the
// unstarted payment, then rolls back; expirePastHold fails it again and
// commits. One log line, not two (last round, item 4).
func TestPatchFindsTheHoldExpiredUnderItsLock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	userID, hold := heldFor(t, pool, f, "expired_at_lock", f.tickets[0])
	_, _, err := newTestPayments(t, pool, &fakeProvider{err: providerDown}).StartPayment(ctx, userID, hold.ID)
	wantCode(t, err, "payment_provider_unavailable")
	s := newTestService(t, pool)
	s.setHooks(testHooks{beforeLock: func() {
		exec(t, pool, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
	}})
	logs := captureLogs(t)
	_, err = s.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
	wantCode(t, err, "hold_expired")
	if status, _ := paymentState(t, pool, hold.ID); status != "failed" {
		t.Errorf("the payment: %s; want failed", status)
	}
	if st, _ := holdStatus(t, pool, hold.ID); st != statusExpired {
		t.Errorf("the hold: %s; want expired", st)
	}
	wantFailedLogged(t, logs, hold.ID, holdExpired)
}

// A PATCH that fails the unstarted payment under the lock and is then
// refused (tickets_unavailable: another fan took the ticket at beforeLock)
// rolls back: the payment is still pending, and nothing is logged.
func TestPatchRefusedAfterFailingThePayment(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	userID, hold := heldFor(t, pool, f, "refused_patch", f.tickets[0])
	_, _, err := newTestPayments(t, pool, &fakeProvider{err: providerDown}).StartPayment(ctx, userID, hold.ID)
	wantCode(t, err, "payment_provider_unavailable")
	s := newTestService(t, pool)
	s.setHooks(testHooks{beforeLock: func() { heldFor(t, pool, f, "rival", f.tickets[1]) }})
	logs := captureLogs(t)
	_, err = s.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
	wantCode(t, err, "tickets_unavailable")
	if status, hasPage := paymentState(t, pool, hold.ID); status != "pending" || hasPage {
		t.Errorf("the payment: %s, page %v; want still pending without a page (rolled back)", status, hasPage)
	}
	if got := logs.String(); strings.Contains(got, "never opened its checkout page failed") {
		t.Errorf("logged a failure that was rolled back: %q", got)
	}
}

// refused()'s third case: during the provider call a PATCH fails the
// payment (it has no page yet), then the provider refuses. The payment was
// already failed: 409 payment_not_started with the "stopped" message, and
// the log says the hold's change failed it, not the refusal.
func TestRefusedAfterAPatchFailedThePayment(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	userID, hold := heldFor(t, pool, f, "patched_then_refused", f.tickets[0])
	var patchErr error
	provider := &fakeProvider{err: &ProviderRefusedError{Status: 400, Code: "invalid_fields"}, onCall: func() {
		_, patchErr = newTestService(t, pool).UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
	}}
	logs := captureLogs(t)
	_, _, err := newTestPayments(t, pool, provider).StartPayment(ctx, userID, hold.ID)
	if patchErr != nil {
		t.Fatalf("PATCH during the provider call: %v; want allowed", patchErr)
	}
	if e := wantCode(t, err, "payment_not_started"); e.Message != errPaymentStopped.Message {
		t.Errorf("message %q; want the stopped one", e.Message)
	}
	got := logs.String()
	if !strings.Contains(got, "had already been failed by a change to its hold") || strings.Contains(got, "; the payment failed") {
		t.Errorf("logs %q; want the change to the hold reported, not the refusal failing it", got)
	}
	if status, _ := paymentState(t, pool, hold.ID); status != "failed" {
		t.Errorf("the payment: %s; want failed", status)
	}
}

// POST /payments on a hold past its expiry whose payment never got a page
// (last round, item 1): the payment fails and the hold is expired, its
// tickets freed and their sections' seat cache cleared, as PATCH does;
// 410 hold_expired; logged once.
func TestStartPaymentPastExpiryFailsTheUnstartedPayment(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	userID, hold := heldFor(t, tx, f, "late_unstarted", f.tickets[0])
	_, _, err := newTestPayments(t, tx, &fakeProvider{err: providerDown}).StartPayment(ctx, userID, hold.ID)
	wantCode(t, err, "payment_provider_unavailable")
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)

	seats := &fakeSeatCache{}
	p, err := NewPayments(NewRepository(tx), &fakeProvider{}, seats, testPaymentPolicy)
	if err != nil {
		t.Fatal(err)
	}
	logs := captureLogs(t)
	_, _, err = p.StartPayment(ctx, userID, hold.ID)
	wantCode(t, err, "hold_expired")
	if status, _ := paymentState(t, tx, hold.ID); status != "failed" {
		t.Errorf("the payment: %s; want failed", status)
	}
	if st, ended := holdStatus(t, tx, hold.ID); st != statusExpired || !ended {
		t.Errorf("the hold: %s, ended %v; want expired", st, ended)
	}
	if status, h := ticketState(t, tx, f.tickets[0]); status != "available" || h != nil {
		t.Errorf("the ticket: %s, hold %v; want available", status, h)
	}
	if cleared := seats.take(); len(cleared) != 1 || cleared[0].eventID != f.eventID {
		t.Errorf("seat cache clears %+v; want one for the event", cleared)
	}
	wantFailedLogged(t, logs, hold.ID, holdExpired)

	// A hold past its expiry without any payment is expired the same way.
	other, oh := heldFor(t, tx, f, "late_unpaid", f.tickets[0])
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, oh.ID)
	_, _, err = p.StartPayment(ctx, other, oh.ID)
	wantCode(t, err, "hold_expired")
	if st, _ := holdStatus(t, tx, oh.ID); st != statusExpired {
		t.Errorf("the unpaid hold: %s; want expired", st)
	}
}

// The expiry worker expiring a hold fails its payment still without a
// page, in the same transaction. A hold whose payment is in progress (with
// a page) isn't expired while its session ended less than the grace ago
// (build step 5, D9); past it, the payment is abandoned: failed (its page
// kept) with the hold, logged at WARN.
func TestExpirerFailsUnstartedPayments(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	e := mustExpirer(NewRepository(tx), nil)

	userID, unstartedHold := heldFor(t, tx, f, "worker_unstarted", f.tickets[0])
	_, _, err := newTestPayments(t, tx, &fakeProvider{err: providerDown}).StartPayment(ctx, userID, unstartedHold.ID)
	wantCode(t, err, "payment_provider_unavailable")
	pastExpiry(t, tx, unstartedHold.ID)
	logs := captureLogs(t)
	if _, expired, err := e.expire(ctx, unstartedHold.ID); err != nil || !expired {
		t.Fatalf("expire: %v, %v; want expired", expired, err)
	}
	if status, _ := paymentState(t, tx, unstartedHold.ID); status != "failed" {
		t.Errorf("the unstarted payment: %s; want failed with its hold", status)
	}
	wantFailedLogged(t, logs, unstartedHold.ID, holdExpired)

	payer, paying := heldFor(t, tx, f, "worker_paying", f.tickets[1])
	if _, _, err := newTestPayments(t, tx, &fakeProvider{}).StartPayment(ctx, payer, paying.ID); err != nil {
		t.Fatal(err)
	}
	sessionEnded(t, tx, paying.ID, time.Second) // within the grace
	logs.Reset()
	if _, expired, err := e.expire(ctx, paying.ID); err != nil || expired {
		t.Fatalf("expire within the grace: %v, %v; want left alone", expired, err)
	}
	if status, hasPage := paymentState(t, tx, paying.ID); status != "pending" || !hasPage {
		t.Errorf("the payment within the grace: %s, page %v; want left pending", status, hasPage)
	}
	sessionEnded(t, tx, paying.ID, testPaymentGrace+time.Second)
	if _, expired, err := e.expire(ctx, paying.ID); err != nil || !expired {
		t.Fatalf("expire past the grace: %v, %v; want expired", expired, err)
	}
	if status, hasPage := paymentState(t, tx, paying.ID); status != "failed" || !hasPage {
		t.Errorf("the abandoned payment: %s, page %v; want failed, its page kept", status, hasPage)
	}
	if st, _ := holdStatus(t, tx, paying.ID); st != statusExpired {
		t.Errorf("the hold: %s; want expired", st)
	}
	wantAbandonedLogged(t, logs, paying.ID, holdExpired)
}

// sessionEnded makes a hold and its pending payment's session end ago
// (both at the same moment, as D6 sets them).
func sessionEnded(t *testing.T, conn Conn, holdID int64, ago time.Duration) {
	t.Helper()
	exec(t, conn, `UPDATE holds SET expires_at = now() - $2 * interval '1 millisecond' WHERE hold_id = $1`, holdID, ago.Milliseconds())
	exec(t, conn, `UPDATE payments SET session_expires_at = now() - $2 * interval '1 millisecond' WHERE hold_id = $1 AND payment_status = 'pending'`, holdID, ago.Milliseconds())
}

// wantAbandonedLogged: logStoppedPayment's WARN for an abandoned payment,
// once, with the hold and the reason.
func wantAbandonedLogged(t *testing.T, logs *bytes.Buffer, holdID int64, reason stopReason) {
	t.Helper()
	got := logs.String()
	wantReason := "reason=" + string(reason)
	if strings.Contains(string(reason), " ") {
		wantReason = "reason=" + strconv.Quote(string(reason)) // the text handler quotes it
	}
	if n := strings.Count(got, "with no word from the provider, failed"); n != 1 || !strings.Contains(got, "level=WARN") ||
		!strings.Contains(got, fmt.Sprintf("hold_id=%d", holdID)) || !strings.Contains(got, wantReason) {
		t.Errorf("logged %d times, %q; want one WARN, with the hold and the reason %q", n, got, reason)
	}
}

// A payment in progress (with a page) is returned with 200 even when its
// hold is past its expiry (last round, item 2): its outcome decides, as
// POST /holds answers hold_exists. The hold isn't expired or extended.
func TestStartPaymentInProgressPastExpiry(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	provider := &fakeProvider{}
	p := newTestPayments(t, tx, provider)
	userID, hold := heldFor(t, tx, f, "paying_late", f.tickets[0])
	first, _, err := p.StartPayment(ctx, userID, hold.ID)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, tx, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, hold.ID)
	again, created, err := p.StartPayment(ctx, userID, hold.ID)
	if err != nil || created || again.ID != first.ID || again.CheckoutURL == nil || *again.CheckoutURL != *first.CheckoutURL {
		t.Errorf("POST /payments past the expiry: %+v, created %v, %v; want the same payment (200)", again, created, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
		t.Errorf("the hold: %s; want still active", st)
	}
	if in := holdExpiresIn(t, tx, hold.ID); in != -time.Second {
		t.Errorf("the hold expires in %s; want not extended", in)
	}
	if n := len(provider.callsMade()); n != 1 {
		t.Errorf("%d provider calls; want 1", n)
	}
}

// PAYMENT_MAX_ROWS_PER_HOLD (last round, item 3) bounds all of a hold's
// payment rows: unstarted ones failed by PATCH count, so after the
// policy's 6 the 7th is refused (409 payment_attempts_exhausted), though
// none of them was an attempt. A 503's retry reuses its row.
func TestStartPaymentRowCap(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	userID, hold := heldFor(t, tx, f, "rows", f.tickets[0])
	down := newTestPayments(t, tx, &fakeProvider{err: providerDown})
	holds := newTestService(t, tx)
	rows := func() int {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM payments WHERE hold_id = $1`, hold.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i := range testPaymentPolicy.MaxRowsPerHold {
		for range 2 { // the 503 and its retry: one row
			_, _, err := down.StartPayment(ctx, userID, hold.ID)
			wantCode(t, err, "payment_provider_unavailable")
		}
		if n := rows(); n != i+1 {
			t.Fatalf("after payment %d and its retry: %d rows; want %d", i+1, n, i+1)
		}
		change := UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}}
		if i%2 == 1 {
			change = UpdateHoldInput{UserID: userID, HoldID: hold.ID, Remove: []int64{f.tickets[1]}}
		}
		if _, err := holds.UpdateHold(ctx, change); err != nil {
			t.Fatalf("PATCH %d: %v", i+1, err)
		}
	}
	_, _, err := newTestPayments(t, tx, &fakeProvider{}).StartPayment(ctx, userID, hold.ID)
	wantCode(t, err, "payment_attempts_exhausted")
	if n := rows(); n != testPaymentPolicy.MaxRowsPerHold {
		t.Errorf("%d rows; want %d, none inserted after the cap", n, testPaymentPolicy.MaxRowsPerHold)
	}
}

// The worker expires a hold past its expiry whose payment never got a page
// at once, not after PAYMENT_EXPIRY_GRACE (build step 5 fixes, item 5):
// NextExpiry says it is due now, and ExpireDue (the listing included)
// expires it and fails the payment.
func TestExpirerDoesNotWaitForAnUnstartedPayment(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	e := mustExpirer(NewRepository(tx), nil)
	userID, hold := heldFor(t, tx, f, "worker_unstarted_now", f.tickets[0])
	_, _, err := newTestPayments(t, tx, &fakeProvider{err: providerDown}).StartPayment(ctx, userID, hold.ID)
	wantCode(t, err, "payment_provider_unavailable")
	pastExpiry(t, tx, hold.ID) // 1 s ago: well within the 2 min grace
	if wait, ok, err := e.NextExpiry(ctx); err != nil || !ok || wait > 0 {
		t.Errorf("NextExpiry: %v, %v, %v; want due now", wait, ok, err)
	}
	if result, err := e.ExpireDue(ctx); err != nil || result.Expired < 1 {
		t.Fatalf("ExpireDue: %+v, %v; want the hold expired", result, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusExpired {
		t.Errorf("the hold: %s; want expired now", st)
	}
	if status, _ := paymentState(t, tx, hold.ID); status != "failed" {
		t.Errorf("the unstarted payment: %s; want failed", status)
	}
}

// A succeeded payment on a hold still active is a broken state (follow-up,
// item 1): the worker counts the hold as failed and returns an error (the
// runner logs it at ERROR and waits the failure wait), rather than leaving
// it alone and finding it due again every second. The hold stays active.
// A fan's request still sees a payment in progress.
func TestExpirerFailsOnASettledPaymentOfAnActiveHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	e := mustExpirer(NewRepository(tx), nil)
	userID, hold := heldFor(t, tx, f, "worker_settled", f.tickets[0])
	payment, _, err := newTestPayments(t, tx, &fakeProvider{}).StartPayment(ctx, userID, hold.ID)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, tx, `UPDATE payments SET payment_status = 'succeeded', paid_at = now() WHERE payment_id = $1`, payment.ID)
	pastExpiry(t, tx, hold.ID)
	result, err := e.ExpireDue(ctx)
	if err == nil || result.Failed != 1 || !strings.Contains(err.Error(), fmt.Sprintf("hold %d is active with a succeeded payment %d", hold.ID, payment.ID)) {
		t.Fatalf("ExpireDue: %+v, %v; want the hold failed, the error naming it", result, err)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
		t.Errorf("the hold: %s; want left active", st)
	}
	if _, err := refuseWhilePaying(ctx, NewRepository(tx), hold.ID, testPaymentGrace); !errors.Is(err, errPaymentInProgress) {
		t.Errorf("refuseWhilePaying: %v; want a payment in progress for a fan's request", err)
	}
}

// The broken state (a succeeded payment on an active hold) answers a fan
// 409 payment_in_progress, not a 500 (follow-up 2, item 1):
// settledOnActiveHoldError unwraps to the apperr, which WriteError finds
// with errors.As. DELETE and PATCH, within the expiry and past it; the
// hold is left active.
func TestSettledPaymentOnAnActiveHoldIs409(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	s := newTestService(t, tx)
	userID, hold := heldFor(t, tx, f, "settled_409", f.tickets[0])
	payment, _, err := newTestPayments(t, tx, &fakeProvider{}).StartPayment(ctx, userID, hold.ID)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, tx, `UPDATE payments SET payment_status = 'succeeded', paid_at = now() WHERE payment_id = $1`, payment.ID)
	wantCode(t, s.ReleaseHold(ctx, userID, hold.ID), "payment_in_progress")
	_, err = s.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
	wantCode(t, err, "payment_in_progress")
	pastExpiry(t, tx, hold.ID)
	wantCode(t, s.ReleaseHold(ctx, userID, hold.ID), "payment_in_progress")
	_, err = s.UpdateHold(ctx, UpdateHoldInput{UserID: userID, HoldID: hold.ID, Add: []int64{f.tickets[1]}})
	wantCode(t, err, "payment_in_progress")
	if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
		t.Errorf("the hold: %s; want left active", st)
	}
}

// POST /payments failing an abandoned payment commits that failure even
// when no new payment can be opened (follow-up, item 2): the last attempt
// abandoned → 409 payment_attempts_exhausted, and the payment stays failed
// (with its page); a free hold → 409 free_order_not_supported, the same.
func TestStartPaymentKeepsTheAbandonedFailureWhenRefusing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy PaymentPolicy
		setup  func(t *testing.T, tx Conn, holdID int64)
		code   string
	}{
		{name: "last attempt", code: "payment_attempts_exhausted", setup: func(*testing.T, Conn, int64) {},
			policy: PaymentPolicy{HoldExtension: 15 * time.Minute, HoldMaxLifetime: 30 * time.Minute, MaxAttemptsPerHold: 1, MaxRowsPerHold: 1, ExpiryGrace: testPaymentGrace}},
		{name: "free order", code: "free_order_not_supported", policy: testPaymentPolicy, setup: func(t *testing.T, tx Conn, holdID int64) {
			exec(t, tx, `UPDATE tickets SET held_price = 0 WHERE hold_id = $1`, holdID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			ctx := context.Background()
			f := newFixture(t, tx, 1)
			p, err := NewPayments(NewRepository(tx), &fakeProvider{}, nil, tc.policy)
			if err != nil {
				t.Fatal(err)
			}
			userID, hold := heldFor(t, tx, f, "abandoned_refused", f.tickets[0])
			payment, _, err := p.StartPayment(ctx, userID, hold.ID)
			if err != nil {
				t.Fatal(err)
			}
			// Its session ended past the grace; the hold itself is still
			// within its expiry.
			exec(t, tx, `UPDATE payments SET session_expires_at = now() - $2 * interval '1 millisecond' WHERE payment_id = $1`,
				payment.ID, (testPaymentGrace + time.Second).Milliseconds())
			tc.setup(t, tx, hold.ID)
			logs := captureLogs(t)
			_, _, err = p.StartPayment(ctx, userID, hold.ID)
			wantCode(t, err, tc.code)
			if status, hasPage := paymentState(t, tx, hold.ID); status != "failed" || !hasPage {
				t.Errorf("the abandoned payment: %s, page %v; want failed (committed), its page kept", status, hasPage)
			}
			wantAbandonedLogged(t, logs, hold.ID, paymentAbandoned)
			if strings.Contains(logs.String(), string(holdPaidAgain)) {
				t.Errorf("logs %q; want no %q: no new payment was opened", logs, holdPaidAgain)
			}
		})
	}
}
