package httpx

import (
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
)

// Recover is middleware that turns a panic in a later handler into a logged
// error and a normal JSON 500, instead of a dropped connection.
//
// A panic is a bug, not an expected failure: expected failures are returned
// as errors. When one happens, Recover:
//   - logs "panic recovered" at ERROR with the panic value, the full stack
//     trace and the request ID;
//   - sends the usual internal_error response, which never includes the
//     panic's details;
//   - returns normally, so the middleware above it (logging) records an
//     ordinary 500.
//
// If the handler had already started sending its response, a 500 can no
// longer be sent. Recover then logs the panic and aborts the connection, so
// the client sees a broken response rather than one that looks complete.
//
// It only catches panics in the request's own goroutine. A goroutine started
// by a handler must recover its own panics, or it crashes the program.
//
// It must run after LogRequests, so the 500 it sends is logged.
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Recover needs to know whether the response has started, so it
		// wraps w the same way the logging middleware does.
		rec := &statusRecorder{ResponseWriter: w}

		defer func() {
			v := recover()
			if v == nil {
				return // no panic: the request finished normally
			}

			// ErrAbortHandler is Go's way of aborting a response on purpose.
			if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(v) // the http.server will handle it this isn't ours to handle
			}

			started := rec.status != 0 //checking the handler sent the status code or not
			slog.LogAttrs(r.Context(), slog.LevelError, "panic recovered",
				slog.Any("panic", v), //can be anything int, string anything
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Bool("response_started", started),
				slog.String("stack", string(debug.Stack())),
			)
			//if it is half written abort again same as the one above
			if started {
				panic(http.ErrAbortHandler)
			}
			writeInternalError(rec, r)
		}()

		next.ServeHTTP(rec, r)
	})
}
