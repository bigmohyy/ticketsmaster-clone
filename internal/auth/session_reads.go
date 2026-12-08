package auth

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// SessionReadLimit caps how often one user's session tokens can make
// Postgres read a session (decided 2026-11-26, after review; keyed per user
// since the second review that day). The cache Redis normally answers
// almost every lookup: a session is cached for 5 minutes, and so is "no
// session". Without it (REDIS_URL unset, Redis down, or fills failing),
// every request with a signed cookie read Postgres before ClientLimit could
// refuse it, so one client replaying a token could make the database do a
// read for every request. Since the global rate runs after ClientLimit
// (2026-11-26), it doesn't bound them either: only the in-progress cap
// (RATE_LIMIT_GLOBAL_CONCURRENCY) and the pool would. The cap sits between the
// cache and Postgres, so it counts only the reads that reach Postgres:
//
//   - With the cache up, a token reads Postgres about once per 5 minutes
//     and never gets near the cap.
//   - Without it, each user gets at most Rule's reads, across all their
//     tokens. Past that, the request goes on as anonymous: public routes
//     (login and logout included) still work, and RequireUser answers 429
//     rate_limited on the protected ones (decided 2026-11-26, after review).
//
// It is keyed by the user ID the token carries (signed, so nobody can pick
// another user's without the secret), not by IP: a client replaying its
// own tokens can't use up the budget of fans behind the same IP (the
// neighbour lockout the removed failed-lookup limit had). Not by token
// either: one account can hold many tokens (every login without a cookie
// makes one, and they live 7 idle days), and a cap per token would give K
// tokens K times the budget. Per user, more budget takes more accounts, and
// signup is limited per IP.
//
// Accepted (docs/api-design.md 3.4, "Accepted risks of the per-user read
// cap"): anyone holding a token that was once a fan's, within its 30 days,
// can use up that fan's budget during a cache outage, and all the time
// when REDIS_URL is unset, even after a logout or a password change.
// They never get access; the fan keeps public pages, login and logout, but
// gets 429 on protected routes until the bucket refills or the cache is
// back. Answering anonymous rather than 429 on every route is what keeps
// such a fan able to log in and out (a global 429 locked them out).
type SessionReadLimit struct {
	// Limiter stores the buckets: the same one as the per-client limits
	// (redis-limits, with the memory fallback). Required.
	Limiter ratelimit.Limiter
	// Rule is the cap per user. main passes RATE_LIMIT_USER (decided): a
	// user's tokens can't cause more reads than the user may make requests,
	// so a fan never notices it. Its name is replaced by sessionReadsRule,
	// so the cap has its own buckets, apart from the user limit's.
	Rule ratelimit.Rule
}

// sessionReadsRule names the cap's buckets (and its log lines).
const sessionReadsRule = "session_reads"

// tooManyReadsError means a user is over the cap: LoadSession lets the
// request go on as anonymous, and RequireUser answers 429 with Retry-After
// from retryAfter. userID is the user whose bucket is empty, for the log
// (it comes from the signed token, and isn't secret).
type tooManyReadsError struct {
	userID     int64
	retryAfter time.Duration
}

func (e *tooManyReadsError) Error() string {
	return "auth: too many session reads for this user"
}

// readLimitedStore is a sessionStore that checks the cap before each read
// of next (the repository); everything else goes straight to next. Below
// the cache, so cache hits cost nothing.
type readLimitedStore struct {
	sessionStore
	limiter ratelimit.Limiter
	rule    ratelimit.Rule
	// failures logs limiter failures at most every 10 s.
	failures *logging.Throttled
}

func newReadLimitedStore(next sessionStore, limit SessionReadLimit) (*readLimitedStore, error) {
	if limit.Limiter == nil {
		return nil, errors.New("auth: the session read limit needs a limiter")
	}
	rule := limit.Rule
	rule.Name = sessionReadsRule
	if rule.Limit < 1 || rule.Per <= 0 {
		return nil, fmt.Errorf("auth: the session read limit must allow at least 1 per positive duration, got %s", rule)
	}
	return &readLimitedStore{sessionStore: next, limiter: limit.Limiter, rule: rule,
		failures: logging.NewThrottled(logging.ThrottleEvery, time.Now)}, nil
}

// get counts one read for userID, then reads the session from next. Over
// the cap, it returns *tooManyReadsError without reading. If the limiter
// fails, the read goes ahead (fail open, like every limit here) and the
// failure is logged; Fallback already answers from memory while
// redis-limits is down, so that is rare.
//
// If ctx has ended (the request's client left, or the lookup's 2 s ran
// out), it returns ctx's error without reading. Checked before Allow, so a
// request that has already ended costs the user nothing, and again after:
// one that ends while the limiter answers has spent a unit by then
// (accepted, decided 2026-11-26: a refund would need a new Limiter method
// for a loss of one unit per request cut off within that call).
//
// The key is the user ID in decimal (ratelimit:session_reads:v1:42), as
// ClientLimit's per-user key, but in the cap's own buckets. userID comes
// from a token whose tag Sessions.Lookup has checked.
func (l *readLimitedStore) get(ctx context.Context, tokenHash []byte, userID int64, now time.Time) (Session, error) {
	if err := ctx.Err(); err != nil {
		return Session{}, fmt.Errorf("session read limit: %w", err)
	}
	res, err := l.limiter.Allow(ctx, l.rule, strconv.FormatInt(userID, 10))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Session{}, fmt.Errorf("session read limit: %w", ctxErr)
	}
	switch {
	case err != nil:
		l.failures.Warn(ctx, "session read limiter failed; reading the session anyway", "error", err)
	case !res.Allowed:
		return Session{}, &tooManyReadsError{userID: userID, retryAfter: res.RetryAfter}
	}
	return l.sessionStore.get(ctx, tokenHash, userID, now)
}
