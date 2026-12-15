package fakepay

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// wantCode fails unless err is the apperr with code.
func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if e, ok := apperr.As(err); !ok || e.Code != code {
		t.Errorf("error %v; want %s", err, code)
	}
}

// A merchant's reference is its idempotency key (decided 2026-12-14, (c)):
// the same reference again returns the same session, unchanged (a later
// expiry ignored); with another amount or currency, 409
// idempotency_conflict. Another reference is another session. Each
// session's ID is cs_ + 26 base32 characters, its URL under the public URL.
func TestCreateSessionIsIdempotentByReference(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	s := newTestService(t, tx, "http://merchant.test/webhook")
	first := openSession(t, s, "pay_1", 12950)
	if !strings.HasPrefix(first.ID, "cs_") || len(first.ID) != 3+26 || first.URL != "http://fakepay.test/sessions/"+first.ID ||
		first.Status != StatusOpen || first.PaidAt != nil {
		t.Errorf("a new session: %+v", first)
	}

	again, created, err := s.CreateSession(ctx, CreateSessionInput{Reference: "pay_1", AmountCents: 12950, Currency: "USD", ExpiresAt: time.Now().Add(2 * time.Hour)})
	if err != nil || created || again.ID != first.ID || !again.ExpiresAt.Equal(first.ExpiresAt) {
		t.Errorf("the same reference again: %+v, created %v, %v; want the first session, unchanged", again, created, err)
	}
	for _, in := range []CreateSessionInput{
		{Reference: "pay_1", AmountCents: 100, Currency: "USD", ExpiresAt: time.Now().Add(time.Hour)},
		{Reference: "pay_1", AmountCents: 12950, Currency: "EUR", ExpiresAt: time.Now().Add(time.Hour)},
	} {
		_, _, err := s.CreateSession(ctx, in)
		wantCode(t, err, "idempotency_conflict")
	}
	if other := openSession(t, s, "pay_2", 12950); other.ID == first.ID {
		t.Error("another reference got the same session")
	}
}

// Completing a session (succeeded: paid with paid_at; declined) changes it
// and queues the event reporting it in one transaction, due at once, one
// copy, no knob; the body is exactly {id, type, created, data} and paid_at
// is only on payment.succeeded (decided 2026-12-14, (h)).
func TestCompleteSession(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	s := newTestService(t, tx, "http://merchant.test/webhook")

	paid := openSession(t, s, "pay_paid", 12950)
	done, err := s.CompleteSession(ctx, paid.ID, OutcomeSucceeded, Knobs{})
	if err != nil || done.Status != StatusPaid || done.PaidAt == nil {
		t.Fatalf("succeeded: %+v, %v; want paid with paid_at", done, err)
	}
	evs := events(t, tx, paid.ID)
	if len(evs) != 1 || evs[0].Type != EventSucceeded || evs[0].Status != "pending" || evs[0].DueIn > 0 ||
		evs[0].Copies != 1 || evs[0].FailFirst != 0 || evs[0].Held || evs[0].WindowLeft != testPolicy.RetryWindow {
		t.Fatalf("the success event: %+v", evs)
	}
	ev := evs[0]
	data, _ := ev.Payload["data"].(map[string]any)
	if keys(ev.Payload) != "created,data,id,type" || ev.Payload["id"] != ev.ID || !strings.HasPrefix(ev.ID, "evt_") ||
		ev.Payload["type"] != EventSucceeded || keys(data) != "amount_cents,currency,paid_at,reference,session_id" ||
		data["reference"] != "pay_paid" || data["session_id"] != paid.ID || data["amount_cents"] != float64(12950) || data["currency"] != "USD" {
		t.Errorf("the success event's body: %v", ev.Payload)
	}

	declined := openSession(t, s, "pay_declined", 500)
	if done, err := s.CompleteSession(ctx, declined.ID, OutcomeDeclined, Knobs{}); err != nil || done.Status != StatusDeclined || done.PaidAt != nil {
		t.Errorf("declined: %+v, %v; want declined, no paid_at", done, err)
	}
	if evs := events(t, tx, declined.ID); len(evs) != 1 || evs[0].Type != EventFailed {
		t.Errorf("the declined event: %+v; want payment.failed", evs)
	} else if data, _ := evs[0].Payload["data"].(map[string]any); keys(data) != "amount_cents,currency,reference,session_id" {
		t.Errorf("payment.failed's data: %v; want no paid_at", data)
	}

	// Only once; not past its expiry (the session stays open: the expiry
	// job ends it); unknown sessions.
	_, err = s.CompleteSession(ctx, paid.ID, OutcomeSucceeded, Knobs{})
	wantCode(t, err, "session_not_open")
	late := openSession(t, s, "pay_late", 500)
	exec(t, tx, `UPDATE fakepay.sessions SET expires_at = now() WHERE id = $1`, late.ID)
	_, err = s.CompleteSession(ctx, late.ID, OutcomeSucceeded, Knobs{})
	wantCode(t, err, "session_expired")
	if got, _ := s.GetSession(ctx, late.ID); got.Status != StatusOpen || len(events(t, tx, late.ID)) != 0 {
		t.Errorf("a session completed past its expiry: %s, %d events; want open, none", got.Status, len(events(t, tx, late.ID)))
	}
	_, err = s.CompleteSession(ctx, "cs_nope", OutcomeSucceeded, Knobs{})
	wantCode(t, err, "session_not_found")
	// The outcome is checked by the service too, not only by the handler.
	other := openSession(t, s, "pay_other_outcome", 500)
	_, err = s.CompleteSession(ctx, other.ID, "refunded", Knobs{})
	wantCode(t, err, "validation_failed")
	if got, _ := s.GetSession(ctx, other.ID); got.Status != StatusOpen {
		t.Errorf("after an unknown outcome: %s; want open", got.Status)
	}
	_, err = s.GetSession(ctx, "cs_nope")
	wantCode(t, err, "session_not_found")
}

