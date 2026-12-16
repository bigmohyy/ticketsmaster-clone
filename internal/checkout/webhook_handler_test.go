package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/webhooksig"
)

// webhookSecret is the tests' PAYMENT_WEBHOOK_SECRET (fakepay's
// FAKEPAY_SECRET in production).
var webhookSecret = []byte("0123456789abcdef0123456789abcdef")

// postWebhook sends body to the webhook handler with the given signature
// header (empty: none).
func postWebhook(h *WebhookHandler, body, signature string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/fakepay", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if signature != "" {
		req.Header.Set(webhooksig.Header, signature)
	}
	rec := httptest.NewRecorder()
	h.Receive(rec, req)
	return rec
}

// eventBody is a provider event as fakepay sends it (fakepay's (h)).
func eventBody(id, typ, ref string, cents int64, paidAt *time.Time) string {
	data := map[string]any{"reference": ref, "session_id": "cs_" + ref, "amount_cents": cents, "currency": "USD"}
	if paidAt != nil {
		data["paid_at"] = paidAt.UTC().Format(time.RFC3339Nano)
	}
	b, _ := json.Marshal(map[string]any{"id": id, "type": typ, "created": time.Now().UTC(), "data": data, "extra": "ignored"})
	return string(b)
}

// The webhook over HTTP (D3, D16): a signed success is applied (200,
// "processed"), its redelivery 200 "duplicate". Refused before any
// parsing: no signature, another secret, a timestamp past the 5-minute
// tolerance, a changed body (401 invalid_signature); no secret configured
// (401 for everything). Then: a body over 64 KiB (400 body_too_large),
// signed garbage (400 invalid_json), a success without paid_at (200
// "ignored": it can never be valid, follow-up 2 of build step 4, item 5).
// A refund before its success is parked (200 "parked") and ends the
// pending payment and its hold (follow-up 2, item 1); the success then
// refunds it (200 "processed").
func TestWebhookHandler(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 2)
	p := newTestPayments(t, tx, &fakeProvider{})
	h := NewWebhookHandler(p, webhookSecret, 10)
	_, hold, payment, ref := paying(t, tx, p, f, "http_buyer", f.tickets[0])
	now := time.Now()
	sign := func(body string) string { return webhooksig.Sign(webhookSecret, now, []byte(body)) }

	paid := now.Add(-time.Second)
	success := eventBody(eventID("http-success"), EventPaymentSucceeded, ref, payment.AmountCents, &paid)
	for name, sig := range map[string]string{
		"no signature":   "",
		"another secret": webhooksig.Sign([]byte("another-secret-another-secret-12"), now, []byte(success)),
		"too old":        webhooksig.Sign(webhookSecret, now.Add(-webhooksig.Tolerance-time.Second), []byte(success)),
		"changed body":   sign(success + " "), // signed for another body
		"malformed":      "t=abc,v1=zz",
	} {
		logs := captureLogs(t)
		rec := postWebhook(h, success, sig)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"code":"invalid_signature"`) {
			t.Errorf("%s: %d %s; want 401 invalid_signature", name, rec.Code, rec.Body)
		}
		if got := logs.String(); sig != "" && strings.Contains(got, sig) || strings.Contains(got, ref) {
			t.Errorf("%s: the log repeats the header or the body: %q", name, got)
		}
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusActive {
		t.Fatalf("after refused events: the hold %s; want still active", st)
	}
	// No secret configured: everything refused, even an event signed with
	// an empty key (which an HMAC with no key would accept).
	for name, sig := range map[string]string{"signed": sign(success), "signed with an empty key": webhooksig.Sign(nil, now, []byte(success))} {
		if rec := postWebhook(NewWebhookHandler(p, nil, 10), success, sig); rec.Code != http.StatusUnauthorized {
			t.Errorf("no secret configured, %s: %d; want 401", name, rec.Code)
		}
	}

	rec := postWebhook(h, success, sign(success))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"result":"processed"}` {
		t.Fatalf("a signed success: %d %s; want 200 processed", rec.Code, rec.Body)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusConverted {
		t.Errorf("the hold: %s; want converted", st)
	}
	if rec := postWebhook(h, success, sign(success)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"duplicate"`) {
		t.Errorf("its redelivery: %d %s; want 200 duplicate", rec.Code, rec.Body)
	}

	// A refund before its success, another fan's hold: 200 parked, the
	// payment failed and the hold released; the success then refunds it.
	_, hold2, payment2, ref2 := paying(t, tx, p, f, "http_refunded", f.tickets[1])
	refund := eventBody(eventID("http-refund"), EventPaymentRefunded, ref2, payment2.AmountCents, nil)
	rec = postWebhook(h, refund, sign(refund))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"result":"parked"}` {
		t.Errorf("a refund before its success: %d %s; want 200 parked", rec.Code, rec.Body)
	}
	if st, _ := holdStatus(t, tx, hold2.ID); st != statusReleased {
		t.Errorf("after the early refund: the hold %s; want released", st)
	}
	success2 := eventBody(eventID("http-success-2"), EventPaymentSucceeded, ref2, payment2.AmountCents, &paid)
	if rec := postWebhook(h, success2, sign(success2)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"processed"`) {
		t.Errorf("its success: %d %s; want 200 processed", rec.Code, rec.Body)
	}
	if got := readPayment(t, tx, payment2.ID); got.Status != paymentRefunded || got.Orders != 0 {
		t.Errorf("the payment: %+v; want refunded by the parked refund, no order", got)
	}
	// The parked refund redelivered: stored already, a duplicate.
	if rec := postWebhook(h, refund, sign(refund)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"duplicate"`) {
		t.Errorf("the refund redelivered: %d %s; want 200 duplicate", rec.Code, rec.Body)
	}

	big := `{"id":"` + strings.Repeat("x", 64<<10) + `"}` // the decided 64 KiB, not the constant: a test of it
	if rec := postWebhook(h, big, sign(big)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"body_too_large"`) {
		t.Errorf("a body over 64 KiB: %d %s; want 400 body_too_large", rec.Code, rec.Body)
	}
	garbage := `not json`
	if rec := postWebhook(h, garbage, sign(garbage)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"invalid_json"`) {
		t.Errorf("signed garbage: %d %s; want 400 invalid_json", rec.Code, rec.Body)
	}
	noTime := eventBody(eventID("http-no-time"), EventPaymentSucceeded, ref, payment.AmountCents, nil)
	if rec := postWebhook(h, noTime, sign(noTime)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ignored"`) {
		t.Errorf("a success without paid_at: %d %s; want 200 ignored", rec.Code, rec.Body)
	}
}

// bodyReading is a request body that never ends until closed, and says
// when its handler starts reading it.
type bodyReading struct {
	*io.PipeReader
	once    sync.Once
	reading chan struct{}
}

func (b *bodyReading) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.reading) })
	return b.PipeReader.Read(p)
}

