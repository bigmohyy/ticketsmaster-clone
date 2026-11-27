package httpx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

func TestTimeoutSetsDeadline(t *testing.T) {
	var deadline time.Time
	var hasDeadline bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadline, hasDeadline = r.Context().Deadline()
	})

	start := time.Now()
	Timeout(5*time.Second)(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	end := time.Now()

	if !hasDeadline {
		t.Fatal("handler's context has no deadline")
	}
	// The middleware reads the clock somewhere between start and end, so
	// the deadline is 5s after a moment in that range.
	if deadline.Before(start.Add(5*time.Second)) || deadline.After(end.Add(5*time.Second)) {
		t.Errorf("deadline is %s after start, want 5s after the request (which took %s)", deadline.Sub(start), end.Sub(start))
	}
}

func TestTimeoutAnswers503(t *testing.T) {
	// A handler doing slow, context-aware work (like a pgx query) that
	// passes the resulting error to WriteError, wrapped as services do.
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			WriteError(w, r, fmt.Errorf("load event: %w", r.Context().Err()))
		case <-time.After(5 * time.Second):
			WriteJSON(w, r, http.StatusOK, map[string]string{"status": "too late"})
		}
	})

	start := time.Now()
	rec := httptest.NewRecorder()
	Timeout(20*time.Millisecond)(slow).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %s, want the handler stopped at about 20ms", elapsed)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
	assertErrorCode(t, rec, "timeout")
}

func TestWriteErrorContextErrors(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	tests := map[string]struct {
		err        error
		reqCtx     context.Context
		wantStatus int
		wantCode   string
		wantLevel  string
	}{
		"the request's deadline": {context.DeadlineExceeded, expired, http.StatusServiceUnavailable, "timeout", "WARN"},
		"wrapped, the request's": {fmt.Errorf("query: %w", context.DeadlineExceeded), expired, http.StatusServiceUnavailable, "timeout", "WARN"},
		// pgx's connect timeout with the request still in time: a failing
		// dependency, not a slow request.
		"another deadline": {fmt.Errorf("connect: %w", context.DeadlineExceeded), context.Background(), http.StatusInternalServerError, "internal_error", "ERROR"},
		"client gone":      {fmt.Errorf("query: %w", context.Canceled), context.Background(), StatusClientClosedRequest, "client_closed_request", "INFO"},
		// A shared load past its own limit (catalog.EventMicroCache): the
		// error says so, so it is a 503 timeout at WARN, not a failing
		// dependency (decided 2026-11-27, after review).
		"an unavailable error": {apperr.Unavailable("timeout", "Too slow.", time.Second).WithCause(context.DeadlineExceeded),
			context.Background(), http.StatusServiceUnavailable, "timeout", "WARN"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prev)

			rec := httptest.NewRecorder()
			WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(tt.reqCtx), tt.err)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			assertErrorCode(t, rec, tt.wantCode)
			if !strings.Contains(logs.String(), "level="+tt.wantLevel) {
				t.Errorf("log %q, want level %s", logs.String(), tt.wantLevel)
			}
			if e, ok := apperr.As(tt.err); ok && e.RetryAfter > 0 && rec.Header().Get("Retry-After") == "" {
				t.Error("no Retry-After header for an error that has one")
			}
		})
	}
}

func TestWriteErrorOtherErrorsStillInternal(t *testing.T) {
	// Only context errors get the special treatment.
	rec := httptest.NewRecorder()
	WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil), errors.New("boom"))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
}