// The knobs land on the event: the delay, two copies, the failures to
// simulate, held back (for a minute: its retry window counts from then). And the session's change and its event are one
// transaction: an event that can't be queued (a negative fail_first, refused
// by the table) leaves the session open.
func TestCompleteSessionKnobsAndAtomicity(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	s := newTestService(t, tx, "http://merchant.test/webhook")
	session := openSession(t, s, "pay_knobs", 12950)
	if _, err := s.CompleteSession(ctx, session.ID, OutcomeSucceeded, Knobs{FailFirst: -1}); err == nil {
		t.Fatal("an event the outbox refuses: no error")
	}
	if got, _ := s.GetSession(ctx, session.ID); got.Status != StatusOpen || len(events(t, tx, session.ID)) != 0 {
		t.Fatalf("after the failed completion: %s, %d events; want open, none", got.Status, len(events(t, tx, session.ID)))
	}

	if _, err := s.CompleteSession(ctx, session.ID, OutcomeSucceeded, Knobs{FailFirst: 6}); err == nil {
		t.Fatal("fail_first 6: no error; want the table's limit of 5")
	}
	if _, err := s.CompleteSession(ctx, session.ID, OutcomeSucceeded, Knobs{WebhookDelay: 30 * time.Second, SendTwice: true, FailFirst: 2, HoldBack: time.Minute}); err != nil {
		t.Fatal(err)
	}
	ev := events(t, tx, session.ID)[0]
	if ev.DueIn != 30*time.Second || ev.Copies != 2 || ev.FailFirst != 2 || !ev.Held || ev.HeldFor != time.Minute ||
		ev.WindowLeft != time.Minute+testPolicy.RetryWindow {
		t.Errorf("the knobs on the event: %+v", ev)
	}
}

// A paid session can be refunded (payment.refunded, without paid_at); a
// second refund returns it unchanged and sends nothing; anything else is
// 409 session_not_paid.
// A service touches only its own endpoint's sessions (build step 3's last
// review, item 2): another endpoint's service can't read, complete or
// refund one (404 session_not_found), and the session is left as it was.
func TestSessionsBelongToTheirEndpoint(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	mine := newTestService(t, tx, "http://merchant.test/webhook")
	other := newTestService(t, tx, "http://other.test/webhook")
	session := openSession(t, mine, "pay_mine", 12950)

	_, err := other.GetSession(ctx, session.ID)
	wantCode(t, err, "session_not_found")
	_, err = other.CompleteSession(ctx, session.ID, OutcomeSucceeded, Knobs{})
	wantCode(t, err, "session_not_found")
	if got, err := mine.GetSession(ctx, session.ID); err != nil || got.Status != StatusOpen || len(events(t, tx, session.ID)) != 0 {
		t.Fatalf("after another endpoint's complete: %+v, %v, %d events; want open, none", got, err, len(events(t, tx, session.ID)))
	}

	if _, err := mine.CompleteSession(ctx, session.ID, OutcomeSucceeded, Knobs{}); err != nil {
		t.Fatal(err)
	}
	_, err = other.RefundSession(ctx, session.ID)
	wantCode(t, err, "session_not_found")
	if got, err := mine.GetSession(ctx, session.ID); err != nil || got.Status != StatusPaid || len(events(t, tx, session.ID)) != 1 {
		t.Errorf("after another endpoint's refund: %+v, %v, %d events; want paid, one event", got, err, len(events(t, tx, session.ID)))
	}
}

