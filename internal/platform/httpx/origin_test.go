package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckOrigin(t *testing.T) {
	allowed := []string{"http://localhost:5173", "https://tickets.example.com"}
	handler := CheckOrigin(allowed, "/api/v1/webhooks/payments")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	tests := []struct {
		name, method, path, origin string
		want                       int
	}{
		{"an allowed origin", http.MethodPost, "/api/v1/auth/login", "http://localhost:5173", 200},
		{"another allowed origin", http.MethodDelete, "/x", "https://tickets.example.com", 200},
		// Fails closed: no Origin at all is refused.
		{"no Origin", http.MethodPost, "/api/v1/auth/login", "", 403},
		{"another site", http.MethodPost, "/api/v1/auth/login", "https://evil.example", 403},
		{"null", http.MethodPost, "/api/v1/auth/login", "null", 403},
		{"almost the same", http.MethodPost, "/x", "http://localhost:5174", 403},
		{"with a path", http.MethodPost, "/x", "http://localhost:5173/", 403},
		{"PUT", http.MethodPut, "/x", "https://evil.example", 403},
		{"PATCH", http.MethodPatch, "/x", "", 403},
		{"DELETE", http.MethodDelete, "/x", "", 403},
		// Reading changes nothing: CORS decides who may read.
		{"GET", http.MethodGet, "/x", "https://evil.example", 200},
		{"HEAD", http.MethodHead, "/x", "", 200},
		{"a preflight", http.MethodOptions, "/x", "https://evil.example", 200},
		// The payment webhook is called server to server, with no Origin.
		{"the exempt webhook", http.MethodPost, "/api/v1/webhooks/payments", "", 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status %d, want %d", rec.Code, tt.want)
			}
			if tt.want == 403 && !strings.Contains(rec.Body.String(), `"origin_not_allowed"`) {
				t.Errorf("body %s, want the origin_not_allowed code", rec.Body.String())
			}
		})
	}
}

// With no allowed origins configured, every state-changing request is
// refused: an empty list is "none", never "any".
func TestCheckOriginWithNoAllowedOrigins(t *testing.T) {
	handler := CheckOrigin(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("status %d, want 403", rec.Code)
	}
}
