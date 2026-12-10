package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

var ok200 = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})

// fromIP returns a request to path whose context carries the given client IP,
// as it would after RealIP.
func fromIP(path, ip string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	return r.WithContext(reqctx.WithClientIP(r.Context(), netip.MustParseAddr(ip)))
}

// threePerHour leaves no time for refills during a test.
var threePerHour = ratelimit.Rule{Name: "t", Limit: 3, Per: time.Hour}

func TestRateLimitHeadersAndRefusal(t *testing.T) {
	captureLogs(t)
	h := RateLimit(ratelimit.NewMemory(100), threePerHour, ByIP)(ok200)

	for i, wantRemaining := range []string{"2", "1", "0"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, fromIP("/x", "203.0.113.7"))
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i+1, rec.Code)
		}
		if got := rec.Header().Get("X-RateLimit-Limit"); got != "3" {
			t.Errorf("X-RateLimit-Limit = %q, want 3", got)
		}
		if got := rec.Header().Get("X-RateLimit-Remaining"); got != wantRemaining {
			t.Errorf("request %d: X-RateLimit-Remaining = %q, want %s", i+1, got, wantRemaining)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, fromIP("/x", "203.0.113.7"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("4th request: status %d, want 429", rec.Code)
	}
	assertErrorCode(t, rec, "rate_limited")
	// One token refills every 20 minutes.
	if got := rec.Header().Get("Retry-After"); got != "1200" {
		t.Errorf("Retry-After = %q, want 1200", got)
	}
	if got := rec.Header().Get("X-RateLimit-Reset"); got != "3600" {
		t.Errorf("X-RateLimit-Reset = %q, want 3600", got)
	}
}

func TestRateLimitIsPerClient(t *testing.T) {
	h := RateLimit(ratelimit.NewMemory(100), ratelimit.Rule{Name: "t", Limit: 1, Per: time.Hour}, ByIP)(ok200)

	send := func(ip string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, fromIP("/x", ip))
		return rec.Code
	}

	tests := []struct {
		ip   string
		want int
		why  string
	}{
		{"203.0.113.7", 200, "first IPv4 client"},
		{"203.0.113.7", 429, "same IPv4 again"},
		{"203.0.113.8", 200, "a different IPv4 address is a different client"},
		{"2001:db8:1:2::1", 200, "first IPv6 client"},
		{"2001:db8:1:2::ffff", 429, "same /64, different address: rotating doesn't help"},
		{"2001:db8:1:3::1", 200, "a different /64 is a different client"},
	}
	for _, tt := range tests {
		if got := send(tt.ip); got != tt.want {
			t.Errorf("%s (%s): status %d, want %d", tt.ip, tt.why, got, tt.want)
		}
	}
}

func TestRateLimitExemptAndUnkeyed(t *testing.T) {
	h := RateLimit(ratelimit.NewMemory(100), ratelimit.Rule{Name: "t", Limit: 1, Per: time.Hour}, ByIP, "/healthz")(ok200)

	for range 5 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, fromIP("/healthz", "203.0.113.7"))
		if rec.Code != http.StatusOK || rec.Header().Get("X-RateLimit-Limit") != "" {
			t.Fatalf("exempt path was limited: %d %v", rec.Code, rec.Header())
		}
	}

	// No client IP in the context (RealIP didn't run): let through.
	for range 5 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("unkeyed request: status %d, want 200", rec.Code)
		}
	}
}

// brokenLimiter always fails, like an unreachable Redis would.
type brokenLimiter struct{}

func (brokenLimiter) Allow(context.Context, ratelimit.Rule, string) (ratelimit.Result, error) {
	return ratelimit.Result{}, errors.New("redis: connection refused")
}
func (brokenLimiter) Peek(context.Context, ratelimit.Rule, string) (ratelimit.Result, error) {
	return ratelimit.Result{}, errors.New("redis: connection refused")
}
func (brokenLimiter) Reset(context.Context, ratelimit.Rule, string) error { return nil }

func TestRateLimitFailsOpen(t *testing.T) {
	logs := captureLogs(t)
	rec := httptest.NewRecorder()

	RateLimit(brokenLimiter{}, threePerHour, ByIP)(ok200).ServeHTTP(rec, fromIP("/x", "203.0.113.7"))

	if rec.Code != http.StatusOK {
		t.Errorf("status %d, want 200: a broken limiter must not block traffic", rec.Code)
	}
	if line := onlyLine(t, logs); line["msg"] != "rate limiter failed" {
		t.Errorf("log = %v, want rate limiter failed", line["msg"])
	}
}