func TestRefundSession(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	s := newTestService(t, tx, "http://merchant.test/webhook")
	session := openSession(t, s, "pay_refund", 12950)
	_, err := s.RefundSession(ctx, session.ID)
	wantCode(t, err, "session_not_paid")
	if _, err := s.CompleteSession(ctx, session.ID, OutcomeSucceeded, Knobs{}); err != nil {
		t.Fatal(err)
	}
	refunded, err := s.RefundSession(ctx, session.ID)
	if err != nil || refunded.Status != StatusRefunded || refunded.PaidAt == nil {
		t.Fatalf("refund: %+v, %v; want refunded (paid_at kept)", refunded, err)
	}
	if again, err := s.RefundSession(ctx, session.ID); err != nil || again.Status != StatusRefunded {
		t.Errorf("refund again: %+v, %v; want it unchanged", again, err)
	}
	// One transaction: both events have the same created_at, so they are
	// told apart by type.
	evs := events(t, tx, session.ID)
	var refund *outboxRow
	for i := range evs {
		if evs[i].Type == EventRefunded {
			refund = &evs[i]
		}
	}
	if len(evs) != 2 || refund == nil {
		t.Fatalf("events: %+v; want succeeded and one refunded", evs)
	}
	if data, _ := refund.Payload["data"].(map[string]any); keys(data) != "amount_cents,currency,reference,session_id" {
		t.Errorf("payment.refunded's data: %v; want no paid_at", data)
	}
	_, err = s.RefundSession(ctx, "cs_nope")
	wantCode(t, err, "session_not_found")
}

// The expiry job ends every open session past its expiry, each with
// payment.expired, over as many batches as it takes (2 per batch here, 5
// due: three transactions); a session not yet due, or no longer open, is
// left alone; a second run finds nothing.
func TestExpireDue(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	s := newTestService(t, tx, "http://merchant.test/webhook")
	s.expireBatch = 2
	var due []string
	for _, ref := range []string{"pay_due1", "pay_due2", "pay_due3", "pay_due4", "pay_due5"} {
		due = append(due, openSession(t, s, ref, 100).ID)
	}
	later := openSession(t, s, "pay_later", 100)
	paid := openSession(t, s, "pay_paid_due", 100)
	if _, err := s.CompleteSession(ctx, paid.ID, OutcomeSucceeded, Knobs{}); err != nil {
		t.Fatal(err)
	}
	exec(t, tx, `UPDATE fakepay.sessions SET expires_at = now() - interval '1 second' WHERE id = ANY ($1)`, append(due, paid.ID))

	n, err := s.ExpireDue(ctx)
	if err != nil || n != len(due) {
		t.Fatalf("ExpireDue: %d, %v; want the %d due, over several batches", n, err, len(due))
	}
	for _, id := range due {
		got, _ := s.GetSession(ctx, id)
		if evs := events(t, tx, id); got.Status != StatusExpired || len(evs) != 1 || evs[0].Type != EventExpired {
			t.Errorf("a due session: %s, %+v; want expired with payment.expired", got.Status, evs)
		}
	}
	if got, _ := s.GetSession(ctx, later.ID); got.Status != StatusOpen {
		t.Errorf("a session not yet due: %s; want open", got.Status)
	}
	if got, _ := s.GetSession(ctx, paid.ID); got.Status != StatusPaid || len(events(t, tx, paid.ID)) != 1 {
		t.Errorf("a paid session past its expiry: %s; want paid, untouched", got.Status)
	}
	if n, err := s.ExpireDue(ctx); err != nil || n != 0 {
		t.Errorf("a second run: %d, %v; want nothing", n, err)
	}
	// Another endpoint's sessions are its own service's.
	other := NewService(tx, testEndpoint(t, tx, "http://other.test"), "http://fakepay.test", time.Hour)
	theirs := openSession(t, other, "pay_their_due", 100)
	exec(t, tx, `UPDATE fakepay.sessions SET expires_at = now() - interval '1 second' WHERE id = $1`, theirs.ID)
	if n, err := s.ExpireDue(ctx); err != nil || n != 0 {
		t.Errorf("with another endpoint's session due: %d, %v; want nothing expired", n, err)
	}
}

