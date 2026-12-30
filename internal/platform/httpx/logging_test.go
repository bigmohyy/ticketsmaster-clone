package httpx

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/routing"
)

// captureLogs sends every log line to a buffer until the test ends, using
// the application's real logger (JSON, every level, adds request_id).
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(logging.New("production", slog.LevelDebug, &buf))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// onlyLine decodes the single log line in buf.
func onlyLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("want exactly 1 log line, got %d:\n%s", len(lines), buf.String())
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("log line is not JSON: %v (%s)", err, lines[0])
	}
	return line
}

// serveLogged sends req through LogRequests (with /healthz as a quiet path)
// to h, and returns the one log line it wrote.
func serveLogged(t *testing.T, h http.HandlerFunc, req *http.Request) map[string]any {
	t.Helper()
	logs := captureLogs(t)
	LogRequests("/healthz")(h).ServeHTTP(httptest.NewRecorder(), req)
	return onlyLine(t, logs)
}

func TestLogRequestsRecordsTheResponse(t *testing.T) {
	tests := map[string]struct {
		handler    http.HandlerFunc
		wantStatus float64
		wantBytes  float64
	}{
		"explicit status and body": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte("hello"))
			},
			wantStatus: 201, wantBytes: 5,
		},
		"body without WriteHeader means 200": {
			handler:    func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("hi")) },
			wantStatus: 200, wantBytes: 2,
		},
		"writing nothing means 200": {
			handler:    func(w http.ResponseWriter, r *http.Request) {},
			wantStatus: 200, wantBytes: 0,
		},
		"several writes add up": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("abc"))
				_, _ = w.Write([]byte("de"))
			},
			wantStatus: 200, wantBytes: 5,
		},
		"informational status is not the final one": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusNoContent)
			},
			wantStatus: 204, wantBytes: 0,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			line := serveLogged(t, tt.handler, httptest.NewRequest(http.MethodGet, "/x", nil))

			if line["status"] != tt.wantStatus {
				t.Errorf("status = %v, want %v", line["status"], tt.wantStatus)
			}
			if line["bytes"] != tt.wantBytes {
				t.Errorf("bytes = %v, want %v", line["bytes"], tt.wantBytes)
			}
		})
	}
}

func TestLogRequestsFields(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/holds?presale_code=SECRET123", nil)
	req.Header.Set("User-Agent", "k6/1.2.0")
	req.RemoteAddr = "203.0.113.7:51000"

	line := serveLogged(t, func(w http.ResponseWriter, r *http.Request) {}, req)

	want := map[string]any{
		"msg":         "request",
		"method":      "POST",
		"path":        "/holds",
		"remote_addr": "203.0.113.7:51000",
		"user_agent":  "k6/1.2.0",
	}
	for key, value := range want {
		if line[key] != value {
			t.Errorf("%s = %v, want %v", key, line[key], value)
		}
	}
	if d, ok := line["duration_ms"].(float64); !ok || d < 0 {
		t.Errorf("duration_ms = %v, want a non-negative number", line["duration_ms"])
	}
}

func TestLogRequestsNeverLogsTheQueryString(t *testing.T) {
	logs := captureLogs(t)
	req := httptest.NewRequest(http.MethodGet, "/events?presale_code=SECRET123&q=taylor", nil)

	LogRequests()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).
		ServeHTTP(httptest.NewRecorder(), req)

	for _, secret := range []string{"SECRET123", "presale_code", "taylor"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("log contains %q from the query string: %s", secret, logs.String())
		}
	}
}

func TestLogRequestsLevel(t *testing.T) {
	tests := []struct {
		path   string
		status int
		want   string
	}{
		{"/x", 200, "INFO"},
		{"/x", 302, "INFO"},
		{"/x", 404, "WARN"},
		{"/x", 409, "WARN"},
		{"/x", 500, "ERROR"},
		{"/x", 503, "ERROR"},
		{"/healthz", 200, "DEBUG"}, // quiet path, healthy: hidden in production
		{"/healthz", 503, "ERROR"}, // quiet path, failing: shown as usual
	}
	for _, tt := range tests {
		h := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tt.status) }
		line := serveLogged(t, h, httptest.NewRequest(http.MethodGet, tt.path, nil))

		if line["level"] != tt.want {
			t.Errorf("%s %d: level = %v, want %s", tt.path, tt.status, line["level"], tt.want)
		}
	}
}

// A 503 the program answers by design during an outage (an apperr with
// ExpectedOutage, or reqctx.SetExpectedOutage as /readyz does) is WARN;
// any other 5xx stays ERROR, even when marked (owner's decision (b),
// 2026-12-30).
func TestLogRequestsExpectedOutageIsWarn(t *testing.T) {
	expected := apperr.Unavailable("payment_provider_unavailable", "Try again.", time.Second)
	expected.ExpectedOutage = true
	tests := []struct {
		name string
		h    http.HandlerFunc
		want string
	}{
		{"apperr marked expected", func(w http.ResponseWriter, r *http.Request) {
			WriteError(w, r, expected)
		}, "WARN"},
		{"apperr 503 not marked", func(w http.ResponseWriter, r *http.Request) {
			WriteError(w, r, apperr.Unavailable("timeout", "Try again.", time.Second))
		}, "ERROR"},
		{"marked by hand, 503", func(w http.ResponseWriter, r *http.Request) {
			reqctx.SetExpectedOutage(r.Context())
			w.WriteHeader(http.StatusServiceUnavailable)
		}, "WARN"},
		{"marked by hand, 500", func(w http.ResponseWriter, r *http.Request) {
			reqctx.SetExpectedOutage(r.Context())
			w.WriteHeader(http.StatusInternalServerError)
		}, "ERROR"},
	}
	for _, tt := range tests {
		line := serveLogged(t, tt.h, httptest.NewRequest(http.MethodGet, "/x", nil))
		if line["level"] != tt.want {
			t.Errorf("%s: level = %v, want %s", tt.name, line["level"], tt.want)
		}
	}
}

