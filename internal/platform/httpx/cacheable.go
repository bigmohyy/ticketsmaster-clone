package httpx

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// WriteCacheableJSON sends data as a 200 JSON response that browsers and
// shared caches (CDNs, proxies) may keep and reuse for maxAge.
//
// Use it only for public data that is the same for every caller, like a
// venue's seat map. Anything personal or fast-changing keeps the default
// Cache-Control: no-store (see SecurityHeaders).
//
// The response carries an ETag: a fingerprint of the body. When a client
// that already has this exact body asks again, it sends the fingerprint back
// in If-None-Match, and gets 304 Not Modified with no body: the data is not
// sent again.
func WriteCacheableJSON(w http.ResponseWriter, r *http.Request, data any, maxAge time.Duration) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(data); err != nil {
		slog.ErrorContext(r.Context(), "encode JSON response",
			"error", err, "method", r.Method, "path", r.URL.Path)
		writeInternalError(w, r)
		return
	}

	etag := makeETag(buf.Bytes())
	h := w.Header()
	h.Set("ETag", etag)
	// A response that sets a cookie is for this caller only: a shared cache
	// (a CDN) that stored it would replay the Set-Cookie to everyone. A
	// safety net (docs/api-design.md 3.4 D13): no middleware sets a cookie
	// on a cacheable route today (the session middleware never does), and
	// this keeps a future one from having a CDN replay it. The browser may
	// still keep the response.
	visibility := "public"
	if _, setsCookie := h["Set-Cookie"]; setsCookie {
		visibility = "private"
	}
	h.Set("Cache-Control", visibility+", max-age="+strconv.Itoa(ceilSeconds(maxAge, 0)))

	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		// 304 has no body, so it has no Content-Type either. The ETag and
		// Cache-Control headers are still sent: the client's copy is fresh
		// again for another maxAge.
		w.WriteHeader(http.StatusNotModified)
		return
	}

	h.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// makeETag returns a strong ETag for body: the first 16 bytes of its SHA-256,
// in hex and in quotes, as the header requires. Same body, same ETag; any
// change to the body gives a different one.
func makeETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// etagMatches reports whether an If-None-Match header matches etag. The
// header may list several ETags separated by commas, or be "*" (matches
// anything). For If-None-Match the comparison is "weak": a W/ prefix on
// either side is ignored (RFC 9110, section 13.1.2).
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	want := strings.TrimPrefix(etag, "W/")
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == want {
			return true
		}
	}
	return false
}
