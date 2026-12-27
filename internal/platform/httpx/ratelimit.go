package httpx

import (
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// KeyFunc returns the rate limit key for a request, or ok=false if the
// request can't be keyed (it is then let through, and the global limit
// still applies).
type KeyFunc func(r *http.Request) (key string, ok bool)

// ByIP keys requests by client IP, as found by RealIP. IPv6 clients are
// keyed by their /64 network: one home or phone usually owns a whole /64
// and can switch addresses inside it at will, so a single address would be
// trivial to rotate around.
func ByIP(r *http.Request) (string, bool) {
	ip, ok := reqctx.ClientIP(r.Context())
	if !ok {
		return "", false
	}
	return ipKey(ip), true
}

// ByUser keys requests by the logged-in user's ID (reqctx.UserID), in
// decimal. A request without a user can't be keyed: put it behind the
// session middleware's RequireUser, which refuses those first (the holds'
// limit, decided 2026-12-03).
func ByUser(r *http.Request) (string, bool) {
	id, ok := reqctx.UserID(r.Context())
	if !ok {
		return "", false
	}
	return strconv.FormatInt(id, 10), true
}

// ipKey is the IPv4 address itself, or the /64 network of an IPv6 one.
func ipKey(ip netip.Addr) string {
	if ip.Is4() {
		return ip.String()
	}
	prefix, err := ip.Prefix(64)
	if err != nil {
		return ip.String()
	}
	return prefix.String()
}

// RateLimit returns middleware that limits each client to rule, keyed by
// key. Every response carries the client's quota:
//
//	X-RateLimit-Limit: 600       the bucket size
//	X-RateLimit-Remaining: 594   requests left right now
//	X-RateLimit-Reset: 6         seconds until the bucket is full again
//
// Over the limit, the request is refused with 429, code "rate_limited" and
// a Retry-After header.
//
// Requests to exempt paths (health checks) are never limited.
//
// If the limiter fails, the request is let through and the failure logged:
// a broken limiter must not take the whole API down (fail open).
//
// It is for the per-action rules (signup, login); the per-client limit on
// every request is ClientLimit.
func RateLimit(limiter ratelimit.Limiter, rule ratelimit.Rule, key KeyFunc, exempt ...string) func(http.Handler) http.Handler {
	return limitBy(limiter, func(r *http.Request) (ratelimit.Rule, string, bool) {
		k, ok := key(r)
		return rule, k, ok
	}, exempt)
}

// ClientLimit returns middleware that limits every client, choosing the
// rule and key per request (tier 2, docs/api-design.md → Rate limits):
//
//   - logged in (a user ID in the context, see reqctx.UserID): rule user,
//     keyed by the user ID in decimal. Not also counted per IP: a whole
//     office behind one IP isn't one person.
//   - anonymous: rule anonymous, keyed ByIP (no IP known: let through).
//
// It must run after the session middleware, which puts the user in the
// context. Headers, the 429, exempt paths and failing open are those of
// RateLimit.
func ClientLimit(limiter ratelimit.Limiter, anonymous, user ratelimit.Rule, exempt ...string) func(http.Handler) http.Handler {
	return limitBy(limiter, func(r *http.Request) (ratelimit.Rule, string, bool) {
		if id, ok := reqctx.UserID(r.Context()); ok {
			return user, strconv.FormatInt(id, 10), true
		}
		k, ok := ByIP(r)
		return anonymous, k, ok
	}, exempt)
}

// limitBy is the body RateLimit and ClientLimit share: pick returns the
// rule and key for a request, or ok=false to let it through unlimited.
func limitBy(limiter ratelimit.Limiter, pick func(r *http.Request) (rule ratelimit.Rule, key string, ok bool), exempt []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slices.Contains(exempt, r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			rule, k, ok := pick(r)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}

			res, err := limiter.Allow(r.Context(), rule, k)
			if err != nil {
				logLimiterError(r, rule, err)
				next.ServeHTTP(w, r)
				return
			}

			h := w.Header()
			h.Set("X-RateLimit-Limit", strconv.Itoa(res.Limit))
			h.Set("X-RateLimit-Remaining", strconv.Itoa(res.Remaining))
			h.Set("X-RateLimit-Reset", strconv.Itoa(ceilSeconds(res.Reset, 0)))

			if !res.Allowed {
				reqctx.SetLimitRule(r.Context(), rule.Name)
				WriteRateLimited(w, r, res.RetryAfter)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// WriteRateLimited sends the refusal of a per-client or per-action limit:
// 429, code "rate_limited", and Retry-After. The limits here use it, and so
// does auth's per-user cap on session reads.
func WriteRateLimited(w http.ResponseWriter, r *http.Request, retryAfter time.Duration) {
	WriteError(w, r, apperr.TooManyRequests("rate_limited",
		"Too many requests. Please slow down and try again shortly.", retryAfter))
}

// ConcurrencyRuleName names the in-progress cap's refusals, as a rule's
// name names a rate limit's (the metrics' rule label): it has no Rule of
// its own.
const ConcurrencyRuleName = "concurrency"

// ConcurrencyLimit returns middleware that caps how many requests this
// server processes at the same time: at most maxInFlight; extra ones are
// turned away at once instead of queueing. This catches slow requests
// piling up (say, a struggling database), which a rate can't see. It runs
// early, before any lookup (docs/api-design.md "Rate limits"), so it bounds the work
// in progress, the session lookups included.
//
// Refused requests get 429 challenge_required (see GlobalLimit). Requests to
// exempt paths (health checks) are never limited.
func ConcurrencyLimit(maxInFlight int, exempt ...string) func(http.Handler) http.Handler {
	slots := make(chan struct{}, maxInFlight) // one token per request in progress

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slices.Contains(exempt, r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			// Take a slot without waiting; if none is free, the server is
			// already as busy as it should be.
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }() // give it back when the request ends
			default:
				reqctx.SetLimitRule(r.Context(), ConcurrencyRuleName)
				refuseChallenge(w, r, time.Second)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// GlobalLimit returns middleware that caps the requests this server admits
// per period across all clients (rule): it catches floods from many IPs
// that each stay under their own limit.
//
// It runs after ClientLimit (decided 2026-11-26, after review): a request
// a client's own limit refuses never takes a global token, so one client
// flooding the server is refused by its own limit without emptying the
// global bucket for everyone else. The global limit then counts admitted
// work only. A flood from many IPs, each under its own limit, still drains
// it: only edge protection (a CDN or WAF) stops that.
//
// Refused requests get 429 with code "challenge_required" and a
// Retry-After header. No X-RateLimit headers are sent, so the server's
// total capacity isn't advertised.
//
// TODO(CAPTCHA, Phase 4 with the frontend / waiting room): the frontend
// reacts to challenge_required by showing a CAPTCHA; the solved token is
// sent to a verify endpoint, which returns a short-lived signed pass.
// Requests carrying a valid pass skip this limit, so real fans keep going
// while bots stay blocked. Until then, challenge_required simply refuses.
//
// Requests to exempt paths (health checks) are never limited.
func GlobalLimit(limiter ratelimit.Limiter, rule ratelimit.Rule, exempt ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slices.Contains(exempt, r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}

			res, err := limiter.Allow(r.Context(), rule, "all")
			if err != nil {
				logLimiterError(r, rule, err)
			} else if !res.Allowed {
				reqctx.SetLimitRule(r.Context(), rule.Name)
				refuseChallenge(w, r, res.RetryAfter)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// logLimiterError logs a limiter failure; the request is let through
// either way (fail open). A request that ended by itself (the client went
// away, or its deadline passed) is not a limiter failure: nothing to report.
func logLimiterError(r *http.Request, rule ratelimit.Rule, err error) {
	if r.Context().Err() != nil {
		return
	}
	slog.ErrorContext(r.Context(), "rate limiter failed", "rule", rule.Name, "error", err)
}

// refuseChallenge sends the response of the global limit and the
// concurrency cap.
func refuseChallenge(w http.ResponseWriter, r *http.Request, retryAfter time.Duration) {
	WriteError(w, r, apperr.TooManyRequests("challenge_required",
		"The service is very busy right now. Please try again shortly.", retryAfter))
}