// The webhook's own pool (WEBHOOK_MAX_CONCURRENT) is taken only around
// applying a signed event (follow-up of build step 4, item 1): reading a
// body and checking its signature hold no slot. With a pool of 1:
//   - bodies that never end don't keep a signed event out;
//   - with the slot applying an event, another signed event gets 429
//     webhook_busy with Retry-After, a forged one still its 401, and once
//     the slot is free a signed event is applied again.
func TestWebhookPoolTakenOnlyToApplyAnEvent(t *testing.T) {
	signed := func(id string) (string, string) {
		body := eventBody(id, EventPaymentFailed, "pay_pool", 100, nil)
		return body, webhooksig.Sign(webhookSecret, time.Now(), []byte(body))
	}
	t.Run("bodies that never end", func(t *testing.T) {
		h := NewWebhookHandler(nil, webhookSecret, 1)
		h.handle = func(context.Context, ProviderEvent) (EventResult, error) { return EventProcessed, nil }
		var wg sync.WaitGroup
		defer wg.Wait()
		for range 3 {
			pr, pw := io.Pipe()
			defer pw.Close() // before wg.Wait: deferred calls run last-in first-out
			body := &bodyReading{PipeReader: pr, reading: make(chan struct{})}
			wg.Add(1)
			go func() {
				defer wg.Done()
				h.Receive(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/fakepay", body))
			}()
			select {
			case <-body.reading:
			case <-time.After(5 * time.Second):
				t.Fatal("a slow body was never read")
			}
		}
		body, sig := signed(eventID("pool-slow"))
		if rec := postWebhook(h, body, sig); rec.Code != http.StatusOK {
			t.Errorf("a signed event behind 3 bodies still being read: %d %s; want 200 (the pool of 1 free)", rec.Code, rec.Body)
		}
	})
	t.Run("the slot applying an event", func(t *testing.T) {
		h := NewWebhookHandler(nil, webhookSecret, 1)
		applying, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		h.handle = func(context.Context, ProviderEvent) (EventResult, error) {
			if calls.Add(1) == 1 {
				close(applying)
				<-release
			}
			return EventProcessed, nil
		}
		done := make(chan *httptest.ResponseRecorder)
		go func() {
			body, sig := signed(eventID("pool-first"))
			done <- postWebhook(h, body, sig)
		}()
		select {
		case <-applying:
		case <-time.After(5 * time.Second):
			t.Fatal("the first event was never applied")
		}
		body, sig := signed(eventID("pool-second"))
		rec := postWebhook(h, body, sig)
		if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"code":"webhook_busy"`) || rec.Header().Get("Retry-After") != "1" {
			t.Errorf("a second signed event: %d %s, Retry-After %q; want 429 webhook_busy, Retry-After 1", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
		}
		if rec := postWebhook(h, body, "t=1,v1=00"); rec.Code != http.StatusUnauthorized {
			t.Errorf("a forged event: %d; want 401 (no slot needed to refuse it)", rec.Code)
		}
		close(release)
		if rec := <-done; rec.Code != http.StatusOK {
			t.Errorf("the first event: %d %s; want 200", rec.Code, rec.Body)
		}
		body, sig = signed(eventID("pool-third"))
		if rec := postWebhook(h, body, sig); rec.Code != http.StatusOK {
			t.Errorf("a signed event after the slot freed: %d %s; want 200", rec.Code, rec.Body)
		}
		if got := calls.Load(); got != 2 {
			t.Errorf("events applied: %d; want 2 (the busy one refused before applying)", got)
		}
	})
	t.Run("a failed event gives its slot back", func(t *testing.T) {
		// Follow-up 2, item 8: an error or a panic while applying still
		// frees the slot (the deferred release), so the pool of 1 never
		// stays full.
		h := NewWebhookHandler(nil, webhookSecret, 1)
		var calls atomic.Int32
		h.handle = func(context.Context, ProviderEvent) (EventResult, error) {
			switch calls.Add(1) {
			case 1:
				return "", errors.New("the database is down")
			case 2:
				panic("a bug while applying")
			}
			return EventProcessed, nil
		}
		body, sig := signed(eventID("pool-fails"))
		if rec := postWebhook(h, body, sig); rec.Code != http.StatusInternalServerError {
			t.Errorf("a failing event: %d %s; want 500", rec.Code, rec.Body)
		}
		func() {
			defer func() { _ = recover() }() // the server's Recover middleware answers 500
			postWebhook(h, body, sig)
		}()
		if rec := postWebhook(h, body, sig); rec.Code != http.StatusOK {
			t.Errorf("an event after a failed and a panicking one: %d %s; want 200 (the slot given back)", rec.Code, rec.Body)
		}
		if got := calls.Load(); got != 3 {
			t.Errorf("events applied: %d; want 3", got)
		}
	})
}

// Refused signatures are logged at most once per 10 seconds (anyone can
// call the URL), with the skipped count on the next line.
func TestWebhookHandlerThrottlesRefusalLogs(t *testing.T) {
	h := NewWebhookHandler(nil, webhookSecret, 10)
	logs := captureLogs(t)
	for range 5 {
		if rec := postWebhook(h, `{}`, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("no signature: %d; want 401", rec.Code)
		}
	}
	if n := strings.Count(logs.String(), "payment webhook refused"); n != 1 {
		t.Errorf("logged %d refusals; want 1 (throttled): %q", n, logs)
	}
}

// End to end in process: a payment started through StartPayment, paid,
// and its success sent the way fakepay sends it (signed at send time,
// over HTTP) converts the hold.
func TestWebhookOverHTTPConverts(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 2)
	p := newTestPayments(t, tx, &fakeProvider{})
	srv := httptest.NewServer(http.HandlerFunc(NewWebhookHandler(p, webhookSecret, 10).Receive))
	defer srv.Close()
	userID, hold, payment, ref := paying(t, tx, p, f, "e2e", f.tickets...)
	paid := time.Now()
	body := eventBody(eventID("e2e"), EventPaymentSucceeded, ref, payment.AmountCents, &paid)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(webhooksig.Header, webhooksig.Sign(webhookSecret, time.Now(), []byte(body)))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d; want 200", resp.StatusCode)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusConverted {
		t.Errorf("the hold: %s; want converted", st)
	}
	for _, id := range f.tickets {
		if s := readTicket(t, tx, id); s.Status != "sold" || *s.Owner != userID {
			t.Errorf("ticket %d: %+v; want sold to the fan", id, s)
		}
	}
}

// The event's shape (webhookEvent.Validate, review of build step 4, item
// 9; follow-up 2, item 5): for the four known types an id and our
// reference, each at most 255 characters, and paid_at on a success; an
// unknown type passes whatever its fields (D16). Over HTTP, a signed
// event of a bad shape is answered 200: it reaches the service with
// Malformed set (which stores it as ignored), never 400.
func TestWebhookEventValidate(t *testing.T) {
	long := strings.Repeat("x", maxEventField+1)
	paid := time.Now()
	event := func(id, typ, ref string) webhookEvent {
		var e webhookEvent
		e.ID, e.Type, e.Data.Reference = id, typ, ref
		if typ == EventPaymentSucceeded {
			e.Data.PaidAt = &paid
		}
		return e
	}
	noPaidAt := event("evt_1", EventPaymentSucceeded, "pay_x")
	noPaidAt.Data.PaidAt = nil
	for _, tc := range []struct {
		name string
		ev   webhookEvent
		ok   bool
	}{
		{"complete", event("evt_1", EventPaymentFailed, "pay_x"), true},
		{"a complete success", event("evt_1", EventPaymentSucceeded, "pay_x"), true},
		{"the longest fields", event(long[1:], EventPaymentFailed, long[1:]), true},
		{"an unknown type without a reference", event("evt_1", "payment.disputed", ""), true},
		{"an unknown type, a long reference", event("evt_1", "payment.disputed", long), true},
		{"an unknown type, no id", event("", "payment.disputed", "pay_x"), true},
		{"a long type", event(long, long, long), true}, // unknown
		{"no type", event("", "", ""), true},           // unknown
		{"no id", event("", EventPaymentFailed, "pay_x"), false},
		{"a long id", event(long, EventPaymentFailed, "pay_x"), false},
		{"no reference", event("evt_1", EventPaymentSucceeded, ""), false},
		{"a long reference", event("evt_1", EventPaymentFailed, long), false},
		{"a success without paid_at", noPaidAt, false},
	} {
		err := tc.ev.Validate()
		if tc.ok {
			if err != nil || tc.ev.malformed() != "" {
				t.Errorf("%s: %v; want valid", tc.name, err)
			}
			continue
		}
		if code, ok := asCode(err); !ok || code != "invalid_event" || tc.ev.malformed() == "" {
			t.Errorf("%s: %v; want invalid_event, and a Malformed message", tc.name, err)
		}
	}

	// Over HTTP: signed but shapeless, answered 200 with the service's
	// result, the event passed on with Malformed set.
	h := NewWebhookHandler(nil, webhookSecret, 10)
	var got ProviderEvent
	h.handle = func(_ context.Context, ev ProviderEvent) (EventResult, error) { got = ev; return EventIgnored, nil }
	body := eventBody("", EventPaymentFailed, "pay_x", 100, nil)
	rec := postWebhook(h, body, webhooksig.Sign(webhookSecret, time.Now(), []byte(body)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ignored"`) {
		t.Errorf("a signed event without an id: %d %s; want 200 ignored", rec.Code, rec.Body)
	}
	if !strings.Contains(got.Malformed, "id") {
		t.Errorf("the event passed on: %+v; want Malformed naming the id", got)
	}
}
