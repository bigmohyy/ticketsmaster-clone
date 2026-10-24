package httpx

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// RequestIDHeader is the header that carries the request ID, both on the
// way in (from a proxy or caller) and on the way out (to the client).
const RequestIDHeader = "X-Request-ID"

// maxRequestIDLen is the longest incoming request ID we accept.
const maxRequestIDLen = 64

// RequestID is middleware that gives every request an ID.
//
// If the request already has a valid X-Request-ID (for example set by nginx
// or a calling service), that ID is kept, so their logs and ours can be
// matched. Otherwise a new UUID v7 is generated. The ID is stored in the
// request context (read it with reqctx.RequestID), added to every log line
// written with that context, and returned in the X-Request-ID response
// header.
//
// It must run before any other middleware, so they can all use the ID.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(RequestIDHeader)
		if !validRequestID(id) {
			id = newRequestID()
		}

		// Set before calling next, so the header is there even if a later
		// handler writes the response or panics.
		w.Header().Set(RequestIDHeader, id)

		ctx := reqctx.WithRequestID(r.Context(), id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// newRequestID returns a new UUID v7. Its first part is a timestamp, so IDs
// sort roughly by the time they were created.
func newRequestID() string {
	// NewV7 fails only if the system's random source fails, which Go treats
	// as fatal anyway.
	return uuid.Must(uuid.NewV7()).String()
}

// validRequestID reports whether an incoming ID is safe to keep: 1 to 64
// characters, each a letter, digit, '-', '_' or '.'.
//
// The ID is written into logs and responses, so anything else is rejected:
// newlines could forge extra log lines, quotes could break log formats, and
// very long values would bloat every log line.
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}
