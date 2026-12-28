package fakepay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace/noop"
)

const testAPIKey = "test-api-key-at-least-32-characters-long"

type pinger struct{ err error }

func (p pinger) Ping(context.Context) error { return p.err }

// call sends a request to the router and decodes the JSON answer. key is
// sent as "Bearer <key>", unless it already has a scheme (a space).
func call(t *testing.T, h http.Handler, method, path, key, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" && !strings.Contains(key, " ") {
		key = "Bearer " + key
	}
	if key != "" {
		req.Header.Set("Authorization", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func errorCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

// The HTTP API end to end on the database: creating (201, then 200 for the
// same reference) and refunding need the API key (401 invalid_api_key
// without it or with another), completing and reading don't; bad fields are
// reported together (400); the session's JSON; health checks.
func TestRouter(t *testing.T) {
	tx := testTx(t)
	s := newTestService(t, tx, "http://merchant.test/webhook")
	h := NewRouter(s, testAPIKey, pinger{}, noop.NewTracerProvider())
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	create := `{"reference":"pay_http","amount_cents":12950,"currency":"USD","expires_at":"` + expires + `"}`

	for name, key := range map[string]string{"no key": "", "another key": "another-key-at-least-32-characters-long!!",
		"another scheme": "Basic " + testAPIKey, "no space": "Bearer" + testAPIKey} {
		if code, body := call(t, h, "POST", "/sessions", key, create); code != 401 || errorCode(body) != "invalid_api_key" {
			t.Errorf("create with %s: %d %v; want 401 invalid_api_key", name, code, body)
		}
	}
	code, body := call(t, h, "POST", "/sessions", "bearer "+testAPIKey, create) // the scheme in any case
	if code != 201 || body["status"] != "open" || body["amount_cents"] != float64(12950) || body["paid_at"] != nil ||
		body["url"] != "http://fakepay.test/sessions/"+body["id"].(string) || keys(body) != "amount_cents,created_at,currency,expires_at,id,paid_at,reference,status,url" {
		t.Fatalf("create: %d %v", code, body)
	}
	id := body["id"].(string)
	if code, again := call(t, h, "POST", "/sessions", testAPIKey, create); code != 200 || again["id"] != id {
		t.Errorf("create again: %d %v; want 200, the same session", code, again)
	}
	bad := `{"reference":"has space","amount_cents":-1,"currency":"usd","expires_at":"2000-01-01T00:00:00Z"}`
	if code, body := call(t, h, "POST", "/sessions", testAPIKey, bad); code != 400 || errorCode(body) != "validation_failed" {
		t.Errorf("bad fields: %d %v; want 400", code, body)
	} else if fields, _ := body["error"].(map[string]any)["fields"].(map[string]any); keys(fields) != "amount_cents,currency,reference" {
		t.Errorf("bad fields reported: %v", fields)
	}
	past := `{"reference":"pay_past","amount_cents":1,"currency":"USD","expires_at":"2000-01-01T00:00:00Z"}`
	if code, body := call(t, h, "POST", "/sessions", testAPIKey, past); code != 400 || errorCode(body) != "validation_failed" {
		t.Errorf("an expiry in the past: %d %v; want 400", code, body)
	}
	free := `{"reference":"pay_free","amount_cents":0,"currency":"USD","expires_at":"` + expires + `"}`
	if code, body := call(t, h, "POST", "/sessions", testAPIKey, free); code != 400 || errorCode(body) != "validation_failed" {
		t.Errorf("amount_cents 0: %d %v; want 400 (more than 0)", code, body)
	}

	if code, body := call(t, h, "GET", "/sessions/"+id, "", ""); code != 200 || body["id"] != id {
		t.Errorf("get without a key: %d %v; want 200 (the payment page)", code, body)
	}
	// The knobs' bounds, checked as integers (a huge one can't overflow
	// into a small duration).
	for knobs, want := range map[string]string{
		`"outcome":"maybe"`:                        "outcome",
		`"fail_first_deliveries":6`:                "fail_first_deliveries",
		`"fail_first_deliveries":-1`:               "fail_first_deliveries",
		`"webhook_delay_seconds":3601`:             "webhook_delay_seconds",
		`"webhook_delay_seconds":-1`:               "webhook_delay_seconds",
		`"webhook_delay_seconds":9223372036854775`: "webhook_delay_seconds", // × 1 s overflows a Duration
		`"hold_back_seconds":3601`:                 "hold_back_seconds",
		`"hold_back_seconds":9223372036854775807`:  "hold_back_seconds",
	} {
		body := `{"outcome":"succeeded",` + knobs + `}`
		if knobs[:9] == `"outcome"` {
			body = `{` + knobs + `}`
		}
		code, got := call(t, h, "POST", "/sessions/"+id+"/complete", "", body)
		fields, _ := got["error"].(map[string]any)["fields"].(map[string]any)
		if code != 400 || keys(fields) != want {
			t.Errorf("complete with %s: %d %v; want 400 naming %s", knobs, code, got, want)
		}
	}
	if s, _ := s.GetSession(context.Background(), id); s.Status != StatusOpen {
		t.Fatalf("after the refused completions: %s; want open", s.Status)
	}
	if code, body := call(t, h, "POST", "/sessions/"+id+"/refund", testAPIKey, ""); code != 409 || errorCode(body) != "session_not_paid" {
		t.Errorf("refund before paying: %d %v; want 409", code, body)
	}
	if code, body := call(t, h, "POST", "/sessions/"+id+"/complete", "", `{"outcome":"succeeded","send_twice":true,"fail_first_deliveries":5,"webhook_delay_seconds":3600,"hold_back_seconds":3600}`); code != 200 || body["status"] != "paid" || body["paid_at"] == nil {
		t.Errorf("complete without a key: %d %v; want 200 paid", code, body)
	}
	if code, body := call(t, h, "POST", "/sessions/"+id+"/complete", "", `{"outcome":"succeeded"}`); code != 409 || errorCode(body) != "session_not_open" {
		t.Errorf("complete again: %d %v; want 409", code, body)
	}
	if code, _ := call(t, h, "POST", "/sessions/"+id+"/refund", "", ""); code != 401 {
		t.Errorf("refund without a key: %d; want 401", code)
	}
	if code, body := call(t, h, "POST", "/sessions/"+id+"/refund", testAPIKey, ""); code != 200 || body["status"] != "refunded" {
		t.Errorf("refund: %d %v; want 200 refunded", code, body)
	}
	if code, body := call(t, h, "GET", "/sessions/cs_nope", "", ""); code != 404 || errorCode(body) != "session_not_found" {
		t.Errorf("an unknown session: %d %v; want 404", code, body)
	}

	// Enabling the endpoint and resending an event need the API key.
	for _, path := range []string{"/endpoint/enable", "/events/evt_nope/resend"} {
		if code, _ := call(t, h, "POST", path, "", ""); code != 401 {
			t.Errorf("%s without a key: %d; want 401", path, code)
		}
	}
	if code, body := call(t, h, "POST", "/endpoint/enable", testAPIKey, ""); code != 200 || body["disabled"] != false || body["endpoint_id"] != float64(s.endpointID) {
		t.Errorf("enable: %d %v", code, body)
	}
	if code, body := call(t, h, "POST", "/events/evt_nope/resend", testAPIKey, ""); code != 404 || errorCode(body) != "event_not_found" {
		t.Errorf("resend an unknown event: %d %v; want 404", code, body)
	}
	var pending string // the success event (the refund's has the same created_at)
	for _, ev := range events(t, tx, id) {
		if ev.Type == EventSucceeded {
			pending = ev.ID
		}
	}
	if code, body := call(t, h, "POST", "/events/"+pending+"/resend", testAPIKey, ""); code != 409 || errorCode(body) != "event_pending" {
		t.Errorf("resend a pending event: %d %v; want 409", code, body)
	}
	exec(t, tx, `UPDATE fakepay.outbox SET status = 'exhausted' WHERE id = $1`, pending)
	if code, body := call(t, h, "POST", "/events/"+pending+"/resend", testAPIKey, ""); code != 200 || body["status"] != "pending" || body["type"] != EventSucceeded {
		t.Errorf("resend an exhausted event: %d %v; want 200 pending", code, body)
	}

	if code, _ := call(t, h, "GET", "/healthz", "", ""); code != 200 {
		t.Errorf("/healthz: %d", code)
	}
	if code, _ := call(t, h, "GET", "/readyz", "", ""); code != 200 {
		t.Errorf("/readyz: %d", code)
	}
	if code, _ := call(t, NewRouter(s, testAPIKey, pinger{errors.New("down")}, noop.NewTracerProvider()), "GET", "/readyz", "", ""); code != 503 {
		t.Errorf("/readyz with the database down: %d; want 503", code)
	}
}