// The configured defaults, as the server uses them.
var (
	anonymousRule = ratelimit.Rule{Name: "client_anonymous", Limit: 600, Per: time.Minute}
	userRule      = ratelimit.Rule{Name: "client_user", Limit: 1200, Per: time.Minute}
)

// asUser returns req as the session middleware leaves it for a logged-in
// fan: the user ID in the context.
func asUser(req *http.Request, id int64) *http.Request {
	return req.WithContext(reqctx.WithUserID(req.Context(), id))
}

// recordingLimiter records the rule and key of every Allow, then asks a
// real limiter.
type recordingLimiter struct {
	ratelimit.Limiter
	calls []string // "rule:key"
}

func (l *recordingLimiter) Allow(ctx context.Context, rule ratelimit.Rule, key string) (ratelimit.Result, error) {
	l.calls = append(l.calls, rule.Name+":"+key)
	return l.Limiter.Allow(ctx, rule, key)
}

// Anonymous requests use the anonymous rule by IP, logged-in ones the user
// rule by user ID, and only that: never also counted per IP.
func TestClientLimitPicksTheRuleAndKey(t *testing.T) {
	tests := []struct {
		name      string
		req       *http.Request
		wantLimit string
		wantCall  string
	}{
		{"anonymous", fromIP("/x", "203.0.113.7"), "600", "client_anonymous:203.0.113.7"},
		{"anonymous IPv6: its /64", fromIP("/x", "2001:db8:1:2::1"), "600", "client_anonymous:2001:db8:1:2::/64"},
		{"logged in", asUser(fromIP("/x", "203.0.113.7"), 42), "1200", "client_user:42"},
		{"logged in, no IP known", asUser(httptest.NewRequest(http.MethodGet, "/x", nil), 42), "1200", "client_user:42"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limiter := &recordingLimiter{Limiter: ratelimit.NewMemory(100)}
			rec := httptest.NewRecorder()
			ClientLimit(limiter, anonymousRule, userRule)(ok200).ServeHTTP(rec, tt.req)

			if got := rec.Header().Get("X-RateLimit-Limit"); got != tt.wantLimit {
				t.Errorf("X-RateLimit-Limit = %q, want %s", got, tt.wantLimit)
			}
			if len(limiter.calls) != 1 || limiter.calls[0] != tt.wantCall {
				t.Errorf("limiter calls %v, want exactly [%s]", limiter.calls, tt.wantCall)
			}
		})
	}
}

// Each user has a bucket of their own, two users behind one IP included,
// and a user's requests don't use up the IP's anonymous bucket.
func TestClientLimitBucketsPerUser(t *testing.T) {
	onePerHour := func(name string) ratelimit.Rule { return ratelimit.Rule{Name: name, Limit: 1, Per: time.Hour} }
	h := ClientLimit(ratelimit.NewMemory(100), onePerHour("client_anonymous"), onePerHour("client_user"))(ok200)
	send := func(req *http.Request) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	const office = "203.0.113.7"
	tests := []struct {
		req  *http.Request
		want int
		why  string
	}{
		{asUser(fromIP("/x", office), 1), 200, "user 1's first request"},
		{asUser(fromIP("/x", office), 1), 429, "user 1 again: their own bucket is empty"},
		{asUser(fromIP("/x", office), 2), 200, "user 2 behind the same IP: a bucket of their own"},
		{asUser(fromIP("/x", "198.51.100.9"), 1), 429, "user 1 from another IP: still user 1's bucket"},
		{fromIP("/x", office), 200, "anonymous from that IP: the users didn't use its bucket"},
		{fromIP("/x", office), 429, "anonymous again: the IP's bucket is empty"},
		{asUser(fromIP("/x", office), 3), 200, "user 3 from that IP: not limited by the IP's bucket"},
	}
	for _, tt := range tests {
		if got := send(tt.req); got != tt.want {
			t.Errorf("%s: status %d, want %d", tt.why, got, tt.want)
		}
	}
}

func TestClientLimitRefusal(t *testing.T) {
	captureLogs(t)
	h := ClientLimit(ratelimit.NewMemory(100), anonymousRule, threePerHour)(ok200)
	var rec *httptest.ResponseRecorder
	for range 4 {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, asUser(fromIP("/x", "203.0.113.7"), 42))
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("4th request: status %d, want 429", rec.Code)
	}
	assertErrorCode(t, rec, "rate_limited")
	if got := rec.Header().Get("Retry-After"); got != "1200" {
		t.Errorf("Retry-After = %q, want 1200", got)
	}
}

