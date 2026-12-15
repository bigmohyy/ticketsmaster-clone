package checkout

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// The payments endpoints over HTTP: POST /payments 201 with Location and
// the payment's shape, then 200 for the repeat; GET 200, another fan's
// 404; a bad body or path 400; no fan 401 (RequireUser answers first in
// the real router).
func TestPaymentsHandler(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	userID, hold := heldFor(t, tx, f, "http", f.tickets[0])
	other := f.user(t, tx, "http_other")
	h := NewPaymentsHandler(newTestPayments(t, tx, &fakeProvider{}))
	router := chi.NewRouter()
	router.Post("/payments", h.StartPayment)
	router.Get("/payments/{payment_id}", h.GetPayment)
	call := func(method, path, body string, fan int64) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if fan != 0 {
			req = req.WithContext(reqctx.WithUserID(req.Context(), fan))
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	body := `{"hold_id":` + strconv.FormatInt(hold.ID, 10) + `}`

	rec := call(http.MethodPost, "/payments", body, userID)
	var got map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	id := int64(got["payment_id"].(float64))
	if rec.Code != http.StatusCreated || rec.Header().Get("Location") != "/api/v1/payments/"+strconv.FormatInt(id, 10) ||
		keys(got) != "amount,checkout_url,created_at,currency,expires_at,hold_id,order_id,payment_id,status" || got["order_id"] != nil ||
		got["status"] != "pending" || got["amount"] != float64(5000) || got["currency"] != "USD" || got["checkout_url"] == nil {
		t.Fatalf("POST: %d %s %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	if rec := call(http.MethodPost, "/payments", body, userID); rec.Code != http.StatusOK {
		t.Errorf("the repeat: %d %s; want 200, the same payment", rec.Code, rec.Body)
	}
	path := "/payments/" + strconv.FormatInt(id, 10)
	if rec := call(http.MethodGet, path, "", userID); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"pending"`) {
		t.Errorf("GET: %d %s", rec.Code, rec.Body)
	}
	for name, tc := range map[string]struct {
		method, path, body string
		fan                int64
		status             int
		code               string
	}{
		"another fan's payment": {http.MethodGet, path, "", other, 404, "payment_not_found"},
		"another fan's hold":    {http.MethodPost, "/payments", body, other, 404, "hold_not_found"},
		"a bad payment ID":      {http.MethodGet, "/payments/abc", "", userID, 400, "invalid_payment_id"},
		"a zero payment ID":     {http.MethodGet, "/payments/0", "", userID, 400, "invalid_payment_id"},
		"no hold_id":            {http.MethodPost, "/payments", `{}`, userID, 400, "validation_failed"},
		"an unknown field":      {http.MethodPost, "/payments", `{"hold_id":1,"amount":1}`, userID, 400, ""},
		"no fan (POST)":         {http.MethodPost, "/payments", body, 0, 401, "unauthenticated"},
		"no fan (GET)":          {http.MethodGet, path, "", 0, 401, "unauthenticated"},
	} {
		rec := call(tc.method, tc.path, tc.body, tc.fan)
		if rec.Code != tc.status || (tc.code != "" && !strings.Contains(rec.Body.String(), `"code":"`+tc.code+`"`)) {
			t.Errorf("%s: %d %s; want %d %s", name, rec.Code, rec.Body, tc.status, tc.code)
		}
	}
}

// The provider down over HTTP (D14): 503 with Retry-After in seconds and
// the code; a refused session 409 payment_not_started; a free hold 409
// free_order_not_supported.
func TestPaymentsHandlerProviderAnswers(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 3)
	provider := &fakeProvider{}
	h := NewPaymentsHandler(newTestPayments(t, tx, provider))
	post := func(fan, holdID int64) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/payments", strings.NewReader(`{"hold_id":`+strconv.FormatInt(holdID, 10)+`}`))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(reqctx.WithUserID(req.Context(), fan))
		rec := httptest.NewRecorder()
		h.StartPayment(rec, req)
		return rec
	}

	provider.setErr(errors.Join(ErrProviderUnavailable, errors.New("connection refused")))
	fan, hold := heldFor(t, tx, f, "http_down", f.tickets[0])
	rec := post(fan, hold.ID)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "5" ||
		!strings.Contains(rec.Body.String(), `"code":"payment_provider_unavailable"`) || strings.Contains(rec.Body.String(), "connection refused") {
		t.Errorf("provider down: %d, Retry-After %q, %s; want 503, 5, the code, no cause", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}

	provider.setErr(&ProviderRefusedError{Status: 401, Code: "invalid_api_key"})
	fan, hold = heldFor(t, tx, f, "http_refused", f.tickets[1])
	if rec := post(fan, hold.ID); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"payment_not_started"`) ||
		strings.Contains(rec.Body.String(), "invalid_api_key") {
		t.Errorf("refused: %d %s; want 409 payment_not_started, the provider's code not shown", rec.Code, rec.Body)
	}

	provider.setErr(nil)
	fan, hold = heldFor(t, tx, f, "http_free", f.tickets[2])
	exec(t, tx, `UPDATE tickets SET held_price = 0 WHERE hold_id = $1`, hold.ID)
	if rec := post(fan, hold.ID); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"free_order_not_supported"`) {
		t.Errorf("free: %d %s; want 409 free_order_not_supported", rec.Code, rec.Body)
	}
}

// A provider that promises a body (Content-Length) and drops the
// connection halfway through it: the real HTTPProvider reads a broken
// answer, which is the provider being unavailable, so the fan gets 503
// payment_provider_unavailable with Retry-After, not a 500, and the
// payment stays pending for the retry (polish round, item 6).
func TestPaymentsHandlerProviderDropsTheConnection(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"cs_`)
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	defer provider.Close()

	tx := testTx(t)
	f := newFixture(t, tx, 1)
	h := NewPaymentsHandler(newTestPayments(t, tx, NewHTTPProvider("fakepay", provider.URL, "k", 5*time.Second)))
	fan, hold := heldFor(t, tx, f, "http_dropped", f.tickets[0])
	req := httptest.NewRequest(http.MethodPost, "/payments", strings.NewReader(`{"hold_id":`+strconv.FormatInt(hold.ID, 10)+`}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(reqctx.WithUserID(req.Context(), fan))
	rec := httptest.NewRecorder()
	h.StartPayment(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "5" ||
		!strings.Contains(rec.Body.String(), `"code":"payment_provider_unavailable"`) {
		t.Errorf("a dropped answer: %d, Retry-After %q, %s; want 503, 5, payment_provider_unavailable",
			rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
	if status, hasPage := paymentState(t, tx, hold.ID); status != "pending" || hasPage {
		t.Errorf("the payment: %s, page %v; want pending without a page (the retry calls again)", status, hasPage)
	}
}

// keys returns a JSON object's keys, sorted, joined by commas.
func keys(m map[string]any) string {
	return strings.Join(slices.Sorted(maps.Keys(m)), ",")
}
