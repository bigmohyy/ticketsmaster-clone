package httpx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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

// errPgxWriteTimeout and errPgxReadTimeout have the shape of pgx's errors when a
// context cuts a query short while it is written or its answer read: the
// network's i/o timeout, wrapped ("write failed: write tcp ...: i/o
// timeout", "timeout: read tcp ...: i/o timeout"), then by our repositories.
var (
	errPgxWriteTimeout = fmt.Errorf("list buyable tickets of event 2: %w",
		wrapped{"write failed", &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}})
	errPgxReadTimeout = fmt.Errorf("list buyable tickets of event 2: %w",
		wrapped{"timeout", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}})
)

// wrapped is an error wrapping another, as pgx's writeError and errTimeout.
type wrapped struct {
	prefix string
	err    error
}

func (w wrapped) Error() string { return w.prefix + ": " + w.err.Error() }
func (w wrapped) Unwrap() error { return w.err }

func TestWriteErrorContextErrors(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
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
		// The request's deadline cut pgx short mid-write or mid-read: pgx
		// returns the network's timeout, in these two shapes (seen in the
		// load tests of 2027-01-01), not context.DeadlineExceeded.
		"the request's deadline, mid-write":  {errPgxWriteTimeout, expired, http.StatusServiceUnavailable, "timeout", "WARN"},
		"the request's deadline, mid-read":   {errPgxReadTimeout, expired, http.StatusServiceUnavailable, "timeout", "WARN"},
		"the client gone, mid-write":         {errPgxWriteTimeout, cancelled, StatusClientClosedRequest, "client_closed_request", "INFO"},
		"a network timeout, request in time": {errPgxWriteTimeout, context.Background(), http.StatusInternalServerError, "internal_error", "ERROR"},
		"another error after the deadline":   {errors.New("syntax error"), expired, http.StatusInternalServerError, "internal_error", "ERROR"},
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