func TestClientLimitExemptAndUnkeyed(t *testing.T) {
	onePerHour := ratelimit.Rule{Name: "t", Limit: 1, Per: time.Hour}
	h := ClientLimit(ratelimit.NewMemory(100), onePerHour, onePerHour, "/healthz")(ok200)

	for _, req := range []*http.Request{
		fromIP("/healthz", "203.0.113.7"),
		asUser(fromIP("/healthz", "203.0.113.7"), 42),
	} {
		for range 3 {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || rec.Header().Get("X-RateLimit-Limit") != "" {
				t.Fatalf("exempt path was limited: %d %v", rec.Code, rec.Header())
			}
		}
	}
	// Anonymous with no client IP (RealIP didn't run): let through.
	for range 3 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("unkeyed request: status %d, want 200", rec.Code)
		}
	}
}

func TestClientLimitFailsOpen(t *testing.T) {
	for name, req := range map[string]*http.Request{
		"anonymous": fromIP("/x", "203.0.113.7"),
		"logged in": asUser(fromIP("/x", "203.0.113.7"), 42),
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			rec := httptest.NewRecorder()
			ClientLimit(brokenLimiter{}, anonymousRule, userRule)(ok200).ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Errorf("status %d, want 200: a broken limiter must not block traffic", rec.Code)
			}
			if line := onlyLine(t, logs); line["msg"] != "rate limiter failed" {
				t.Errorf("log = %v, want rate limiter failed", line["msg"])
			}
		})
	}
}

func TestGlobalLimitRate(t *testing.T) {
	h := GlobalLimit(ratelimit.NewMemory(100), ratelimit.Rule{Name: "global", Limit: 2, Per: time.Hour}, "/healthz")(ok200)

	// Different clients share the one global bucket.
	for _, ip := range []string{"203.0.113.1", "203.0.113.2"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, fromIP("/x", ip))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d, want 200", ip, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, fromIP("/x", "203.0.113.3"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd request: status %d, want 429", rec.Code)
	}
	assertErrorCode(t, rec, "challenge_required")
	if rec.Header().Get("Retry-After") == "" {
		t.Error("missing Retry-After")
	}
	if rec.Header().Get("X-RateLimit-Limit") != "" {
		t.Error("the global limit must not advertise capacity in X-RateLimit headers")
	}

	// Health checks still pass while the server is over its limit.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, fromIP("/healthz", "10.0.0.1"))
	if rec.Code != http.StatusOK {
		t.Errorf("/healthz: status %d, want 200 even when over the global limit", rec.Code)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	// Two slow requests fill both slots; a third is refused straight away.
	release := make(chan struct{})
	var started sync.WaitGroup
	started.Add(2)
	var blocking atomic.Bool
	blocking.Store(true)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blocking.Load() && r.URL.Path != "/healthz" {
			started.Done()
			<-release
		}
	})
	h := ConcurrencyLimit(2, "/healthz")(handler)

	var done sync.WaitGroup
	for range 2 {
		done.Go(func() { h.ServeHTTP(httptest.NewRecorder(), fromIP("/x", "203.0.113.1")) })
	}
	started.Wait()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, fromIP("/x", "203.0.113.2"))
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("3rd concurrent request: status %d, want 429", rec.Code)
	}
	assertErrorCode(t, rec, "challenge_required")
	if rec.Header().Get("Retry-After") == "" {
		t.Error("missing Retry-After")
	}
	// Health checks pass even with every slot taken.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, fromIP("/healthz", "10.0.0.1"))
	if rec.Code != http.StatusOK {
		t.Errorf("/healthz with every slot taken: status %d, want 200", rec.Code)
	}

	// Once the slow requests finish, their slots are free again.
	blocking.Store(false)
	close(release)
	done.Wait()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, fromIP("/x", "203.0.113.2"))
	if rec.Code != http.StatusOK {
		t.Errorf("after the slots were freed: status %d, want 200", rec.Code)
	}
}

// ByUser keys a request by its user ID, and can't key one without a user.
func TestByUser(t *testing.T) {
	if key, ok := ByUser(asUser(httptest.NewRequest(http.MethodPost, "/", nil), 42)); !ok || key != "42" {
		t.Errorf("a logged-in request: %q, %v; want \"42\"", key, ok)
	}
	if key, ok := ByUser(httptest.NewRequest(http.MethodPost, "/", nil)); ok {
		t.Errorf("an anonymous request: %q; want no key", key)
	}
}
