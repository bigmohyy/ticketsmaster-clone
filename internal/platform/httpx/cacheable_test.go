package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func serveCacheable(t *testing.T, ifNoneMatch string, data any) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	WriteCacheableJSON(rec, req, data, time.Hour)
	return rec
}

func TestWriteCacheableJSONSendsBodyAndCacheHeaders(t *testing.T) {
	rec := serveCacheable(t, "", map[string]int{"a": 1})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != "{\"a\":1}\n" {
		t.Errorf("body = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=3600" {
		t.Errorf("Cache-Control = %q, want public, max-age=3600", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	etag := rec.Header().Get("ETag")
	if len(etag) != 34 || etag[0] != '"' || etag[33] != '"' {
		t.Errorf("ETag = %q, want 32 hex characters in quotes", etag)
	}
}

func TestWriteCacheableJSONETagFollowsTheBody(t *testing.T) {
	a1 := serveCacheable(t, "", map[string]int{"a": 1}).Header().Get("ETag")
	a2 := serveCacheable(t, "", map[string]int{"a": 1}).Header().Get("ETag")
	b := serveCacheable(t, "", map[string]int{"a": 2}).Header().Get("ETag")

	if a1 != a2 {
		t.Errorf("same body, different ETags: %s and %s", a1, a2)
	}
	if a1 == b {
		t.Errorf("different bodies, same ETag %s", a1)
	}
}

func TestWriteCacheableJSONAnswers304WhenTheClientIsUpToDate(t *testing.T) {
	data := map[string]int{"a": 1}
	etag := serveCacheable(t, "", data).Header().Get("ETag")

	tests := []struct {
		name        string
		ifNoneMatch string
		want        int
	}{
		{"same ETag", etag, http.StatusNotModified},
		{"weak form of the same ETag", "W/" + etag, http.StatusNotModified},
		{"in a list", `"other", ` + etag, http.StatusNotModified},
		{"any version", "*", http.StatusNotModified},
		{"an old version", `"0123456789abcdef0123456789abcdef"`, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := serveCacheable(t, tt.ifNoneMatch, data)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
			if tt.want == http.StatusNotModified {
				if rec.Body.Len() != 0 {
					t.Errorf("304 has a body: %q", rec.Body.String())
				}
				if rec.Header().Get("ETag") != etag || rec.Header().Get("Cache-Control") == "" {
					t.Error("304 should still carry ETag and Cache-Control")
				}
			}
		})
	}
}

// A response that already sets a cookie (none does today: this is D13's
// safety net, for a future middleware that would) is private: a shared
// cache must never replay the Set-Cookie to other fans. The 304 is private
// too.
func TestWriteCacheableJSONIsPrivateWhenItSetsACookie(t *testing.T) {
	for _, ifNoneMatch := range []string{"", "*"} {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		http.SetCookie(rec, &http.Cookie{Name: "__Host-session", Value: "", MaxAge: -1})
		WriteCacheableJSON(rec, req, map[string]int{"a": 1}, time.Hour)
		if got := rec.Header().Get("Cache-Control"); got != "private, max-age=3600" {
			t.Errorf("If-None-Match %q: Cache-Control = %q, want private, max-age=3600", ifNoneMatch, got)
		}
	}
}
