// Package ratelimit decides whether an action may happen now, given how
// often it has happened recently, using a token bucket per key.
//
// It is shared by the HTTP middleware (limits by IP or user, known before
// the handler runs) and by services (limits whose key comes from the request
// body, such as an email address, or that only count failures, such as wrong
// passwords).
//
// # Token bucket
//
// Each key has a bucket that holds at most Rule.Limit tokens and refills
// steadily, Rule.Limit tokens every Rule.Per. Each counted action takes one
// token; with none left, the action is refused until one has refilled. This
// allows short bursts (up to Limit at once) while enforcing an average rate,
// and unlike "reset the counter every minute" there is no moment where the
// count resets all at once and allows a double burst.
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Rule describes one limit: at most Limit actions per Per, per key.
type Rule struct {
	// Name identifies the rule. It prefixes every key, so the same client
	// has separate buckets under different rules. It also appears in logs.
	Name  string
	Limit int           // bucket size, and how many tokens refill every Per
	Per   time.Duration // how long a completely empty bucket takes to refill
}

// String formats the rule the way ParseRule reads it, e.g. "600/1m0s".
func (r Rule) String() string {
	return fmt.Sprintf("%d/%s", r.Limit, r.Per)
}

// refillPerSecond is how many tokens come back each second.
func (r Rule) refillPerSecond() float64 {
	return float64(r.Limit) / r.Per.Seconds()
}

// validate reports whether the rule can be used.
func (r Rule) validate() error {
	if r.Name == "" {
		return errors.New("rate limit rule has no name")
	}
	if r.Limit < 1 || r.Per <= 0 {
		return fmt.Errorf("rate limit rule %q must allow at least 1 per positive duration, got %s", r.Name, r)
	}
	return nil
}

// ParseRule reads a rule written as "LIMIT/PERIOD", such as "600/1m",
// "5/15m" or "1000/s". PERIOD is a Go duration; a bare unit means one of it
// ("s" is "1s").
func ParseRule(name, s string) (Rule, error) {
	limitPart, perPart, ok := strings.Cut(strings.TrimSpace(s), "/")
	if !ok {
		return Rule{}, fmt.Errorf("must look like 600/1m, got %q", s)
	}
	limit, err := strconv.Atoi(strings.TrimSpace(limitPart))
	if err != nil {
		return Rule{}, fmt.Errorf("must look like 600/1m, got %q", s)
	}
	perPart = strings.TrimSpace(perPart)
	if perPart != "" && (perPart[0] < '0' || perPart[0] > '9') {
		perPart = "1" + perPart // "s" → "1s"
	}
	per, err := time.ParseDuration(perPart)
	if err != nil {
		return Rule{}, fmt.Errorf("must look like 600/1m, got %q", s)
	}

	r := Rule{Name: name, Limit: limit, Per: per}
	if err := r.validate(); err != nil {
		return Rule{}, err
	}
	return r, nil
}

// Result is the state of one key's bucket after a check. Its fields map
// directly onto the X-RateLimit-* and Retry-After response headers.
type Result struct {
	Allowed    bool
	Limit      int           // the bucket size
	Remaining  int           // whole tokens left
	Reset      time.Duration // until the bucket is full again
	RetryAfter time.Duration // until the next action is allowed (0 if allowed now)
}

// Limiter tracks buckets by key. Keys are scoped to the rule, so callers pass
// only their own part, e.g. an IP address or "4182:77" for a user and event.
//
// There are two ways to use it:
//
//	Count every attempt (holds, payments):
//	  Allow → if allowed, do the action; otherwise refuse.
//
//	Count only failures (wrong passwords, wrong presale codes):
//	  Peek → if not allowed, refuse without counting.
//	  Do the action. On failure call Allow (counts it); on success, Reset.
//
// Implementations: Memory (this process only), Redis (shared by every API
// instance), and Fallback (Redis, or Memory while Redis is unavailable).
type Limiter interface {
	// Allow counts one action and reports whether it is allowed.
	// A refused action is not counted.
	Allow(ctx context.Context, rule Rule, key string) (Result, error)

	// Peek reports whether an action would be allowed, without counting it.
	Peek(ctx context.Context, rule Rule, key string) (Result, error)

	// Reset forgets the key's history, giving it a full bucket.
	Reset(ctx context.Context, rule Rule, key string) error
}
