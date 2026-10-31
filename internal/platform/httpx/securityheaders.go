package httpx

import "net/http"

// hstsValue tells browsers to reach this host and its subdomains only over
// HTTPS, for two years. "preload" is left out on purpose: it adds the domain
// to a list built into browsers, which is very hard to undo.
const hstsValue = "max-age=63072000; includeSubDomains"

// securityHeaders are set on every response. The API only ever returns
// JSON, so together they make sure a browser never treats a response as a
// web page: nothing in it runs or loads, and no other site can frame it,
// embed it or keep a copy of it.
var securityHeaders = []struct{ name, value string }{
	// Use the Content-Type we send, never guess. Otherwise a browser could
	// treat JSON that contains "<script>" as HTML and run it.
	{"X-Content-Type-Options", "nosniff"},

	// If a response is opened in a browser, it may load and run nothing,
	// and no other page may show it in a frame.
	{"Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'"},

	// The older way to forbid frames, for browsers that predate
	// frame-ancestors. Stops clickjacking.
	{"X-Frame-Options", "DENY"},

	// Never send our URLs (which can carry IDs) to other sites.
	{"Referrer-Policy", "no-referrer"},

	// Other sites can't load our responses through <img>, <script> and
	// similar tags. A frontend's fetch calls are governed by CORS instead,
	// so they are not affected.
	{"Cross-Origin-Resource-Policy", "same-origin"},

	// Browsers and proxies must not keep a copy: responses can be personal
	// (orders, tickets). A handler whose response is public and safe to
	// cache, such as an event page, overrides this with its own value.
	{"Cache-Control", "no-store"},
}

// SecurityHeaders returns middleware that sets the security headers above on
// every response.
//
// They are set before the next handler runs, so every response carries
// them, errors and panics included, and a handler can still replace one
// (for example Cache-Control on a public, cacheable endpoint).
//
// hsts adds Strict-Transport-Security. Enable it only in production, where
// the API is reached over HTTPS: browsers ignore it over plain HTTP, but
// once they accept it they refuse plain HTTP for that host for two years.
func SecurityHeaders(hsts bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			for _, sh := range securityHeaders {
				h.Set(sh.name, sh.value)
			}
			if hsts {
				h.Set("Strict-Transport-Security", hstsValue)
			}
			next.ServeHTTP(w, r)
		})
	}
}
