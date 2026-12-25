package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// ---- WriteJSON ----

func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	WriteJSON(rec, req, http.StatusCreated, map[string]int{"hold_id": 7})

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want 201", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if body := strings.TrimSpace(rec.Body.String()); body != `{"hold_id":7}` {
		t.Errorf("body = %s", body)
	}
}

func TestWriteJSONEncodeFailureIsClean500(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	WriteJSON(rec, req, http.StatusOK, make(chan int)) // channels can't be encoded

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	assertErrorCode(t, rec, "internal_error")
}

// ---- WriteError ----

func TestWriteErrorMapsKindsToStatus(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{apperr.Invalid("c", "m"), 400},
		{apperr.Unauthorized("c", "m"), 401},
		{apperr.Forbidden("c", "m"), 403},
		{apperr.NotFound("c", "m"), 404},
		{apperr.Conflict("c", "m"), 409},
		{apperr.Gone("c", "m"), 410},
		{fmt.Errorf("wrapped: %w", apperr.Conflict("c", "m")), 409},
	}
	for _, tt := range tests {
		rec := httptest.NewRecorder()
		WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil), tt.err)
		if rec.Code != tt.want {
			t.Errorf("%v: status = %d, want %d", tt.err, rec.Code, tt.want)
		}
	}
}

func TestWriteErrorSendsCodeMessageAndFields(t *testing.T) {
	rec := httptest.NewRecorder()
	err := apperr.InvalidFields(map[string]string{"end_date": "must not be before start_date"})

	WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil), err)

	var body ErrorBody
	if e := json.Unmarshal(rec.Body.Bytes(), &body); e != nil {
		t.Fatalf("response is not valid JSON: %v", e)
	}
	if body.Error.Code != "validation_failed" || body.Error.Fields["end_date"] == "" {
		t.Errorf("unexpected body: %+v", body)
	}
}

func TestWriteErrorSendsDetails(t *testing.T) {
	rec := httptest.NewRecorder()
	err := apperr.Conflict("tickets_unavailable", "Some tickets were just taken").
		WithDetails(map[string]any{"unavailable_ticket_ids": []int64{3, 5}})

	WriteError(rec, httptest.NewRequest(http.MethodPost, "/", nil), err)

	if rec.Code != http.StatusConflict {
		t.Errorf("status = %d; want 409", rec.Code)
	}
	want := `"details":{"unavailable_ticket_ids":[3,5]}`
	if !strings.Contains(rec.Body.String(), want) {
		t.Errorf("body = %s; want it to contain %s", rec.Body.String(), want)
	}

	// Without details, the key is left out.
	rec = httptest.NewRecorder()
	WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil), apperr.NotFound("hold_not_found", "Hold not found"))
	if strings.Contains(rec.Body.String(), "details") {
		t.Errorf("body = %s; want no details", rec.Body.String())
	}
}

func TestWriteErrorHidesInternalDetails(t *testing.T) {
	for _, err := range []error{
		errors.New("pq: password authentication failed for user mohy"),
		apperr.New(apperr.KindInternal, "x", "secret detail"),
		apperr.NotFound("order_not_found", "Order not found").WithCause(errors.New("password in a cause")),
	} {
		rec := httptest.NewRecorder()
		WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil), err)

		if strings.Contains(rec.Body.String(), "password") || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("internal details leaked to the client: %s", rec.Body.String())
		}
	}
}

// ---- DecodeJSON ----

type holdRequest struct {
	EventID   int64      `json:"event_id"`
	TicketIDs []int64    `json:"ticket_ids"`
	StartsAt  *time.Time `json:"starts_at"`
}

func decode(body string) (holdRequest, error) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return DecodeJSON[holdRequest](rec, req)
}

