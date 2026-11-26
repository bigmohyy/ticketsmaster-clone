package auth

import (
	"context"
	"encoding/hex"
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

// newCappedTest returns Sessions whose Postgres reads (the fake store) are
// capped at perToken a minute, with the fake cache in front when cached, a
// session for user 42, and the limiter, to look at its buckets.
func newCappedTest(t *testing.T, perToken int, cached bool) (*Sessions, *fakeStore, *fakeSessionCache, string, ratelimit.Limiter) {
	t.Helper()
	log := &[]string{}
	store := newFakeStore(log)
	limiter := ratelimit.NewMemory(100)
	limited, err := newReadLimitedStore(store, SessionReadLimit{Limiter: limiter, Rule: ratelimit.Rule{Limit: perToken, Per: time.Minute}})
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

// assertOverCap checks that err is the cap's refusal, with a Retry-After.
func assertOverCap(t *testing.T, err error) {
	t.Helper()
	var over *tooManyReadsError
	if !errors.As(err, &over) {
		t.Fatalf("err = %v, want *tooManyReadsError", err)
	}
	if over.retryAfter <= 0 || over.retryAfter > time.Minute {
		t.Errorf("retry after %s, want within the rule's minute", over.retryAfter)
	}
}

// The review's case: no cache Redis, one token replayed. Its first reads
// reach Postgres; past the cap it is refused without reading, while
// another fan's token is untouched (keyed by token, not IP).
func TestReadCapWithoutACache(t *testing.T) {
	s, store, _, token, _ := newCappedTest(t, 3, false)
	store.passwordHashes[7] = "h7"
	other, _, err := s.Create(ctx, 7, "h7")
	if err != nil {
		t.Fatal(err)
	}

	for i := range 3 {
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatalf("lookup %d: %v, want the session", i+1, err)
		}
	}
	_, err = s.Lookup(ctx, token)
	assertOverCap(t, err)
	if n := store.count("get"); n != 3 {
		t.Errorf("%d Postgres reads, want 3: a refused lookup must not read", n)
	}
	if got, err := s.Lookup(ctx, other); err != nil || got.UserID != 7 {
		t.Errorf("another token: %+v, %v; want its session", got, err)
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

// The cap sits below the cache: with Redis up, cache hits never count, so
// a fan's session and a dead token's marker answer forever at a cap of 1.
func TestReadCapCountsOnlyPostgresReads(t *testing.T) {
	s, store, _, token, _ := newCappedTest(t, 1, true)
	for i := range 100 {
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatalf("lookup %d: %v, want the session from the cache", i+1, err)
		}
	}

	dead, _ := s.tokens.newToken()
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
	key := hex.EncodeToString(hashToken(token))
	if _, err := limiter.Allow(ctx, ratelimit.Rule{Name: sessionReadsRule, Limit: 1, Per: time.Minute}, key); err != nil {
		t.Fatal(err) // the token's one read, used up
	}

	_, err := s.Lookup(ctx, token)
	assertOverCap(t, err)
	if v, ok := cache.data[sessionCacheKey(hashToken(token))]; ok {
		t.Errorf("cache holds %q after a refusal, want nothing", v)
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
