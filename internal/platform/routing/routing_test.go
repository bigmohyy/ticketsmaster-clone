package routing

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// TestPattern: inside a router (Use, as the API's middleware are), the
// pattern of a matched route, the route of a request answered before
// routing (looked up), and Unmatched for a 404, a 405 and a path outside
// every mount; around a router, the matched route's pattern.
func TestPattern(t *testing.T) {
	var got string
	record := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r, rctx := WithRouteContext(r)
			next.ServeHTTP(w, r)
			got = Pattern(rctx, r)
		})
	}
	var refuse bool
	api := chi.NewRouter()
	api.Get("/events/{event_id}", func(http.ResponseWriter, *http.Request) {})
	root := chi.NewRouter()
	root.Use(record)
	root.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if refuse { // a rate limit answering before routing
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	root.Mount("/api/v1", api)

	for _, tt := range []struct {
		method, path string
		refuse       bool
		want         string
	}{
		{"GET", "/api/v1/events/42", false, "/api/v1/events/{event_id}"},
		{"GET", "/api/v1/events/42", true, "/api/v1/events/{event_id}"},
		{"GET", "/api/v1/nothing", false, Unmatched},
		{"GET", "/api/v1/nothing", true, Unmatched},
		{"POST", "/api/v1/events/42", false, Unmatched},
		{"GET", "/elsewhere", true, Unmatched},
	} {
		refuse = tt.refuse
		root.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tt.method, tt.path, nil))
		if got != tt.want {
			t.Errorf("%s %s (refused %v): %q, want %q", tt.method, tt.path, tt.refuse, got, tt.want)
		}
	}

	// Around a router (fakepay's metrics and tracing): its context is the
	// one the router fills.
	plain := chi.NewRouter()
	plain.Get("/sessions/{id}", func(http.ResponseWriter, *http.Request) {})
	record(plain).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/sessions/cs_1", nil))
	if got != "/sessions/{id}" {
		t.Errorf("around a router: %q, want /sessions/{id}", got)
	}
}

func TestWithRouteContextKeepsOne(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r1, rctx1 := WithRouteContext(r)
	r2, rctx2 := WithRouteContext(r1)
	if rctx1 != rctx2 || r1 != r2 {
		t.Error("a second call replaced the route context")
	}
}

func TestMethod(t *testing.T) {
	for in, want := range map[string]string{"GET": "GET", "PATCH": "PATCH", "OPTIONS": "OPTIONS", "BREW": "other", "get": "other", "": "other"} {
		if got := Method(in); got != want {
			t.Errorf("Method(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStatusRecorder(t *testing.T) {
	for name, tt := range map[string]struct {
		write func(w http.ResponseWriter)
		want  int
	}{
		"nothing written":      {func(http.ResponseWriter) {}, 200},
		"body only":            {func(w http.ResponseWriter) { _, _ = w.Write([]byte("x")) }, 200},
		"status":               {func(w http.ResponseWriter) { w.WriteHeader(404) }, 404},
		"first status wins":    {func(w http.ResponseWriter) { w.WriteHeader(201); w.WriteHeader(500) }, 201},
		"status then the body": {func(w http.ResponseWriter) { w.WriteHeader(409); _, _ = w.Write([]byte("x")) }, 409},
	} {
		base := httptest.NewRecorder()
		rec := NewStatusRecorder(base)
		tt.write(rec)
		if rec.Status() != tt.want {
			t.Errorf("%s: %d, want %d", name, rec.Status(), tt.want)
		}
		if rec.Unwrap() != base {
			t.Errorf("%s: Unwrap isn't the real writer", name)
		}
	}
}

func TestFind(t *testing.T) {
	api := chi.NewRouter()
	api.Get("/events/{event_id}", func(http.ResponseWriter, *http.Request) {})
	root := chi.NewRouter()
	root.Mount("/api/v1", api)
	root.Post("/sessions", func(http.ResponseWriter, *http.Request) {})
	for _, tt := range []struct{ method, path, want string }{
		{"GET", "/api/v1/events/7", "/api/v1/events/{event_id}"},
		{"POST", "/sessions", "/sessions"},
		{"GET", "/sessions", Unmatched},
		{"GET", "/api/v1/nothing", Unmatched},
		{"GET", "/elsewhere", Unmatched},
	} {
		if got := Find(root, httptest.NewRequest(tt.method, tt.path, nil)); got != tt.want {
			t.Errorf("Find(%s %s) = %q, want %q", tt.method, tt.path, got, tt.want)
		}
	}
}
