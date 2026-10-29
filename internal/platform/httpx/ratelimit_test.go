package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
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

func TestGlobalLimitRate(t *testing.T) {
	h := GlobalLimit(ratelimit.NewMemory(100), ratelimit.Rule{Name: "global", Limit: 2, Per: time.Hour}, 100, "/healthz")(ok200)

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

func TestGlobalLimitConcurrency(t *testing.T) {
	// Two slow requests fill both slots; a third is refused straight away.
	release := make(chan struct{})
	var started sync.WaitGroup
	started.Add(2)
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started.Done()
		<-release
	})
	h := GlobalLimit(ratelimit.NewMemory(100), ratelimit.Rule{Name: "global", Limit: 1000, Per: time.Second}, 2)(slow)

	var done sync.WaitGroup
	for range 2 {
		done.Add(1)
		go func() {
			defer done.Done()
			h.ServeHTTP(httptest.NewRecorder(), fromIP("/x", "203.0.113.1"))
		}()
	}
	started.Wait()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, fromIP("/x", "203.0.113.2"))
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("3rd concurrent request: status %d, want 429", rec.Code)
	}
	assertErrorCode(t, rec, "challenge_required")

	// Once the slow requests finish, their slots are free again.
	close(release)
	done.Wait()
	rec = httptest.NewRecorder()
	GlobalLimit(ratelimit.NewMemory(100), ratelimit.Rule{Name: "global", Limit: 1000, Per: time.Second}, 2)(ok200).
		ServeHTTP(rec, fromIP("/x", "203.0.113.2"))
	if rec.Code != http.StatusOK {
		t.Errorf("after slots freed: status %d, want 200", rec.Code)
	}
}
