package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// panicky is a handler with a bug in it.
func panicky(w http.ResponseWriter, r *http.Request) {
	var seats []int
	_ = seats[3] // index out of range
}

// logLines decodes every JSON log line in buf.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("log line is not JSON: %v (%s)", err, raw)
		}
		lines = append(lines, line)
	}
	return lines
}

// mustPanicWith runs f and checks that it panics with want.
func mustPanicWith(t *testing.T, want error, f func()) {
	t.Helper()
	defer func() {
		v := recover()
		err, ok := v.(error)
		if !ok || !errors.Is(err, want) {
			t.Errorf("panic value = %v, want %v", v, want)
		}
	}()
	f()
}

func TestRecoverTurnsPanicIntoJSON500(t *testing.T) {
	logs := captureLogs(t)
	rec := httptest.NewRecorder()

	Recover(http.HandlerFunc(panicky)).ServeHTTP(rec, withRequestID("req-1"))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	assertErrorCode(t, rec, "internal_error")
	if got := errorRequestID(t, rec); got != "req-1" {
		t.Errorf("request_id = %q, want req-1", got)
	}
	if strings.Contains(rec.Body.String(), "index out of range") {
		t.Errorf("panic details leaked to the client: %s", rec.Body.String())
	}

	line := onlyLine(t, logs)
	if line["msg"] != "panic recovered" || line["level"] != "ERROR" {
		t.Errorf("log = %v %v, want ERROR panic recovered", line["level"], line["msg"])
	}
	if !strings.Contains(line["panic"].(string), "index out of range") {
		t.Errorf("panic = %v, want the panic value", line["panic"])
	}
	// The stack trace must point at the line that crashed.
	if !strings.Contains(line["stack"].(string), "httpx.panicky") {
		t.Errorf("stack does not mention the panicking function:\n%v", line["stack"])
	}
	if line["request_id"] != "req-1" {
		t.Errorf("request_id = %v, want req-1", line["request_id"])
	}
}

func TestRecoverLeavesNormalRequestsAlone(t *testing.T) {
	logs := captureLogs(t)
	rec := httptest.NewRecorder()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("ok"))
	})

	Recover(h).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusCreated || rec.Body.String() != "ok" {
		t.Errorf("response = %d %q, want 201 ok", rec.Code, rec.Body.String())
	}
	if logs.Len() != 0 {
		t.Errorf("nothing should be logged, got: %s", logs.String())
	}
}

func TestRecoverLetsErrAbortHandlerThrough(t *testing.T) {
	captureLogs(t)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	})

	mustPanicWith(t, http.ErrAbortHandler, func() {
		Recover(h).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	})
}

func TestRecoverAbortsWhenResponseAlreadyStarted(t *testing.T) {
	logs := captureLogs(t)
	rec := httptest.NewRecorder()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"partial":`))
		panic("boom")
	})

	mustPanicWith(t, http.ErrAbortHandler, func() {
		Recover(h).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	})

	// No 500 body may be glued onto the half-written response.
	if rec.Body.String() != `{"partial":` {
		t.Errorf("body = %q, want only the partial response", rec.Body.String())
	}
	line := onlyLine(t, logs)
	if line["msg"] != "panic recovered" || line["response_started"] != true {
		t.Errorf("log = %v, want panic recovered with response_started=true", line)
	}
}

func TestPanicThroughFullChain(t *testing.T) {
	// As wired in the server: one panic line, then one request line with
	// status 500, both carrying the same request ID.
	logs := captureLogs(t)
	r := chi.NewRouter()
	r.Use(RequestID, LogRequests(), Recover)
	r.Get("/boom", panicky)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	lines := logLines(t, logs)
	if len(lines) != 2 {
		t.Fatalf("want 2 log lines (panic + request), got %d:\n%s", len(lines), logs.String())
	}
	panicLine, requestLine := lines[0], lines[1]

	if panicLine["msg"] != "panic recovered" {
		t.Errorf("first line = %v, want panic recovered", panicLine["msg"])
	}
	if requestLine["msg"] != "request" || requestLine["status"] != float64(500) || requestLine["level"] != "ERROR" {
		t.Errorf("second line = %v %v %v, want ERROR request 500",
			requestLine["level"], requestLine["msg"], requestLine["status"])
	}
	id := rec.Header().Get(RequestIDHeader)
	if panicLine["request_id"] != id || requestLine["request_id"] != id {
		t.Errorf("request IDs: panic %v, request %v, header %q, want all the same",
			panicLine["request_id"], requestLine["request_id"], id)
	}
}
