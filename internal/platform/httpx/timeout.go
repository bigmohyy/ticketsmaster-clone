package httpx

import (
	"context"
	"net/http"
	"time"
)

// Timeout returns middleware that gives every request a deadline: its
// context is cancelled after d.
//
// Go can't stop a running handler from outside, so this works through the
// context. Everything that respects it stops at the deadline: pgx cancels
// the query in Postgres and returns an error, and the handler passes that
// error to WriteError, which answers 503 with code "timeout". The request
// then frees its ConcurrencyLimit slot, and its database connection if the
// query ran on the request's context, instead of holding them while doing
// work nobody is waiting for. Work detached from the request is not
// stopped: the event page's shared load (catalog.EventMicroCache) runs on
// its own context, so it keeps its connection until it finishes, its own
// 5s limit passes, or every waiting request has left.
//
// Code that ignores the context (a CPU loop, time.Sleep) is not stopped.
//
// A handler can set a shorter deadline of its own (like /readyz), but never
// a longer one: a context's deadline can only shrink as it is passed down.
//
// d must be shorter than the server's WriteTimeout, or the connection's
// write deadline passes first and the timeout response can't be sent.
func Timeout(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel() // stops the timer as soon as the request ends
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
