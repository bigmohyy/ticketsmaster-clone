package httpx

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
	tests := map[string]struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		"deadline":         {context.DeadlineExceeded, http.StatusServiceUnavailable, "timeout"},
		"wrapped deadline": {fmt.Errorf("query: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, "timeout"},
		"client gone":      {fmt.Errorf("query: %w", context.Canceled), StatusClientClosedRequest, "client_closed_request"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			WriteError(rec, httptest.NewRequest(http.MethodGet, "/", nil), tt.err)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			assertErrorCode(t, rec, tt.wantCode)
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
