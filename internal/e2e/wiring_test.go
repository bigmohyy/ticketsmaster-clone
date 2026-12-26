package e2e_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 3: the middleware every request goes through, as wired in the real
// server: request IDs, security headers, CORS, the Origin check and the
// rate limits.

// TestRequestIDInAnswerAndLog: a visitor reads the concert's event page.
// Checks that the answer carries an X-Request-ID, and that the API's log
// line for that request carries the same request_id.
func TestRequestIDInAnswerAndLog(t *testing.T) {
	env := e2e.Start(t)
	r := env.Anonymous().Get(t, fmt.Sprintf("/api/v1/events/%d", e2e.EventConcert)).Expect(t, 200)
	id := r.Header.Get("X-Request-ID")
	if id == "" {
		t.Fatal("no X-Request-ID")
	}
	path := fmt.Sprintf("path=/api/v1/events/%d", e2e.EventConcert)
	e2e.Eventually(t, 2*time.Second, func() bool {
		for _, line := range env.Logs() {
			if strings.Contains(line, "msg=request ") && strings.Contains(line, path) &&
				strings.Contains(line, "request_id="+id) {
				return true
			}
		}
		return false
	}, "the request's log line with request_id=%s", id)

	// An error answer carries the same ID in its body.
	bad := env.Anonymous().Get(t, "/api/v1/events/999999999").Expect(t, 404)
	e := bad.Error(t)
	if e.RequestID == "" || e.RequestID != bad.Header.Get("X-Request-ID") {
		t.Errorf("error body's request_id %q, header %q: want the same, not empty", e.RequestID, bad.Header.Get("X-Request-ID"))
	}
}

// TestSecurityHeaders: a visitor calls /healthz and GET /me (401 without a
// session), outside production. Checks the security headers on both
// (nosniff, frame DENY, no referrer, no-store), and that there is no HSTS
// outside production.
func TestSecurityHeaders(t *testing.T) {
	env := e2e.Start(t)
	for _, path := range []string{"/healthz", "/api/v1/me"} {
		h := env.Anonymous().Get(t, path).Header
		want := map[string]string{
			"X-Content-Type-Options": "nosniff",
			"X-Frame-Options":        "DENY",
			"Referrer-Policy":        "no-referrer",
			"Cache-Control":          "no-store",
		}
		for name, value := range want {
			if got := h.Get(name); got != value {
				t.Errorf("%s: %s is %q, want %q", path, name, got, value)
			}
		}
		if got := h.Get("Strict-Transport-Security"); got != "" {
			t.Errorf("%s: HSTS %q outside production", path, got)
		}
	}
}

// TestCORSPreflight: a browser sends a preflight (OPTIONS) for a POST from
// the allowed origin, then from another site. Checks that the allowed one
// gets 204 with the CORS headers (its origin, credentials allowed, POST
// allowed), and the other gets no CORS headers at all.
func TestCORSPreflight(t *testing.T) {
	env := e2e.Start(t)
	preflight := func(origin string) *e2e.Response {
		req, err := http.NewRequest(http.MethodOptions, env.APIURL+"/api/v1/holds", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "POST")
		req.Header.Set("Access-Control-Request-Headers", "content-type")
		r, err := env.Anonymous().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	ok := preflight(e2e.Origin)
	if ok.Status != 204 {
		t.Errorf("allowed preflight: status %d, want 204", ok.Status)
	}
	if got := ok.Header.Get("Access-Control-Allow-Origin"); got != e2e.Origin {
		t.Errorf("Access-Control-Allow-Origin %q, want %q", got, e2e.Origin)
	}
	if got := ok.Header.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("Access-Control-Allow-Credentials %q, want true", got)
	}
	if got := ok.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(got, "POST") {
		t.Errorf("Access-Control-Allow-Methods %q, want POST in it", got)
	}

	other := preflight("http://evil.example")
	for name := range other.Header {
		if strings.HasPrefix(name, "Access-Control-") {
			t.Errorf("a preflight from another site got %s: %q", name, other.Header.Get(name))
		}
	}
}

// TestPostWithoutOriginRefused: a logged-in fan's session cookie is sent
// with a POST /holds that has no Origin header (a form posted from
// elsewhere, or a script). Checks 403 origin_not_allowed, and that no hold
// was made.
func TestPostWithoutOriginRefused(t *testing.T) {
	env := e2e.Start(t)
	fan := env.NewFan(t)
	seat := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]

	body := fmt.Sprintf(`{"event_id":%d,"ticket_ids":[%d]}`, e2e.EventConcert, seat)
	for _, origin := range []string{"", "http://evil.example"} {
		req, err := http.NewRequest(http.MethodPost, env.APIURL+"/api/v1/holds", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", fan.CookieHeader())
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		// A plain client: the e2e Client always adds the allowed Origin.
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		r := &e2e.Response{Status: resp.StatusCode, Header: resp.Header, Body: raw}
		if r.Status != 403 || r.Error(t).Code != "origin_not_allowed" {
			t.Errorf("origin %q: status %d, body %s; want 403 origin_not_allowed", origin, r.Status, raw)
		}
	}
	if n := env.Count(t, `SELECT count(*) FROM holds WHERE user_id = $1`, fan.UserID); n != 0 {
		t.Errorf("the fan has %d holds, want 0", n)
	}
	// The same request with the allowed Origin goes through: the 403s were
	// the Origin check's, not the session's.
	fan.Hold(t, e2e.EventConcert, seat)
}

// TestSignupRateLimit: the API runs with RATE_LIMIT_SIGNUP=2/1h. A visitor
// signs up twice, then a third time. Checks that the third gets 429
// rate_limited with a Retry-After in seconds, and, when the environment
// has redis-limits, that the signup bucket is stored there (so a second
// API server would share it).
func TestSignupRateLimit(t *testing.T) {
	env := e2e.Start(t, e2e.Settings{"RATE_LIMIT_SIGNUP": "2/1h"})
	env.NewFan(t)
	env.NewFan(t)

	r := env.Anonymous().Post(t, "/api/v1/auth/signup", map[string]string{
		"email":      "third-signup@example.com",
		"password":   "a long enough password here",
		"first_name": "Third",
		"last_name":  "Signup",
	})
	r.ExpectError(t, 429, "rate_limited")
	if secs, err := strconv.Atoi(r.Header.Get("Retry-After")); err != nil || secs <= 0 {
		t.Errorf("Retry-After %q, want a positive number of seconds", r.Header.Get("Retry-After"))
	}

	if env.LimitsRedisURL == "" {
		t.Log("no RATE_LIMIT_REDIS_URL: the limit is in memory, nothing to look at in redis-limits")
		return
	}
	opts, err := redis.ParseURL(env.LimitsRedisURL)
	if err != nil {
		t.Fatal(err)
	}
	limits := redis.NewClient(opts)
	defer func() { _ = limits.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	keys, err := limits.Keys(ctx, "ratelimit:signup:v1:*").Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Errorf("signup keys in redis-limits: %v, want one (the client's bucket)", keys)
	}
}