func TestLogRequestsRouteAndRequestID(t *testing.T) {
	// Through a real chi router with RequestID first, as in the server.
	logs := captureLogs(t)
	r := chi.NewRouter()
	r.Use(RequestID, RealIP(nil), LogRequests())
	r.Get("/events/{event_id}", func(w http.ResponseWriter, r *http.Request) {})

	req := httptest.NewRequest(http.MethodGet, "/events/42", nil)
	req.Header.Set(RequestIDHeader, "req-99")
	req.RemoteAddr = "203.0.113.7:51000"
	r.ServeHTTP(httptest.NewRecorder(), req)

	if line := onlyLine(t, logs); line["client_ip"] != "203.0.113.7" || line["remote_addr"] != "203.0.113.7:51000" {
		t.Errorf("client_ip = %v, remote_addr = %v; want 203.0.113.7 and 203.0.113.7:51000",
			line["client_ip"], line["remote_addr"])
	}
	logs.Reset()
	r.ServeHTTP(httptest.NewRecorder(), req)

	line := onlyLine(t, logs)
	if line["route"] != "/events/{event_id}" {
		t.Errorf("route = %v, want /events/{event_id}", line["route"])
	}
	if line["path"] != "/events/42" {
		t.Errorf("path = %v, want /events/42", line["path"])
	}
	if line["request_id"] != "req-99" {
		t.Errorf("request_id = %v, want req-99", line["request_id"])
	}
}

// The user is found further in (the session middleware), after the access
// line's middleware has started; the line still carries the user_id, and
// an inner handler's own log lines do too.
func TestLogRequestsCarriesTheUserSetFurtherIn(t *testing.T) {
	logs := captureLogs(t)
	h := LogRequests()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := reqctx.WithUserID(r.Context(), 42) // the returned context is not passed back out
		slog.InfoContext(ctx, "inside")
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 log lines, got %d:\n%s", len(lines), logs)
	}
	for _, raw := range lines {
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatal(err)
		}
		if line["user_id"] != float64(42) {
			t.Errorf("%v line: user_id = %v, want 42", line["msg"], line["user_id"])
		}
	}

	// Not logged in: no user_id at all.
	logs.Reset()
	LogRequests()(ok200).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	if line := onlyLine(t, logs); line["user_id"] != nil {
		t.Errorf("anonymous: user_id = %v, want none", line["user_id"])
	}
}

// A path no route matches, or a method its route lacks, is logged as
// "unmatched", the metrics' and traces' name, never "" or the path.
func TestLogRequestsUnmatchedRoute(t *testing.T) {
	logs := captureLogs(t)
	r := chi.NewRouter()
	r.Use(LogRequests())
	r.Get("/events/{event_id}", func(w http.ResponseWriter, r *http.Request) {})

	for _, c := range []struct {
		method, path string
		status       float64
	}{
		{http.MethodGet, "/nope", 404},
		{http.MethodDelete, "/events/42", 405},
	} {
		logs.Reset()
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c.method, c.path, nil))
		line := onlyLine(t, logs)
		if line["route"] != routing.Unmatched {
			t.Errorf("%s %s: route = %v, want %s", c.method, c.path, line["route"], routing.Unmatched)
		}
		if line["status"] != c.status {
			t.Errorf("%s %s: status = %v, want %v", c.method, c.path, line["status"], c.status)
		}
	}
}

// A request a middleware refuses before routing (as the API's rate limits
// and Origin check do) is logged with the route it was for, looked up in
// the router, including under a mount (whose own pattern is "/api/v1/*"):
// the open-items row of 3a's review, closed in 3e.
func TestLogRequestsRouteOfARequestRefusedBeforeRouting(t *testing.T) {
	logs := captureLogs(t)
	refuse := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		})
	}
	r := chi.NewRouter()
	r.Use(LogRequests())
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(refuse)
		r.Get("/events/{event_id}", func(w http.ResponseWriter, r *http.Request) {})
	})
	r.With(refuse).Get("/top/{id}", func(w http.ResponseWriter, r *http.Request) {})

	for path, want := range map[string]string{
		"/api/v1/events/42": "/api/v1/events/{event_id}",
		"/top/7":            "/top/{id}",
		"/api/v1/nope":      routing.Unmatched,
	} {
		logs.Reset()
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		line := onlyLine(t, logs)
		if line["route"] != want {
			t.Errorf("%s: route = %v, want %s", path, line["route"], want)
		}
		if line["status"] != float64(429) && path != "/api/v1/nope" {
			t.Errorf("%s: status = %v, want 429", path, line["status"])
		}
	}
}

func TestStatusRecorderSupportsResponseController(t *testing.T) {
	// Flush reaches the original writer through Unwrap. Without Unwrap,
	// ResponseController would report "feature not supported".
	original := httptest.NewRecorder()
	rec := &statusRecorder{ResponseWriter: original}

	if err := http.NewResponseController(rec).Flush(); err != nil {
		t.Fatalf("Flush through the wrapper failed: %v", err)
	}
	if !original.Flushed {
		t.Error("the original writer was not flushed")
	}
}
