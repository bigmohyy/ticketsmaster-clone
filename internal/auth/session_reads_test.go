package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// testReadLimit is a cap no test reaches unless it means to, in its own
// memory limiter.
func testReadLimit() SessionReadLimit {
	return SessionReadLimit{Limiter: ratelimit.NewMemory(1000), Rule: ratelimit.Rule{Limit: 10_000, Per: time.Minute}}
}

// failingLimiter fails every call, like a limiter with no store left.
type failingLimiter struct{ ratelimit.Limiter }

func (failingLimiter) Allow(context.Context, ratelimit.Rule, string) (ratelimit.Result, error) {
	return ratelimit.Result{}, errors.New("limiter down")
}

// spyLimiter records every Allow as "rule:key", and runs during, if set,
// while answering (as a slow limiter would).
type spyLimiter struct {
	ratelimit.Limiter
	keys   []string
	during func()
}

func (s *spyLimiter) Allow(ctx context.Context, rule ratelimit.Rule, key string) (ratelimit.Result, error) {
	s.keys = append(s.keys, rule.Name+":"+key)
	if s.during != nil {
		s.during()
	}
	return s.Limiter.Allow(ctx, rule, key)
}

// newCappedTest returns Sessions whose Postgres reads (the fake store) are
// capped at perUser a minute, with the fake cache in front when cached, a
// session for user 42, and the limiter, to look at its calls.
func newCappedTest(t *testing.T, perUser int, cached bool) (*Sessions, *fakeStore, *fakeSessionCache, string, *spyLimiter) {
	t.Helper()
	log := &[]string{}
	store := newFakeStore(log)
	limiter := &spyLimiter{Limiter: ratelimit.NewMemory(100)}
	limited, err := newReadLimitedStore(store, SessionReadLimit{Limiter: limiter, Rule: ratelimit.Rule{Limit: perUser, Per: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	var cache *fakeSessionCache
	if cached {
		cache = newFakeSessionCache(log)
	}
	s, _ := newTestSessions(limited, cache, testLifetime)
	return s, store, cache, newFanSession(t, s, store), limiter
}

// assertOverCap checks that err is the cap's refusal, with a Retry-After
// and the user whose bucket is empty (all these tests use user 42's).
func assertOverCap(t *testing.T, err error) {
	t.Helper()
	var over *tooManyReadsError
	if !errors.As(err, &over) {
		t.Fatalf("err = %v, want *tooManyReadsError", err)
	}
	if over.userID != 42 {
		t.Errorf("refusal for user %d, want 42", over.userID)
	}
	if over.retryAfter <= 0 || over.retryAfter > time.Minute {
		t.Errorf("retry after %s, want within the rule's minute", over.retryAfter)
	}
}

// The review's case: no cache Redis, one account holding many tokens (a
// login without a cookie ends no other session). All of them share the
// user's budget: 10 tokens with a cap of 3 make 3 Postgres reads, then
// 429s. Another fan's tokens have their own budget.
func TestReadCapIsPerUser(t *testing.T) {
	s, store, _, first, limiter := newCappedTest(t, 3, false)
	tokens := []string{first}
	for range 9 {
		token, _, err := s.Create(ctx, 42, "h")
		if err != nil {
			t.Fatal(err)
		}
		tokens = append(tokens, token)
	}
	store.passwordHashes[7] = "h7"
	other, _, err := s.Create(ctx, 7, "h7")
	if err != nil {
		t.Fatal(err)
	}

	for i, token := range tokens {
		_, err := s.Lookup(ctx, token)
		if i < 3 && err != nil {
			t.Fatalf("token %d: %v, want the session", i+1, err)
		}
		if i >= 3 {
			assertOverCap(t, err)
		}
	}
	if n := store.count("get"); n != 3 {
		t.Errorf("%d Postgres reads for 10 tokens of one user, want 3", n)
	}
	if got, err := s.Lookup(ctx, other); err != nil || got.UserID != 7 {
		t.Errorf("another fan's token: %+v, %v; want their session", got, err)
	}
	if want := "session_reads:42"; limiter.keys[0] != want {
		t.Errorf("first bucket %q, want %q (the rule and the user ID in decimal)", limiter.keys[0], want)
	}
}

// A dead token is capped the same way: "no session" three times, then
// refused.
func TestReadCapForADeadTokenWithoutACache(t *testing.T) {
	s, store, _, token, _ := newCappedTest(t, 3, false)
	if err := s.Delete(ctx, token); err != nil {
		t.Fatal(err)
	}
	if reads := replayDead(t, s, store, token, 3); reads != 3 {
		t.Fatalf("%d Postgres reads, want 3", reads)
	}
	_, err := s.Lookup(ctx, token)
	assertOverCap(t, err)
}

// A token this server didn't sign never reaches the cap: it creates no
// bucket, so made-up cookies can't fill the limiter either.
func TestUnsignedTokensNeverReachTheReadCap(t *testing.T) {
	s, _, _, token, limiter := newCappedTest(t, 3, false)
	otherServers := unstoredToken(tokenSigner{key: []byte(strings.Repeat("o", minTokenSecret)), context: tokenTagContext}, 42)
	for _, madeUp := range []string{strings.Repeat("a", tokenLen), flipLastTagBit(t, s.tokens), otherServers, token[:tokenLen-1]} {
		if _, err := s.Lookup(ctx, madeUp); !errors.Is(err, ErrNoSession) {
			t.Errorf("err = %v, want ErrNoSession", err)
		}
	}
	if len(limiter.keys) != 0 {
		t.Errorf("limiter called for %v, want never", limiter.keys)
	}
}

// The cap sits below the cache: with Redis up, cache hits never count, so
// a fan's session and a dead token's marker answer forever at a cap of 1.
func TestReadCapCountsOnlyPostgresReads(t *testing.T) {
	s, store, _, token, _ := newCappedTest(t, 1, true)
	for i := range 100 {
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatalf("lookup %d: %v, want the session from the cache", i+1, err)
		}
	}

	dead := unstoredToken(s.tokens, 7) // another user: 42's one read is used up
	if reads := replayDead(t, s, store, dead, 100); reads != 1 {
		t.Errorf("%d Postgres reads for 100 replays of a dead token, want 1", reads)
	}
	if n := store.count("get"); n != 2 {
		t.Errorf("%d Postgres reads in all, want 2", n)
	}
}

// With the cache down, the cap is what bounds a replay.
func TestReadCapWithTheCacheDown(t *testing.T) {
	captureLogs(t)
	s, store, cache, token, _ := newCappedTest(t, 3, true)
	cache.getErr = errors.New("redis: connection refused")
	for i := range 3 {
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatalf("lookup %d: %v, want the session", i+1, err)
		}
	}
	_, err := s.Lookup(ctx, token)
	assertOverCap(t, err)
	if n := store.count("get"); n != 3 {
		t.Errorf("%d Postgres reads, want 3", n)
	}
}

// The cap's refusal is not "no session": it never writes the marker, which
// would log a fan out for 5 minutes over a limit.
func TestReadCapRefusalWritesNoMarker(t *testing.T) {
	s, _, cache, token, limiter := newCappedTest(t, 1, true)
	if _, err := limiter.Allow(ctx, ratelimit.Rule{Name: sessionReadsRule, Limit: 1, Per: time.Minute}, "42"); err != nil {
		t.Fatal(err) // the user's one read, used up
	}

	_, err := s.Lookup(ctx, token)
	assertOverCap(t, err)
	if v, ok := cache.data[sessionCacheKey(hashToken(token))]; ok {
		t.Errorf("cache holds %q after a refusal, want nothing", v)
	}
}

// A request that has already ended costs nothing: no bucket is touched
// and nothing is read (checked before Allow, decided 2026-11-26).
func TestReadCapSkipsAnEndedRequest(t *testing.T) {
	s, store, _, token, limiter := newCappedTest(t, 3, false)
	ended, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := s.Lookup(ended, token); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if len(limiter.keys) != 0 || store.count("get") != 0 {
		t.Errorf("limiter %v, %d Postgres reads; want neither", limiter.keys, store.count("get"))
	}
}

// A request that ends while the limiter answers reads nothing: the lookup
// returns the context's error, neither a session nor "no session".
func TestReadCapStopsWhenTheRequestEnds(t *testing.T) {
	s, store, _, token, limiter := newCappedTest(t, 3, false)
	reqCtx, cancel := context.WithCancel(ctx)
	limiter.during = cancel

	_, err := s.Lookup(reqCtx, token)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if n := store.count("get"); n != 0 {
		t.Errorf("%d Postgres reads after the request ended, want 0", n)
	}
}

// A failing limiter doesn't stop lookups (fail open, like every limit),
// and is logged once per 10 s, never with the token.
func TestReadLimiterFailureFailsOpen(t *testing.T) {
	logs := captureLogs(t)
	store := newFakeStore(&[]string{})
	limited, err := newReadLimitedStore(store, SessionReadLimit{Limiter: failingLimiter{}, Rule: ratelimit.Rule{Limit: 1, Per: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := newTestSessions(limited, nil, testLifetime)
	token := newFanSession(t, s, store)

	for i := range 3 {
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatalf("lookup %d: %v, want the session", i+1, err)
		}
	}
	text := logs.String()
	if n := strings.Count(text, "session read limiter failed"); n != 1 || strings.Contains(text, token) {
		t.Errorf("log %q, want one warning within 10 s, without the token", text)
	}
}

// NewSessions needs a usable cap, and gives it its own rule name, so its
// buckets never mix with the per-user limit's (main passes that rule).
func TestNewSessionsNeedsAReadLimit(t *testing.T) {
	cases := map[string]SessionReadLimit{
		"no limiter": {Rule: ratelimit.Rule{Limit: 10, Per: time.Minute}},
		"no limit":   {Limiter: ratelimit.NewMemory(1), Rule: ratelimit.Rule{Limit: 0, Per: time.Minute}},
		"no period":  {Limiter: ratelimit.NewMemory(1), Rule: ratelimit.Rule{Limit: 10}},
	}
	for name, reads := range cases {
		if _, err := NewSessions(NewRepository(nil), nil, reads, testLifetime, testTokenSecret, time.Now); err == nil {
			t.Errorf("%s: no error, want the read limit refused", name)
		}
	}

	userRule := ratelimit.Rule{Name: "client_user", Limit: 1200, Per: time.Minute}
	s, err := NewSessions(NewRepository(nil), nil, SessionReadLimit{Limiter: ratelimit.NewMemory(1), Rule: userRule}, testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	limited, ok := s.store.(*readLimitedStore)
	if !ok {
		t.Fatalf("store %T, want the read cap in front of the repository", s.store)
	}
	if want := (ratelimit.Rule{Name: sessionReadsRule, Limit: 1200, Per: time.Minute}); limited.rule != want {
		t.Errorf("rule %+v, want %+v", limited.rule, want)
	}

	// With a cache, the cap is behind it.
	s, err = NewSessions(NewRepository(nil), newFakeSessionCache(&[]string{}), testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if cached, ok := s.store.(*cachedSessionStore); !ok {
		t.Errorf("store %T, want the cache in front", s.store)
	} else if _, ok := cached.next.(*readLimitedStore); !ok {
		t.Errorf("behind the cache: %T, want the read cap", cached.next)
	}
}
