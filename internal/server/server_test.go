package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// fakePinger lets tests choose whether the database is reachable.
type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

// testDeps returns dependencies with limits high enough never to trip.
func testDeps(db Pinger) Deps {
	return Deps{
		DB:      db,
		Limiter: ratelimit.NewMemory(1000),
		RateLimit: config.RateLimitConfig{
			Global:            ratelimit.Rule{Name: "global", Limit: 10_000, Per: time.Second},
			GlobalConcurrency: 100,
			Anonymous:         ratelimit.Rule{Name: "client_anonymous", Limit: 10_000, Per: time.Minute},
		},
		RequestTimeout: 10 * time.Second,
		Catalog:        catalog.NewHandler(catalog.NewService(noEvents{}, time.Now)),
	}
}

// noEvents is an EventReader with no events at all.
type noEvents struct{}

func (noEvents) EventData(context.Context, int64) (catalog.EventData, error) {
	return catalog.EventData{}, apperr.NotFound("event_not_found", "This event doesn't exist")
}

func TestAPIRoutesAreMounted(t *testing.T) {
	tests := []struct {
		path       string
		wantStatus int
		wantCode   string
	}{
		{"/api/v1/events/42", http.StatusNotFound, "event_not_found"},     // reached the catalog handler
		{"/api/v1/events/abc", http.StatusBadRequest, "invalid_event_id"}, // handler validated the ID
		{"/api/v1/nope", http.StatusNotFound, "route_not_found"},          // JSON 404 inside /api/v1 too
	}
	for _, tt := range tests {
		rec := do(t, fakePinger{}, http.MethodGet, tt.path)
		if rec.Code != tt.wantStatus {
			t.Errorf("%s: status = %d, want %d", tt.path, rec.Code, tt.wantStatus)
		}
		assertErrorCode(t, rec, tt.wantCode)
	}
}

// do sends a request through the full server and returns the recorded response.
func do(t *testing.T, db Pinger, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	New(testDeps(db)).ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestClientsAreRateLimitedButHealthChecksAreNot(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 2, Per: time.Hour}
	h := New(deps)

	send := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	for i := range 2 {
		if rec := send("/does-not-exist"); rec.Code != http.StatusNotFound {
			t.Fatalf("request %d: status %d, want 404 (allowed)", i+1, rec.Code)
		}
	}
	rec := send("/does-not-exist")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd request: status %d, want 429", rec.Code)
	}
	assertErrorCode(t, rec, "rate_limited")
	if rec.Header().Get("X-Request-ID") == "" {
		t.Error("a 429 should still carry X-Request-ID")
	}

	for range 5 {
		if rec := send("/healthz"); rec.Code != http.StatusOK {
			t.Fatalf("/healthz: status %d, want 200 (exempt)", rec.Code)
		}
	}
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

func TestEveryResponseHasSecurityHeaders(t *testing.T) {
	// The middleware wraps all routes, including the 404 and 405 fallbacks.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/does-not-exist"},
		{http.MethodPost, "/healthz"},
	} {
		rec := do(t, fakePinger{}, tc.method, tc.path)
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s %s: X-Content-Type-Options = %q, want nosniff", tc.method, tc.path, got)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
			t.Errorf("%s %s: HSTS sent with Deps.HSTS off: %q", tc.method, tc.path, got)
		}
	}
}

func TestHSTSFollowsDeps(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.HSTS = true

	rec := httptest.NewRecorder()
	New(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Header().Get("Strict-Transport-Security") == "" {
		t.Error("Deps.HSTS is true but no Strict-Transport-Security header was sent")
	}
}

func TestRateLimitedResponseHasSecurityHeaders(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 1, Per: time.Hour}
	h := New(deps)

	var rec *httptest.ResponseRecorder
	for range 2 {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/does-not-exist", nil))
	}

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd request: status %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("429: X-Content-Type-Options = %q, want nosniff", got)
	}
}

func TestPreflightIsAnsweredAndRateLimited(t *testing.T) {
	const frontend = "http://localhost:3000"
	deps := testDeps(fakePinger{})
	deps.CORS = config.CORSConfig{AllowedOrigins: []string{frontend}, MaxAge: 10 * time.Minute}
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 1, Per: time.Hour}
	h := New(deps)

	preflight := func() *httptest.ResponseRecorder {
		// Not a health path, so it is rate limited.
		req := httptest.NewRequest(http.MethodOptions, "/api/v1/holds", nil)
		req.Header.Set("Origin", frontend)
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	first := preflight()
	if first.Code != http.StatusNoContent {
		t.Fatalf("1st preflight: status %d, want 204", first.Code)
	}
	if got := first.Header().Get("Access-Control-Allow-Origin"); got != frontend {
		t.Errorf("1st preflight: Access-Control-Allow-Origin = %q, want %q", got, frontend)
	}

	// The limit is 1 per hour, so the second preflight is refused. Its 429
	// must still carry CORS headers, or the browser hides it from the page.
	second := preflight()
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd preflight: status %d, want 429 (preflights are rate limited)", second.Code)
	}
	if got := second.Header().Get("Access-Control-Allow-Origin"); got != frontend {
		t.Errorf("429: Access-Control-Allow-Origin = %q, want %q", got, frontend)
	}
}

// slowPinger blocks until its context ends, like a database query that
// never answers, and returns the context's error, as pgx does.
type slowPinger struct{}

func (slowPinger) Ping(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestRequestTimeoutStopsSlowWork(t *testing.T) {
	deps := testDeps(slowPinger{})
	// Shorter than /readyz's own 2s limit, so the request timeout fires first.
	deps.RequestTimeout = 50 * time.Millisecond

	start := time.Now()
	rec := httptest.NewRecorder()
	New(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("request took %s, want it stopped at about 50ms", elapsed)
	}
	// /readyz handles its own errors and answers 503 "unavailable"; what
	// matters here is that the slow work was cut short by the deadline.
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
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
