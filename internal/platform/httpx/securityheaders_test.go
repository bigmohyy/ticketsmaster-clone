package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// runSecurityHeaders sends one request through SecurityHeaders wrapped around
// next and returns the response.
func runSecurityHeaders(hsts bool, next http.Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	SecurityHeaders(hsts)(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec
}

// okHandler is a handler that answers 200 with a small JSON body.
var okHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, r, http.StatusOK, map[string]string{"status": "ok"})
})

func TestSecurityHeadersAreSet(t *testing.T) {
	want := map[string]string{
		"X-Content-Type-Options":       "nosniff",
		"Content-Security-Policy":      "default-src 'none'; frame-ancestors 'none'",
		"X-Frame-Options":              "DENY",
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Cache-Control":                "no-store",
	}

	rec := runSecurityHeaders(false, okHandler)

	for name, value := range want {
		if got := rec.Header().Get(name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
}

func TestHSTSOnlyWhenEnabled(t *testing.T) {
	if got := runSecurityHeaders(true, okHandler).Header().Get("Strict-Transport-Security"); got != hstsValue {
		t.Errorf("enabled: Strict-Transport-Security = %q, want %q", got, hstsValue)
	}
	if got := runSecurityHeaders(false, okHandler).Header().Get("Strict-Transport-Security"); got != "" {
		t.Errorf("disabled: Strict-Transport-Security = %q, want none", got)
	}
}

func TestHandlerCanOverrideSecurityHeader(t *testing.T) {
	public := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		WriteJSON(w, r, http.StatusOK, map[string]string{"event": "x"})
	})

	if got := runSecurityHeaders(false, public).Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want the handler's own value", got)
	}
}

func TestSecurityHeadersOnPanicResponse(t *testing.T) {
	// The real order: Recover runs outside SecurityHeaders. The headers are
	// already set when the handler panics, so Recover's 500 carries them.
	panics := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	h := Recover(SecurityHeaders(false)(panics))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("500 response: X-Content-Type-Options = %q, want nosniff", got)
	}
}
