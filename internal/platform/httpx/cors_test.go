package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const frontend = "http://localhost:3000"

// runCORS sends req through CORS and EndPreflight (in the router's order,
// minus the rate limiters) and reports whether it reached the final handler.
func runCORS(t *testing.T, origins []string, maxAge time.Duration, req *http.Request) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	reached := false
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		WriteJSON(w, r, http.StatusOK, map[string]string{"status": "ok"})
	})

	rec := httptest.NewRecorder()
	CORS(origins, maxAge)(EndPreflight(final)).ServeHTTP(rec, req)
	return rec, reached
}

func getFrom(origin string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/events/1", nil)
	r.Header.Set("Origin", origin)
	return r
}

func preflightFrom(origin, method string) *http.Request {
	r := httptest.NewRequest(http.MethodOptions, "/api/v1/holds", nil)
	r.Header.Set("Origin", origin)
	r.Header.Set("Access-Control-Request-Method", method)
	r.Header.Set("Access-Control-Request-Headers", "content-type")
	return r
}

func TestCORSAllowsConfiguredOrigin(t *testing.T) {
	rec, _ := runCORS(t, []string{frontend}, 10*time.Minute, getFrom(frontend))

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != frontend {
		t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, frontend)
	}
	exposed := rec.Header().Get("Access-Control-Expose-Headers")
	for _, h := range []string{"X-Request-Id", "Retry-After", "X-Ratelimit-Remaining"} {
		if !strings.Contains(exposed, h) {
			t.Errorf("Access-Control-Expose-Headers = %q, want it to include %s", exposed, h)
		}
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("Access-Control-Allow-Credentials = %q, want true (the session cookie)", got)
	}
}

// Credentials are allowed for the configured origins only: another site's
// page gets no Access-Control-Allow-Credentials, so its browser neither
// shows it our answers nor (on a preflight) sends the request with cookies.
func TestCORSCredentialsOnlyForAllowedOrigins(t *testing.T) {
	for name, req := range map[string]*http.Request{
		"a request":   getFrom("https://evil.example"),
		"a preflight": preflightFrom("https://evil.example", http.MethodPost),
	} {
		rec, _ := runCORS(t, []string{frontend}, 10*time.Minute, req)
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("%s from another origin: Access-Control-Allow-Credentials = %q, want none", name, got)
		}
	}
	rec, _ := runCORS(t, []string{frontend}, 10*time.Minute, preflightFrom(frontend, http.MethodPost))
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("preflight from the frontend: Access-Control-Allow-Credentials = %q, want true", got)
	}
}

// The session is a cookie, so a preflight asking to send Authorization is
// not allowed it.
func TestCORSPreflightRefusesAuthorization(t *testing.T) {
	req := preflightFrom(frontend, http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "content-type, authorization")
	rec, _ := runCORS(t, []string{frontend}, 10*time.Minute, req)

	if got := rec.Header().Get("Access-Control-Allow-Headers"); strings.Contains(strings.ToLower(got), "authorization") {
		t.Errorf("Access-Control-Allow-Headers = %q, want no Authorization", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Access-Control-Allow-Origin = %q, want none: the browser must refuse the request", got)
	}
}

func TestCORSRefusesOtherOrigins(t *testing.T) {
	tests := map[string][]string{
		"different origin": {frontend},
		// The library treats an empty list as "allow all"; ours must not.
		"no origins configured": nil,
	}
	for name, origins := range tests {
		t.Run(name, func(t *testing.T) {
			rec, reached := runCORS(t, origins, 10*time.Minute, getFrom("https://evil.example"))

			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("Access-Control-Allow-Origin = %q, want none", got)
			}
			// The request itself still runs: CORS only decides whether the
			// browser lets the page read the response.
			if !reached {
				t.Error("request did not reach the handler")
			}
		})
	}
}

func TestCORSAnswersPreflight(t *testing.T) {
	rec, reached := runCORS(t, []string{frontend}, 10*time.Minute, preflightFrom(frontend, http.MethodPost))

	if rec.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", rec.Code)
	}
	if reached {
		t.Error("a preflight must end at EndPreflight, not reach the handler")
	}
	want := map[string]string{
		"Access-Control-Allow-Origin":  frontend,
		"Access-Control-Allow-Methods": "POST",
		"Access-Control-Allow-Headers": "Content-Type",
		"Access-Control-Max-Age":       "600",
	}
	for name, value := range want {
		if got := rec.Header().Get(name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
}

func TestCORSPreflightRefusals(t *testing.T) {
	tests := map[string]*http.Request{
		"origin not allowed": preflightFrom("https://evil.example", http.MethodPost),
		"method not allowed": preflightFrom(frontend, "TRACE"),
	}
	for name, req := range tests {
		t.Run(name, func(t *testing.T) {
			rec, _ := runCORS(t, []string{frontend}, 10*time.Minute, req)

			// Still a 204, but without permission the browser refuses the
			// real request.
			if rec.Code != http.StatusNoContent {
				t.Errorf("status = %d, want 204", rec.Code)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("Access-Control-Allow-Origin = %q, want none", got)
			}
		})
	}
}

func TestCORSMaxAgeZeroSendsNoHeader(t *testing.T) {
	rec, _ := runCORS(t, []string{frontend}, 0, preflightFrom(frontend, http.MethodPost))

	if got := rec.Header().Get("Access-Control-Max-Age"); got != "" {
		t.Errorf("Access-Control-Max-Age = %q, want none", got)
	}
}

func TestEndPreflightIgnoresPlainOptions(t *testing.T) {
	// OPTIONS without CORS headers is not a preflight: it goes on to routing
	// (which answers 405 today).
	req := httptest.NewRequest(http.MethodOptions, "/api/v1/holds", nil)
	_, reached := runCORS(t, []string{frontend}, 10*time.Minute, req)

	if !reached {
		t.Error("plain OPTIONS should be passed on, not answered as a preflight")
	}
}
