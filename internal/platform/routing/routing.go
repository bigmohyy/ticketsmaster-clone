// Package routing tells the HTTP middleware outside a chi router (metrics,
// tracing) which route a request was for, and what status it got, so
// requests are named by their route pattern, never their raw path. It
// imports nothing of ours.
package routing

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// Unmatched is the route of a request no route matched (a 404 or a scan of
// made-up paths), or whose method the route lacks: one name for all of
// them, never the path.
const Unmatched = "unmatched"

// WithRouteContext returns r with a chi route context, and that context: the
// one r has (inside a chi router, Use), or a new one for a middleware
// around a router. A router finding a route context in the request uses it
// rather than one from its pool (which it would reset after serving,
// before the middleware reads the pattern).
func WithRouteContext(r *http.Request) (*http.Request, *chi.Context) {
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		return r, rctx
	}
	rctx := chi.NewRouteContext()
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx)), rctx
}

// Pattern is the request's route pattern (chi's, /api/v1/holds/{hold_id}),
// or Unmatched; read it once the request is answered. A request answered by
// middleware before the router matched it (the API's rate limits, the
// Origin check and the in-progress cap run first, so a 429 or 403 never
// reaches its route) has no pattern yet, or only a mount's ("/api/v1/*"):
// its route is then looked up in the router the request went through (the
// owner's decision (a), review of build step 3a). A path no route matches,
// or a method the route lacks (404, 405), is Unmatched. Around a router
// (fakepay) there is no router to ask, and none is needed: nothing there
// answers before routing.
func Pattern(rctx *chi.Context, r *http.Request) string {
	route := rctx.RoutePattern()
	if (route == "" || strings.HasSuffix(route, "/*")) && rctx.Routes != nil {
		return Find(rctx.Routes, r)
	}
	if route == "" || strings.HasSuffix(route, "/*") {
		return Unmatched
	}
	return route
}

// Find looks the request's route up in routes without serving it: its
// pattern, or Unmatched (no route, a method the route lacks, or only a
// mount's catch-all).
func Find(routes chi.Routes, r *http.Request) string {
	path := r.URL.RawPath
	if path == "" {
		path = r.URL.Path
	}
	route := routes.Find(chi.NewRouteContext(), r.Method, path)
	if route == "" || strings.HasSuffix(route, "/*") {
		return Unmatched
	}
	return route
}

// Method is the method, or "other" for one outside the standard set (a
// client can send any word: never a metric label or a span name).
func Method(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	}
	return "other"
}

// StatusRecorder remembers the status code a handler wrote. It implements
// only Write and WriteHeader, plus Unwrap: a handler needing the
// connection's other features (Phase 3's live seat updates over SSE flush
// as they go) must reach them through http.ResponseController, which finds
// the real writer through Unwrap, never with a type assertion such as
// w.(http.Flusher), which fails on this wrapper.
type StatusRecorder struct {
	http.ResponseWriter
	status int
}

// NewStatusRecorder wraps w.
func NewStatusRecorder(w http.ResponseWriter) *StatusRecorder {
	return &StatusRecorder{ResponseWriter: w}
}

// WriteHeader records the first status written.
func (r *StatusRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

// Write records 200 when the handler wrote a body without a status.
func (r *StatusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap gives http.ResponseController the real writer (flushing, the
// per-request deadlines).
func (r *StatusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// Status is the status written, 200 when the handler wrote nothing (what
// Go's server sends then).
func (r *StatusRecorder) Status() int {
	if r.status == 0 {
		return http.StatusOK
	}
	return r.status
}
