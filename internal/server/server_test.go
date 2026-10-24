package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakePinger lets tests choose whether the database is reachable.
type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

// do sends a request through the full server and returns the recorded response.
func do(t *testing.T, db Pinger, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	New(Deps{DB: db}).ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestHealthzIsAlwaysOK(t *testing.T) {
	// Even with the database down, the process itself is alive.
	rec := do(t, fakePinger{err: errors.New("db down")}, http.MethodGet, "/healthz")

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	assertStatusField(t, rec, "ok")
}

func TestReadyzReflectsTheDatabase(t *testing.T) {
	ok := do(t, fakePinger{}, http.MethodGet, "/readyz")
	if ok.Code != http.StatusOK {
		t.Errorf("database up: status = %d, want 200", ok.Code)
	}
	assertStatusField(t, ok, "ok")

	down := do(t, fakePinger{err: errors.New("connection refused")}, http.MethodGet, "/readyz")
	if down.Code != http.StatusServiceUnavailable {
		t.Errorf("database down: status = %d, want 503", down.Code)
	}
	assertStatusField(t, down, "unavailable")
}

func TestHealthResponsesAreNotCached(t *testing.T) {
	for _, path := range []string{"/healthz", "/readyz"} {
		rec := do(t, fakePinger{}, http.MethodGet, path)
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", path, got)
		}
	}
}

func TestUnknownRouteIsJSON404(t *testing.T) {
	rec := do(t, fakePinger{}, http.MethodGet, "/does-not-exist")

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	assertErrorCode(t, rec, "route_not_found")
}

func TestWrongMethodIsJSON405(t *testing.T) {
	rec := do(t, fakePinger{}, http.MethodPost, "/healthz")

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
	assertErrorCode(t, rec, "method_not_allowed")
}

func TestEveryResponseHasRequestID(t *testing.T) {
	// The middleware wraps all routes, including the 404 and 405 fallbacks.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/does-not-exist"},
		{http.MethodPost, "/healthz"},
	} {
		rec := do(t, fakePinger{}, tc.method, tc.path)
		if rec.Header().Get("X-Request-ID") == "" {
			t.Errorf("%s %s: no X-Request-ID header", tc.method, tc.path)
		}
	}
}

func TestErrorBodyRequestIDMatchesHeader(t *testing.T) {
	rec := do(t, fakePinger{}, http.MethodGet, "/does-not-exist")

	var body struct {
		Error struct {
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v (%s)", err, rec.Body.String())
	}
	if header := rec.Header().Get("X-Request-ID"); body.Error.RequestID != header {
		t.Errorf("body request_id = %q, header = %q, want the same", body.Error.RequestID, header)
	}
}

func assertStatusField(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v (%s)", err, rec.Body.String())
	}
	if body.Status != want {
		t.Errorf("status field = %q, want %q", body.Status, want)
	}
}

func assertErrorCode(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v (%s)", err, rec.Body.String())
	}
	if body.Error.Code != want {
		t.Errorf("error code = %q, want %q", body.Error.Code, want)
	}
}
