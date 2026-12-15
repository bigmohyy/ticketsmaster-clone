package checkout

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
// signed garbage (400 invalid_json), a success without paid_at (400
// invalid_event), a refund before its success (409 event_too_early).
func TestWebhookHandler(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	p := newTestPayments(t, tx, &fakeProvider{})
	h := NewWebhookHandler(p, webhookSecret)
	_, hold, payment, ref := paying(t, tx, p, f, "http_buyer", f.tickets[0])
	now := time.Now()
	sign := func(body string) string { return webhooksig.Sign(webhookSecret, now, []byte(body)) }

	refund := eventBody(eventID("http-refund"), EventPaymentRefunded, ref, payment.AmountCents, nil)
	rec := postWebhook(h, refund, sign(refund))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"event_too_early"`) {
		t.Errorf("a refund before its success: %d %s; want 409 event_too_early", rec.Code, rec.Body)
	}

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
		if rec := postWebhook(NewWebhookHandler(p, nil), success, sig); rec.Code != http.StatusUnauthorized {
			t.Errorf("no secret configured, %s: %d; want 401", name, rec.Code)
		}
	}

	rec = postWebhook(h, success, sign(success))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"result":"processed"}` {
		t.Fatalf("a signed success: %d %s; want 200 processed", rec.Code, rec.Body)
	}
	if st, _ := holdStatus(t, tx, hold.ID); st != statusConverted {
		t.Errorf("the hold: %s; want converted", st)
	}
	if rec := postWebhook(h, success, sign(success)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"duplicate"`) {
		t.Errorf("its redelivery: %d %s; want 200 duplicate", rec.Code, rec.Body)
	}
	// The refund redelivered after its success is processed now.
	if rec := postWebhook(h, refund, sign(refund)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"processed"`) {
		t.Errorf("the refund redelivered: %d %s; want 200 processed", rec.Code, rec.Body)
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
	if rec := postWebhook(h, noTime, sign(noTime)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"invalid_event"`) {
		t.Errorf("a success without paid_at: %d %s; want 400 invalid_event", rec.Code, rec.Body)
	}
}

// Refused signatures are logged at most once per 10 seconds (anyone can
// call the URL), with the skipped count on the next line.
func TestWebhookHandlerThrottlesRefusalLogs(t *testing.T) {
	h := NewWebhookHandler(nil, webhookSecret)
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
	srv := httptest.NewServer(http.HandlerFunc(NewWebhookHandler(p, webhookSecret).Receive))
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
// 9): an id and a type, each at most 255 characters, and our reference
// for the four known types; an unknown type needs none (it is ignored,
// 2xx). Over HTTP, a signed event of a bad shape is 400 invalid_event and
// never reaches the service.
func TestWebhookEventValidate(t *testing.T) {
	long := strings.Repeat("x", maxEventField+1)
	event := func(id, typ, ref string) webhookEvent {
		var e webhookEvent
		e.ID, e.Type, e.Data.Reference = id, typ, ref
		return e
	}
	for _, tc := range []struct {
		name string
		ev   webhookEvent
		ok   bool
	}{
		{"complete", event("evt_1", EventPaymentFailed, "pay_x"), true},
		{"the longest fields", event(long[1:], EventPaymentFailed, long[1:]), true},
		{"an unknown type without a reference", event("evt_1", "payment.disputed", ""), true},
		{"no id", event("", EventPaymentFailed, "pay_x"), false},
		{"a long id", event(long, EventPaymentFailed, "pay_x"), false},
		{"no type", event("evt_1", "", "pay_x"), false},
		{"a long type", event("evt_1", long, "pay_x"), false},
		{"no reference", event("evt_1", EventPaymentSucceeded, ""), false},
		{"a long reference", event("evt_1", EventPaymentFailed, long), false},
		{"an unknown type, a long reference", event("evt_1", "payment.disputed", long), false},
	} {
		err := tc.ev.Validate()
		if tc.ok {
			if err != nil {
				t.Errorf("%s: %v; want valid", tc.name, err)
			}
			continue
		}
		if code, ok := asCode(err); !ok || code != "invalid_event" {
			t.Errorf("%s: %v; want invalid_event", tc.name, err)
		}
	}

	// Over HTTP: signed but shapeless, refused before the service (which
	// would look up the reference).
	h := NewWebhookHandler(nil, webhookSecret)
	body := eventBody("", EventPaymentFailed, "pay_x", 100, nil)
	rec := postWebhook(h, body, webhooksig.Sign(webhookSecret, time.Now(), []byte(body)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"invalid_event"`) {
		t.Errorf("a signed event without an id: %d %s; want 400 invalid_event", rec.Code, rec.Body)
	}
}