// EnsureEndpoint creates the endpoint with its fixed ID once, then points
// it at the new URL and secret and enables it again (a restart re-enables
// it): one upsert, never a second row. The test uses an ID of its own (a
// running fakepay's row 1 is never touched).
func TestEnsureEndpoint(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	var id int64
	if err := tx.QueryRow(ctx, `SELECT nextval('fakepay.endpoints_id_seq')`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id == EndpointID {
		t.Fatalf("the sequence handed out %d, fakepay's own endpoint ID", id)
	}
	if err := EnsureEndpoint(ctx, tx, id, "http://a.test/webhook", testSecret); err != nil {
		t.Fatal(err)
	}
	exec(t, tx, `UPDATE fakepay.endpoints SET disabled = true, consecutive_failures = 10, failing_since = now() WHERE id = $1`, id)
	if err := EnsureEndpoint(ctx, tx, id, "http://b.test/webhook", testSecret); err != nil {
		t.Fatal(err)
	}
	var url string
	var disabled, failing bool
	var failures, count int
	if err := tx.QueryRow(ctx, `SELECT url, disabled, failing_since IS NOT NULL, consecutive_failures,
		(SELECT count(*) FROM fakepay.endpoints WHERE id = $1) FROM fakepay.endpoints WHERE id = $1`, id).
		Scan(&url, &disabled, &failing, &failures, &count); err != nil {
		t.Fatal(err)
	}
	if url != "http://b.test/webhook" || disabled || failing || failures != 0 || count != 1 {
		t.Errorf("the endpoint: %s, disabled %v, failing %v, %d failures, %d rows; want the new URL, enabled, 0, one row", url, disabled, failing, failures, count)
	}
}

// A session's expiry is judged by the service's clock (moved from the
// handler in review): in the future, at most 24 hours ahead.
func TestCreateSessionExpiry(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	s := newTestService(t, tx, "http://merchant.test/webhook")
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	for name, tc := range map[string]struct {
		expires time.Time
		ok      bool
	}{
		"now":            {now, false},
		"in the past":    {now.Add(-time.Second), false},
		"a second ahead": {now.Add(time.Second), true},
		"24 hours ahead": {now.Add(24 * time.Hour), true},
		"over 24 hours":  {now.Add(24*time.Hour + time.Second), false},
	} {
		_, _, err := s.CreateSession(ctx, CreateSessionInput{Reference: "pay_exp_" + strings.ReplaceAll(name, " ", "_"), AmountCents: 100, Currency: "USD", ExpiresAt: tc.expires})
		if tc.ok && err != nil {
			t.Errorf("%s: %v; want created", name, err)
		}
		if !tc.ok {
			wantCode(t, err, "validation_failed")
		}
	}
}

// A retry with the identical body is answered with the existing session
// even once its expiry has passed (second review, item 4): the reference
// is looked up first, and only a new session's expiry is checked. Another
// amount is still 409.
func TestCreateSessionRetryAfterItsExpiry(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	s := newTestService(t, tx, "http://merchant.test/webhook")
	now := time.Now()
	s.now = func() time.Time { return now }
	in := CreateSessionInput{Reference: "pay_retry_late", AmountCents: 4200, Currency: "USD", ExpiresAt: now.Add(time.Minute)}
	first, created, err := s.CreateSession(ctx, in)
	if err != nil || !created {
		t.Fatal(first, created, err)
	}
	now = now.Add(2 * time.Minute) // the merchant retries after the expiry
	again, created, err := s.CreateSession(ctx, in)
	if err != nil || created || again.ID != first.ID {
		t.Errorf("a retry after the expiry: %+v, created %v, %v; want the same session %s", again, created, err, first.ID)
	}
	in.AmountCents = 4300
	_, _, err = s.CreateSession(ctx, in)
	wantCode(t, err, "idempotency_conflict")
}
