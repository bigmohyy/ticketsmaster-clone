package httpx

import (
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/routing"
)

// LogRequests returns middleware that writes one log line per request, after
// the response has been sent:
//
//	level=INFO msg=request method=GET path=/api/v1/events/42
//	  route=/api/v1/events/{event_id} status=200 bytes=1532 duration_ms=12.4
//	  client_ip=127.0.0.1 remote_addr=127.0.0.1:52144 user_agent=curl/8.9.1
//	  request_id=0192b5c4-… user_id=42
//
// user_id appears when the request was logged in. The session middleware
// runs further in and finds the user only after this one has started, so
// LogRequests gives the request an empty user slot (reqctx.WithUserSlot)
// before calling next; the session middleware fills it, and every log line
// of the request, this one included, reads it.
//
// The level follows the status: 5xx is ERROR, 4xx is WARN, anything else is
// INFO. Requests to quietPaths (health checks, which platforms call every
// few seconds) are logged at DEBUG while they succeed, so they don't flood
// production logs, and at the usual level when they fail.
//
// The query string is never logged: it can hold presale codes, search terms
// or tokens.
//
// It must run after RequestID and RealIP, so the line carries the request ID
// and the client IP.
func LogRequests(quietPaths ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w}
			r = r.WithContext(reqctx.WithOutcomeSlot(reqctx.WithUserSlot(r.Context())))

			next.ServeHTTP(rec, r)

			quiet := slices.Contains(quietPaths, r.URL.Path)
			level := requestLevel(rec.Status(), quiet, reqctx.ExpectedOutage(r.Context()))
			slog.LogAttrs(r.Context(), level, "request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.String("route", routePattern(r)),
				slog.Int("status", rec.Status()),
				slog.Int64("bytes", rec.bytes),
				slog.Float64("duration_ms", milliseconds(time.Since(start))),
				slog.String("client_ip", clientIPString(r)),
				slog.String("remote_addr", r.RemoteAddr),
				slog.String("user_agent", r.UserAgent()),
			)
		})
	}
}

// requestLevel picks the log level for a finished request. A 503 the
// program answers by design during a dependency's outage (expected:
// reqctx.SetExpectedOutage) is WARN like a 4xx, its cause logged on its own
// line; every other 5xx is ERROR (owner's decision (b), 2026-12-30).
func requestLevel(status int, quiet, expected bool) slog.Level {
	switch {
	case status == http.StatusServiceUnavailable && expected:
		return slog.LevelWarn
	case status >= 500:
		return slog.LevelError
	case status >= 400:
		return slog.LevelWarn
	case quiet:
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}

// routePattern returns the request's route, such as "/events/{event_id}",
// as the metrics and traces name it (routing.Pattern): a request a
// middleware refused before routing (a 429, a 403) is looked up in the
// router, and one no route matches (a 404, a 405) is routing.Unmatched.
// Unlike the path, it is the same for every event, so requests to one
// endpoint can be grouped. "" only outside a chi router, where there is
// no router to ask.
//
// chi fills it in while routing, which happens inside next, so it must be
// read after next has returned.
func routePattern(r *http.Request) string {
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		return routing.Pattern(rctx, r)
	}
	return ""
}

// clientIPString returns the client IP found by RealIP, or "" if RealIP
// didn't run. remote_addr is logged next to it: behind a proxy, that is the
// proxy's address, which helps when debugging the proxy setup.
func clientIPString(r *http.Request) string {
	if ip, ok := reqctx.ClientIP(r.Context()); ok {
		return ip.String()
	}
	return ""
}

// milliseconds converts d to milliseconds, rounded to 3 decimal places.
// A plain number is easier for log tools to sort and filter than "12.4ms".
func milliseconds(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}

// statusRecorder wraps a ResponseWriter and remembers the status code and
// the number of body bytes written, which the original can't report back.
// Everything is still passed through to the original unchanged.
type statusRecorder struct {
	http.ResponseWriter
	status int   // 0 until the handler sets one
	bytes  int64 // body bytes written so far
}

// WriteHeader records the status, then passes it on.
func (s *statusRecorder) WriteHeader(code int) {
	// 1xx statuses (like 103 Early Hints) are informational and may be sent
	// before the real one, so only the first status of 200 or more counts.
	if s.status == 0 && code >= 200 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

// Write counts the bytes, then passes them on. Writing a body without
// calling WriteHeader first means 200, the same as net/http does.
func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += int64(n)
	return n, err
}

// Status returns the status sent to the client. A handler that writes
// nothing at all still sends 200.
func (s *statusRecorder) Status() int {
	if s.status == 0 {
		return http.StatusOK
	}
	return s.status
}

// Unwrap returns the original ResponseWriter. http.ResponseController uses
// it to reach features the wrapper doesn't have itself, such as Flush for
// streaming responses.
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}