func TestDecodeJSONValid(t *testing.T) {
	got, err := decode(`{"event_id": 1, "ticket_ids": [10, 11]}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.EventID != 1 || len(got.TicketIDs) != 2 {
		t.Errorf("decoded wrong value: %+v", got)
	}
}

func TestDecodeJSONRejectsBadBodies(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantCode string
		wantText string // something the message or a field must mention
	}{
		{"empty", ``, "empty_body", "empty"},
		{"syntax", `{"event_id": 1,}`, "invalid_json", "position"},
		{"incomplete", `{"event_id": 1`, "invalid_json", "incomplete"},
		{"wrong type", `{"ticket_ids": "10"}`, "validation_failed", "ticket_ids"},
		{"unknown field", `{"ticket_idss": [10]}`, "validation_failed", "ticket_idss"},
		{"two values", `{"event_id": 1}{"event_id": 2}`, "invalid_json", "single"},
		{"not an object", `[1, 2]`, "invalid_json", "object"},
		{"not a time", `{"starts_at": "soon"}`, "invalid_json", "RFC 3339"},
		{"a time without a zone", `{"starts_at": "2027-01-02T15:04:05"}`, "invalid_json", "RFC 3339"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decode(tt.body)

			e, ok := apperr.As(err)
			if !ok {
				t.Fatalf("want an apperr, got %v", err)
			}
			if e.Kind != apperr.KindInvalid || e.Code != tt.wantCode {
				t.Errorf("got kind %s code %q, want invalid %q", e.Kind, e.Code, tt.wantCode)
			}
			text := e.Message + fmt.Sprint(e.Fields)
			if !strings.Contains(text, tt.wantText) {
				t.Errorf("error should mention %q, got: %s", tt.wantText, text)
			}
		})
	}
}

func TestDecodeJSONRejectsLargeBodies(t *testing.T) {
	big := `{"ticket_ids": [` + strings.Repeat("1,", MaxBodyBytes) + `1]}`

	_, err := decode(big)

	if e, ok := apperr.As(err); !ok || e.Code != "body_too_large" {
		t.Errorf("want body_too_large, got %v", err)
	}
}

// DecodeJSONMax refuses a body over its own limit, even one DecodeJSON
// would accept, and accepts one at the limit.
func TestDecodeJSONMaxUsesItsLimit(t *testing.T) {
	body := `{"event_id": 1, "ticket_ids": [10, 11]}`
	decodeMax := func(limit int64) error {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		_, err := DecodeJSONMax[holdRequest](httptest.NewRecorder(), req, limit)
		return err
	}
	if err := decodeMax(int64(len(body))); err != nil {
		t.Errorf("a body at the limit: %v; want accepted", err)
	}
	if e, ok := apperr.As(decodeMax(int64(len(body) - 1))); !ok || e.Code != "body_too_large" {
		t.Errorf("a body one byte over the limit: want body_too_large, got %v", e)
	}

	// The excess after a complete value: still body_too_large, not
	// "a single JSON value"; within the limit, trailing data is invalid_json.
	for _, tc := range []struct{ trailing, code string }{
		{strings.Repeat(" ", 100), "body_too_large"},
		{"x", "invalid_json"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body+tc.trailing))
		req.Header.Set("Content-Type", "application/json")
		_, err := DecodeJSONMax[holdRequest](httptest.NewRecorder(), req, int64(len(body)+10))
		if e, ok := apperr.As(err); !ok || e.Code != tc.code {
			t.Errorf("%d bytes after the value: %v; want %s", len(tc.trailing), err, tc.code)
		}
	}
}

// ---- helpers ----

func assertErrorCode(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v (%s)", err, rec.Body.String())
	}
	if body.Error.Code != want {
		t.Errorf("error code = %q, want %q", body.Error.Code, want)
	}
}

// ---- Validator ----

type valueValidated struct {
	Quantity int `json:"quantity"`
}

func (r valueValidated) Validate() error {
	if r.Quantity < 1 {
		return apperr.InvalidFields(map[string]string{"quantity": "must be at least 1"})
	}
	return nil
}

type pointerValidated struct {
	Name string `json:"name"`
}

func (r *pointerValidated) Validate() error {
	if r.Name == "" {
		return errors.New("name is required") // a plain error, not an apperr
	}
	return nil
}

func decodeAs[T any](body string) (T, error) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return DecodeJSON[T](rec, req)
}

// Only a body declared as JSON is read: an HTML form can't send that type,
// so a page on another site can't post to us without a CORS preflight.
func TestDecodeJSONRequiresTheJSONContentType(t *testing.T) {
	tests := map[string]bool{
		"application/json":                  true,
		"application/json; charset=utf-8":   true,
		"Application/JSON":                  true,
		"":                                  false,
		"text/plain":                        false, // what a form can send...
		"application/x-www-form-urlencoded": false,
		"multipart/form-data; boundary=x":   false,
		"application/jsonx":                 false,
		"application/json;;":                false,
	}
	for contentType, ok := range tests {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"event_id":1,"ticket_ids":[1]}`))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		_, err := DecodeJSON[holdRequest](rec, req)
		if ok && err != nil {
			t.Errorf("%q: %v, want it accepted", contentType, err)
		}
		if !ok {
			if e, isAppErr := apperr.As(err); !isAppErr || e.Kind != apperr.KindUnsupportedMediaType {
				t.Errorf("%q: err = %v, want unsupported_media_type", contentType, err)
			} else if StatusFor(e.Kind) != http.StatusUnsupportedMediaType {
				t.Errorf("%q: status %d, want 415", contentType, StatusFor(e.Kind))
			}
		}
	}
}

func TestDecodeJSONRunsValueReceiverValidate(t *testing.T) {
	if _, err := decodeAs[valueValidated](`{"quantity": 2}`); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}

	_, err := decodeAs[valueValidated](`{"quantity": 0}`)
	if e, ok := apperr.As(err); !ok || e.Fields["quantity"] == "" {
		t.Errorf("want a field error for quantity, got %v", err)
	}
}

func TestDecodeJSONRunsPointerReceiverValidate(t *testing.T) {
	_, err := decodeAs[pointerValidated](`{"name": ""}`)

	e, ok := apperr.As(err)
	if !ok {
		t.Fatalf("a plain error from Validate should become an apperr, got %v", err)
	}
	if e.Kind != apperr.KindInvalid || !strings.Contains(e.Message, "name is required") {
		t.Errorf("want invalid with the validator's message, got %s %q", e.Kind, e.Message)
	}
}

func TestDecodeJSONWithoutValidatorStillWorks(t *testing.T) {
	if _, err := decode(`{"event_id": 1}`); err != nil {
		t.Errorf("types without Validate must decode as before, got %v", err)
	}
}

// ---- logging causes ----

func TestWriteErrorLogsCauseOfClientErrors(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	err := apperr.NotFound("order_not_found", "Order not found").
		WithCause(errors.New("no rows in result set"))
	rec := httptest.NewRecorder()
	WriteError(rec, httptest.NewRequest(http.MethodGet, "/orders/9", nil), err)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if !strings.Contains(logs.String(), "no rows in result set") {
		t.Errorf("the cause should be logged, logs were: %s", logs.String())
	}
	if strings.Contains(rec.Body.String(), "no rows") {
		t.Errorf("the cause must not reach the client: %s", rec.Body.String())
	}
}
