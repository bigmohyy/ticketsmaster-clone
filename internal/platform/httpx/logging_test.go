package httpx

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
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

func TestLogRequestsUnmatchedRouteIsEmpty(t *testing.T) {
	logs := captureLogs(t)
	r := chi.NewRouter()
	r.Use(LogRequests())
	r.Get("/events/{event_id}", func(w http.ResponseWriter, r *http.Request) {})

	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/nope", nil))

	line := onlyLine(t, logs)
	if line["route"] != "" {
		t.Errorf("route = %v, want empty for an unmatched path", line["route"])
	}
	if line["status"] != float64(404) {
		t.Errorf("status = %v, want 404", line["status"])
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
