package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// ---- RequestID middleware ----

// runRequestID sends a request with the given incoming X-Request-ID (none if
// empty) through the middleware. It returns the response and the ID the
// next handler saw in its context.
func runRequestID(t *testing.T, incoming string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var seen string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = reqctx.RequestID(r.Context())
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if incoming != "" {
		req.Header.Set(RequestIDHeader, incoming)
	}
	rec := httptest.NewRecorder()
	RequestID(next).ServeHTTP(rec, req)
	return rec, seen
}

func TestRequestIDGeneratesUUIDv7(t *testing.T) {
	rec, seen := runRequestID(t, "")

	id, err := uuid.Parse(seen)
	if err != nil {
		t.Fatalf("context ID %q is not a UUID: %v", seen, err)
	}
	if id.Version() != 7 {
		t.Errorf("UUID version = %d, want 7", id.Version())
	}
	if got := rec.Header().Get(RequestIDHeader); got != seen {
		t.Errorf("response header = %q, context = %q, want the same", got, seen)
	}
}

func TestRequestIDGeneratesDifferentIDs(t *testing.T) {
	_, a := runRequestID(t, "")
	_, b := runRequestID(t, "")
	if a == b {
		t.Errorf("two requests got the same ID %q", a)
	}
}

func TestRequestIDKeepsValidIncomingID(t *testing.T) {
	for _, id := range []string{
		"abc-123",
		"0192b5c4-7a3e-7cc1-9f2a-3b8e5d1c0a47",
		"nginx_req.42",
		strings.Repeat("a", maxRequestIDLen),
	} {
		rec, seen := runRequestID(t, id)
		if seen != id {
			t.Errorf("incoming %q: context ID = %q, want it kept", id, seen)
		}
		if got := rec.Header().Get(RequestIDHeader); got != id {
			t.Errorf("incoming %q: response header = %q, want it kept", id, got)
		}
	}
}

func TestRequestIDReplacesUnsafeIncomingID(t *testing.T) {
	tests := map[string]string{
		"too long":      strings.Repeat("a", maxRequestIDLen+1),
		"newline":       "abc\nlevel=ERROR msg=forged",
		"space":         "abc 123",
		"quote":         `abc"123`,
		"slash":         "abc/123",
		"non-ASCII":     "abcé",
		"control char":  "abc\x00",
		"JSON breakout": `x"}}`,
	}
	for name, incoming := range tests {
		t.Run(name, func(t *testing.T) {
			_, seen := runRequestID(t, incoming)
			if seen == incoming {
				t.Fatalf("unsafe ID %q was kept", incoming)
			}
			if _, err := uuid.Parse(seen); err != nil {
				t.Errorf("replacement %q is not a generated UUID", seen)
			}
		})
	}
}

// ---- request_id in error bodies ----

// withRequestID returns a request whose context carries the given ID, as it
// would after the middleware.
func withRequestID(id string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	return r.WithContext(reqctx.WithRequestID(r.Context(), id))
}

// errorRequestID decodes an error response and returns its request_id.
func errorRequestID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v (%s)", err, rec.Body.String())
	}
	return body.Error.RequestID
}

func TestErrorResponsesIncludeRequestID(t *testing.T) {
	tests := map[string]func(w http.ResponseWriter, r *http.Request){
		"client error":   func(w http.ResponseWriter, r *http.Request) { WriteError(w, r, apperr.NotFound("c", "m")) },
		"internal error": func(w http.ResponseWriter, r *http.Request) { WriteError(w, r, errors.New("boom")) },
		"encode failure": func(w http.ResponseWriter, r *http.Request) { WriteJSON(w, r, 200, make(chan int)) },
		"status error":   func(w http.ResponseWriter, r *http.Request) { WriteErrorStatus(w, r, 429, "c", "m") },
	}
	for name, write := range tests {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			write(rec, withRequestID("req-7"))

			if got := errorRequestID(t, rec); got != "req-7" {
				t.Errorf("request_id = %q, want req-7", got)
			}
		})
	}
}

func TestErrorResponsesOmitRequestIDWithoutOne(t *testing.T) {
	for name, err := range map[string]error{
		"client error":   apperr.NotFound("c", "m"),
		"internal error": errors.New("boom"),
	} {
		rec := httptest.NewRecorder()
		WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil), err)

		if strings.Contains(rec.Body.String(), "request_id") {
			t.Errorf("%s: body has request_id without one in context: %s", name, rec.Body.String())
		}
	}
}

func TestWriteErrorStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteErrorStatus(rec, httptest.NewRequest(http.MethodGet, "/", nil),
		http.StatusTooManyRequests, "rate_limited", "Slow down")

	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", rec.Code)
	}
	assertErrorCode(t, rec, "rate_limited")
}
