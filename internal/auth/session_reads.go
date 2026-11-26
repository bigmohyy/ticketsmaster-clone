package auth

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// SessionReadLimit caps how often one token can make Postgres read its
// session (decided 2026-11-26, after review). The cache Redis normally
// answers almost every lookup: a session is cached for 5 minutes, and so is
// "no session". Without it (REDIS_URL unset, or Redis down), every request
// with a signed cookie read Postgres before ClientLimit could refuse it, so
// one client replaying one token could make the database do a read for
// every request up to the global limit. The cap sits between the cache and
// Postgres, so it counts only the reads that reach Postgres:
//
//   - With the cache up, a token reads Postgres about once per 5 minutes
//     and never gets near the cap.
//   - With it down, each token gets at most Rule's reads; past that,
//     LoadSession answers 429 rate_limited.
//
// It is keyed by token, not IP, so a client replaying its own token can't
// use up the budget of fans behind the same IP (the neighbour lockout the
// removed failed-lookup limit had). Holding more tokens multiplies it, but
// only signup and login make tokens, and both are limited.
type SessionReadLimit struct {
	// Limiter stores the buckets: the same one as the per-client limits
	// (redis-limits, with the memory fallback). Required.
	Limiter ratelimit.Limiter
	// Rule is the cap per token. main passes RATE_LIMIT_USER (decided): a
	// token can't cause more reads than its user may make requests, so a fan
	// never notices it. Its name is replaced by sessionReadsRule, so the
	// cap has its own buckets, apart from the user limit's.
	Rule ratelimit.Rule
}

// sessionReadsRule names the cap's buckets (and its log lines).
const sessionReadsRule = "session_reads"

// tooManyReadsError means a token is over its cap: LoadSession answers 429,
// with Retry-After from retryAfter.
type tooManyReadsError struct {
	retryAfter time.Duration
}

func (e *tooManyReadsError) Error() string {
	return "auth: too many session reads for this token"
}

// readLimitedStore is a sessionStore that checks the cap before each read
// of next (the repository); everything else goes straight to next. Below
// the cache, so cache hits cost nothing.
type readLimitedStore struct {
	sessionStore
	limiter ratelimit.Limiter
	rule    ratelimit.Rule
	// failures logs limiter failures at most every 10 s.
	failures *throttledLog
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
		failures: newThrottledLog(throttledLogEvery)}, nil
}

// get counts one read for the token, then reads it from next. Over the cap,
// it returns *tooManyReadsError without reading. If the limiter fails, the
// read goes ahead (fail open, like every limit here) and the failure is
// logged; Fallback already answers from memory while redis-limits is down,
// so that is rare.
//
// The key is the token's hash in hex, as in the cache's keys: never the
// token, and nothing a reader of redis-limits could log in with.
func (l *readLimitedStore) get(ctx context.Context, tokenHash []byte, now time.Time) (Session, error) {
	res, err := l.limiter.Allow(ctx, l.rule, hex.EncodeToString(tokenHash))
	switch {
	case err != nil:
		if ctx.Err() == nil { // not just the request ending
			l.failures.warn(ctx, "session read limiter failed; reading the session anyway", "error", err)
		}
	case !res.Allowed:
		return Session{}, &tooManyReadsError{retryAfter: res.RetryAfter}
	}
	return l.sessionStore.get(ctx, tokenHash, now)
}
