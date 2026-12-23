package auth

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeSessionCache is an in-memory SessionCache. getErr, setErr and delErr
// make it act like a Redis that fails. It records calls in log, shared
// with fakeStore, so tests can check the order of Postgres and Redis.
type fakeSessionCache struct {
	data                   map[string][]byte
	ttls                   map[string]time.Duration
	getErr, setErr, delErr error
	writeDeadline          time.Duration // time the last write's context had left
	log                    *[]string
}

func newFakeSessionCache(log *[]string) *fakeSessionCache {
	return &fakeSessionCache{data: map[string][]byte{}, ttls: map[string]time.Duration{}, log: log}
}

func (c *fakeSessionCache) Get(_ context.Context, key string) ([]byte, bool, error) {
	*c.log = append(*c.log, "cache.get")
	if c.getErr != nil {
		return nil, false, c.getErr
	}
	v, ok := c.data[key]
	return v, ok, nil
}

func (c *fakeSessionCache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	*c.log = append(*c.log, "cache.set")
	return c.store(ctx, map[string][]byte{key: value}, ttl)
}

func (c *fakeSessionCache) SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	*c.log = append(*c.log, "cache.setnx")
	if _, taken := c.data[key]; taken && c.setErr == nil && ctx.Err() == nil {
		return false, nil
	}
	if err := c.store(ctx, map[string][]byte{key: value}, ttl); err != nil {
		return false, err
	}
	return true, nil
}

func (c *fakeSessionCache) SetMany(ctx context.Context, values map[string][]byte, ttl time.Duration) error {
	*c.log = append(*c.log, "cache.setmany")
	return c.store(ctx, values, ttl)
}

// store writes values, or fails like Redis would: setErr, or a cancelled
// context (go-redis gives up on those).
func (c *fakeSessionCache) store(ctx context.Context, values map[string][]byte, ttl time.Duration) error {
	if deadline, ok := ctx.Deadline(); ok {
		c.writeDeadline = time.Until(deadline)
	}
	if c.setErr != nil {
		return c.setErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for k, v := range values {
		c.data[k], c.ttls[k] = v, ttl
	}
	return nil
}

// isMarker reports whether key holds the "deleted" marker.
func (c *fakeSessionCache) isMarker(key string) bool {
	return string(c.data[key]) == string(deletedMarker)
}

func (c *fakeSessionCache) Delete(ctx context.Context, keys ...string) error {
	*c.log = append(*c.log, "cache.delete")
	if c.delErr != nil {
		return c.delErr
	}
	if err := ctx.Err(); err != nil { // like go-redis with a cancelled context
		return err
	}
	for _, k := range keys {
		delete(c.data, k)
	}
	return nil
}

// newCachedTest returns Sessions with the fake cache in front of the fake
// store, a session for user 42, and the shared call log, emptied.
func newCachedTest(t *testing.T, lifetime SessionLifetime) (*Sessions, *fakeStore, *fakeSessionCache, *testClock, string, *[]string) {
	t.Helper()
	log := &[]string{}
	store := newFakeStore(log)
	cache := newFakeSessionCache(log)
	s, clock := newTestSessions(store, cache, lifetime)
	token := newFanSession(t, s, store)
	*log = nil
	return s, store, cache, clock, token, log
}

// Every request with a cookie looks its session up: Postgres once, then
// Redis until the entry expires.
func TestCachedLookupReadsPostgresOnceThenTheCache(t *testing.T) {
	s, store, cache, _, token, _ := newCachedTest(t, testLifetime)

	for range 3 {
		if got, err := s.Lookup(ctx, token); err != nil || got.UserID != 42 {
			t.Fatalf("Lookup = %+v, %v", got, err)
		}
	}
	if n := store.count("get"); n != 1 {
		t.Errorf("Postgres read %d times, want once", n)
	}
	key := sessionCacheKey(hashToken(token))
	if !strings.HasPrefix(key, "auth:session:v2:") || len(key) != len("auth:session:v2:")+64 {
		t.Errorf("key %q, want auth:session:v2: and the hash in hex", key)
	}
	if cache.ttls[key] != sessionCacheTTL {
		t.Errorf("cached for %s, want %s", cache.ttls[key], sessionCacheTTL)
	}
	if strings.Contains(string(cache.data[key]), token) {
		t.Error("the cache entry contains the token")
	}
}

// A session is never cached past its own expiry.
func TestCacheTTLIsCappedByTheSessionsExpiry(t *testing.T) {
	// idle = absolute: the session can't slide, so it really ends at t0+2h.
	s, _, cache, clock, token, _ := newCachedTest(t, SessionLifetime{Idle: 2 * time.Hour, Absolute: 2 * time.Hour})

	clock.t = t0.Add(2*time.Hour - 2*time.Minute)
	if _, err := s.Lookup(ctx, token); err != nil {
		t.Fatal(err)
	}
	if got := cache.ttls[sessionCacheKey(hashToken(token))]; got != 2*time.Minute {
		t.Errorf("cached for %s, want the 2 minutes the session has left", got)
	}
}

// An entry still in Redis but past the session's expiry is no session,
// without asking Postgres. Asked of the cache layer itself: through
// Lookup, the token's own expiry (idle = absolute here, so the same
// instant) or a slide's Postgres call would answer first and hide a
// missing check. The cache's check still matters for a session past its
// idle expiry but not its absolute one.
func TestCachedEntryPastItsExpiryIsNoSession(t *testing.T) {
	s, store, cache, _, token, _ := newCachedTest(t, SessionLifetime{Idle: 2 * time.Hour, Absolute: 2 * time.Hour})
	_, _ = s.Lookup(ctx, token) // cached, expiring at t0+2h
	// Redis would drop the entry by itself at the expiry; keep it, as a
	// Redis whose clock runs behind, or a TTL rounded up, would.
	key := sessionCacheKey(hashToken(token))
	entry := cache.data[key]

	cache.data[key] = entry
	if _, err := s.store.get(ctx, hashToken(token), 42, t0.Add(2*time.Hour)); !errors.Is(err, ErrNoSession) {
		t.Errorf("err = %v, want ErrNoSession", err)
	}
	if store.count("get") != 1 || store.count("slide") != 0 {
		t.Errorf("Postgres was asked (%d reads, %d slides) about an entry the cache could answer",
			store.count("get"), store.count("slide"))
	}
}

// A token this server didn't sign never reaches the cache or Postgres, so
// it can never be cached: there are endless numbers of made-up strings.
func TestUnsignedTokensNeverReachTheCache(t *testing.T) {
	s, _, cache, _, _, log := newCachedTest(t, testLifetime)
	madeUp := strings.Repeat("a", tokenLen)

	if _, err := s.Lookup(ctx, madeUp); !errors.Is(err, ErrNoSession) {
		t.Fatalf("err = %v, want ErrNoSession", err)
	}
	if len(*log) != 0 || len(cache.data) != 0 {
		t.Errorf("calls %v, cache %v; want neither Redis nor Postgres asked", *log, cache.data)
	}
}

// replayDead looks token up n times; every answer must be "no session".
// It returns how many of the lookups read Postgres.
func replayDead(t *testing.T, s *Sessions, store *fakeStore, token string, n int) int {
	t.Helper()
	before := store.count("get")
	for i := range n {
		if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
			t.Fatalf("replay %d: err = %v, want ErrNoSession", i+1, err)
		}
	}
	return store.count("get") - before
}

// A cache entry naming another user than the token is refused, never
// served (found in review, 2026-11-27): the cache is read by the token's
// hash alone, so Postgres's user_id filter doesn't cover it. It is logged
// at ERROR, without the token or its hash.
func TestLookupRefusesACachedSessionOfAnotherUser(t *testing.T) {
	logs := captureLogs(t)
	s, _, cache, _, token, _ := newCachedTest(t, testLifetime)
	if _, err := s.Lookup(ctx, token); err != nil { // fills the cache
		t.Fatal(err)
	}
	key := sessionCacheKey(hashToken(token))
	cached, ok := decodeCachedSession(cache.data[key], false)
	if !ok {
		t.Fatalf("the cache holds no session after a lookup: %q", cache.data[key])
	}
	cached.UserID++
	b, _ := json.Marshal(cached)
	cache.data[key] = b

	if got, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Fatalf("Lookup = user %d, %v; want ErrNoSession", got.UserID, err)
	}
	text := logs.String()
	if !strings.Contains(text, `level=ERROR msg="session doesn't match its signed token`) {
		t.Errorf("no ERROR line for the mismatch: %s", text)
	}
	if strings.Contains(text, token) || strings.Contains(text, hex.EncodeToString(hashToken(token))) {
		t.Errorf("log %q holds the token or its hash", text)
	}
}

// assertMarker checks that key holds the deleted marker, for 5 minutes.
func assertMarker(t *testing.T, cache *fakeSessionCache, key string) {
	t.Helper()
	if v := cache.data[key]; string(v) != deletedMarker || cache.ttls[key] != sessionCacheTTL {
		t.Errorf("cache[%s] = %q for %s, want the deleted marker for %s", key, v, cache.ttls[key], sessionCacheTTL)
	}
}

// The review's replay: a signed token that is dead (logged out, its
// logout marker since expired; or expired) replayed again and again reads
// Postgres once, then the "no session" marker answers, for 5 minutes.
// After the marker expires, one more read writes it again.
func TestDeadTokenReplayReadsPostgresOnce(t *testing.T) {
	cases := map[string]func(s *Sessions, cache *fakeSessionCache, clock *testClock, token string){
		"logged out, marker expired": func(s *Sessions, cache *fakeSessionCache, _ *testClock, token string) {
			if err := s.Delete(ctx, token); err != nil {
				t.Fatal(err)
			}
			delete(cache.data, sessionCacheKey(hashToken(token))) // the logout marker's 5 minutes are up
		},
		"expired": func(_ *Sessions, _ *fakeSessionCache, clock *testClock, _ string) {
			clock.advance(testLifetime.Idle + time.Minute)
		},
	}
	for name, kill := range cases {
		t.Run(name, func(t *testing.T) {
			s, store, cache, clock, token, _ := newCachedTest(t, testLifetime)
			kill(s, cache, clock, token)
			key := sessionCacheKey(hashToken(token))

			if reads := replayDead(t, s, store, token, 200); reads != 1 {
				t.Errorf("200 replays read Postgres %d times, want 1", reads)
			}
			assertMarker(t, cache, key)

			delete(cache.data, key) // the marker's 5 minutes are up
			if reads := replayDead(t, s, store, token, 50); reads != 1 {
				t.Errorf("after the marker expired: %d Postgres reads, want 1", reads)
			}
			assertMarker(t, cache, key)
		})
	}
}

// Only a definite "no session" is cached: a Postgres error writes nothing,
// so the next lookup asks Postgres again.
func TestPostgresErrorWritesNoMarker(t *testing.T) {
	s, store, cache, _, token, log := newCachedTest(t, testLifetime)
	store.getErr = errors.New("connection refused")

	if _, err := s.Lookup(ctx, token); err == nil || errors.Is(err, ErrNoSession) {
		t.Fatalf("err = %v, want the database error", err)
	}
	if slices.Contains(*log, "cache.setnx") || len(cache.data) != 0 {
		t.Errorf("calls %v, cache %v; want nothing written", *log, cache.data)
	}
}

// The "no session" marker never overwrites: an entry written while
// Postgres was being read (here, between the read and the fill) stays.
func TestNoSessionMarkerNeverOverwrites(t *testing.T) {
	s, store, cache, _, _, _ := newCachedTest(t, testLifetime)
	dead := unstoredToken(testTokens, 42)
	key := sessionCacheKey(hashToken(dead))
	store.afterGet = func() { cache.data[key] = []byte("written meanwhile") }

	if _, err := s.Lookup(ctx, dead); !errors.Is(err, ErrNoSession) {
		t.Fatalf("err = %v, want ErrNoSession", err)
	}
	if got := string(cache.data[key]); got != "written meanwhile" {
		t.Errorf("cache[key] = %q, want the entry written meanwhile, kept", got)
	}
}

// A valid session is cached as itself, never as a marker, and keeps
// working.
func TestValidSessionNeverGetsAMarker(t *testing.T) {
	s, _, cache, _, token, _ := newCachedTest(t, testLifetime)
	for range 3 {
		if got, err := s.Lookup(ctx, token); err != nil || got.UserID != 42 {
			t.Fatalf("Lookup = %+v, %v", got, err)
		}
	}
	if v := cache.data[sessionCacheKey(hashToken(token))]; string(v) == deletedMarker || len(v) == 0 {
		t.Errorf("cache entry %q, want the session", v)
	}
}

// With Redis down, a dead token is still refused, reading Postgres every
// time (as before the marker), with no error for the client and no write
// attempted to the Redis that just failed.
func TestDeadTokenWithTheCacheDown(t *testing.T) {
	captureLogs(t)
	s, store, cache, _, token, log := newCachedTest(t, testLifetime)
	if err := s.Delete(ctx, token); err != nil {
		t.Fatal(err)
	}
	cache.getErr = errors.New("redis: connection refused")
	*log = nil

	if reads := replayDead(t, s, store, token, 3); reads != 3 {
		t.Errorf("%d Postgres reads for 3 replays, want 3", reads)
	}
	if slices.Contains(*log, "cache.setnx") {
		t.Errorf("calls %v: a marker write was tried although the read had failed", *log)
	}
}

// A marker that can't be written (Redis refuses writes) costs only speed:
// the answer is still "no session", and the failure is logged.
func TestNoSessionMarkerWriteFails(t *testing.T) {
	logs := captureLogs(t)
	s, store, cache, _, _, _ := newCachedTest(t, testLifetime)
	dead := unstoredToken(testTokens, 42)
	cache.setErr = errors.New("redis: OOM")

	if reads := replayDead(t, s, store, dead, 2); reads != 2 {
		t.Errorf("%d Postgres reads, want 2 (no marker could be written)", reads)
	}
	if !strings.Contains(logs.String(), "session cache write failed") {
		t.Errorf("log %q, want the write failure", logs.String())
	}
}

// Redis down: every lookup reads Postgres, and nothing tries to write to
// the Redis that just failed.
func TestCachedLookupSurvivesTheCacheBeingDown(t *testing.T) {
	s, _, cache, _, token, log := newCachedTest(t, testLifetime)
	cache.getErr = errors.New("redis: connection refused")
	logs := captureLogs(t)

	if got, err := s.Lookup(ctx, token); err != nil || got.UserID != 42 {
		t.Fatalf("Lookup = %+v, %v; want the session from Postgres", got, err)
	}
	if want := []string{"cache.get", "store.get"}; !slices.Equal(*log, want) {
		t.Errorf("calls %v, want %v (no write after a failed read)", *log, want)
	}
	if out := logs.String(); !strings.Contains(out, "session cache read failed") || strings.Contains(out, "auth:session") {
		t.Errorf("want one warning without the key: %s", out)
	}

	// While Redis stays down, every request with a cookie fails the same
	// way: the warning is written once per 10 s, not once per request.
	for range 5 {
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(logs.String(), "session cache read failed"); n != 1 {
		t.Errorf("%d warnings for 6 failed reads within 10 s, want 1", n)
	}
}

func TestUnreadableCacheEntryFallsBackToPostgres(t *testing.T) {
	s, store, cache, _, token, _ := newCachedTest(t, testLifetime)
	key := sessionCacheKey(hashToken(token))
	cache.data[key] = []byte("{not json")

	if got, err := s.Lookup(ctx, token); err != nil || got.UserID != 42 {
		t.Fatalf("Lookup = %+v, %v", got, err)
	}
	if store.count("get") != 1 {
		t.Error("Postgres wasn't read")
	}
	var fixed Session
	if err := json.Unmarshal(cache.data[key], &fixed); err != nil || fixed.UserID != 42 {
		t.Errorf("the entry wasn't replaced with a good one: %s", cache.data[key])
	}
}

// Every change goes to Postgres first, then to the cache: never the other
// way round, or a lookup in between could cache the old state again. A
// slide empties the entry (the session stays valid); the deletes leave the
// "deleted" marker.
func TestChangesGoToPostgresFirstThenToTheCache(t *testing.T) {
	tests := map[string]struct {
		change     func(s *Sessions, store *fakeStore, clock *testClock, token string) error
		want       []string
		wantMarker bool
	}{
		"slide": {
			func(s *Sessions, _ *fakeStore, clock *testClock, token string) error {
				clock.advance(2 * time.Hour)
				_, err := s.Lookup(ctx, token)
				return err
			},
			[]string{"cache.get", "store.slide", "cache.delete"}, false,
		},
		"logout": {
			func(s *Sessions, _ *fakeStore, _ *testClock, token string) error { return s.Delete(ctx, token) },
			[]string{"store.delete", "cache.set"}, true,
		},
		"log out everywhere": {
			func(s *Sessions, store *fakeStore, _ *testClock, _ string) error {
				return logOutEverywhere(s, store, 42)
			},
			[]string{"store.deleteUser", "cache.set"}, true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, store, cache, clock, token, log := newCachedTest(t, testLifetime)
			_, _ = s.Lookup(ctx, token) // cached
			*log = nil

			if err := tt.change(s, store, clock, token); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(*log, tt.want) {
				t.Errorf("calls %v, want %v", *log, tt.want)
			}
			key := sessionCacheKey(hashToken(token))
			_, present := cache.data[key]
			switch {
			case tt.wantMarker && !cache.isMarker(key):
				t.Errorf("entry %q, want the deleted marker", cache.data[key])
			case !tt.wantMarker && present:
				t.Error("the cache entry is still there")
			}
		})
	}
}

// After a slide, the next lookup caches the new expiry.
func TestLookupAfterASlideCachesTheNewExpiry(t *testing.T) {
	s, _, cache, clock, token, _ := newCachedTest(t, testLifetime)
	_, _ = s.Lookup(ctx, token)
	clock.advance(2 * time.Hour)
	_, _ = s.Lookup(ctx, token) // slides, empties the entry

	if _, err := s.Lookup(ctx, token); err != nil {
		t.Fatal(err)
	}
	var cached Session
	_ = json.Unmarshal(cache.data[sessionCacheKey(hashToken(token))], &cached)
	if want := clock.t.Add(testLifetime.Idle); !cached.ExpiresAt.Equal(want) {
		t.Errorf("cached expiry %s, want the slid one %s", cached.ExpiresAt, want)
	}
}

// A logout whose cache update fails still succeeds (decided 2026-11-23):
// Postgres no longer has the session, and the entry expires within 5
// minutes.
func TestLogoutSucceedsWhenTheCacheUpdateFails(t *testing.T) {
	s, store, cache, _, token, _ := newCachedTest(t, testLifetime)
	cache.setErr = errors.New("redis: i/o timeout")
	logs := captureLogs(t)

	if err := s.Delete(ctx, token); err != nil {
		t.Errorf("Delete = %v, want success", err)
	}
	if len(store.sessions) != 0 {
		t.Error("the session is still in Postgres")
	}
	if !strings.Contains(logs.String(), "session cache update after a delete failed") {
		t.Errorf("no warning logged: %s", logs.String())
	}
}

// MarkDeleted is for the password change, after its transaction
// committed: several sessions at once, in one round trip.
func TestMarkDeletedMarksEverySession(t *testing.T) {
	s, store, cache, _, token, log := newCachedTest(t, testLifetime)
	other := newFanSession(t, s, store)
	_, _ = s.Lookup(ctx, token)
	_, _ = s.Lookup(ctx, other)
	*log = nil

	s.MarkDeleted(ctx, [][]byte{hashToken(token), hashToken(other)})
	if !slices.Equal(*log, []string{"cache.setmany"}) {
		t.Errorf("calls %v, want one SetMany", *log)
	}
	for _, tok := range []string{token, other} {
		if key := sessionCacheKey(hashToken(tok)); !cache.isMarker(key) || cache.ttls[key] != sessionCacheTTL {
			t.Errorf("entry %q for %s, want the marker for %s", cache.data[key], cache.ttls[key], sessionCacheTTL)
		}
	}

	noCache, _ := newTestSessions(newFakeStore(&[]string{}), nil, testLifetime)
	noCache.MarkDeleted(ctx, [][]byte{hashToken(token)}) // must not panic
}

// A failed cache write is only a miss next time: the lookup succeeds.
func TestCachedLookupSurvivesAFailedCacheWrite(t *testing.T) {
	s, _, cache, _, token, _ := newCachedTest(t, testLifetime)
	cache.setErr = errors.New("redis: OOM")
	logs := captureLogs(t)

	if got, err := s.Lookup(ctx, token); err != nil || got.UserID != 42 {
		t.Fatalf("Lookup = %+v, %v; want the session", got, err)
	}
	if !strings.Contains(logs.String(), "session cache write failed") {
		t.Errorf("no warning logged: %s", logs.String())
	}
}

// Entries that are valid JSON but not a session ("null", "{}", a zero user)
// are unreadable: the session is read from Postgres, never treated as
// expired, which would log the fan out.
func TestIncompleteCacheEntriesFallBackToPostgres(t *testing.T) {
	for name, entry := range map[string]string{
		"null":               `null`,
		"empty object":       `{}`,
		"no user":            `{"user_id":0,"expires_at":"2026-12-01T00:00:00Z","absolute_expires_at":"2026-12-20T00:00:00Z"}`,
		"no absolute expiry": `{"user_id":42,"expires_at":"2026-12-01T00:00:00Z"}`,
		"no expiry":          `{"user_id":42,"absolute_expires_at":"2026-12-20T00:00:00Z"}`,
	} {
		t.Run(name, func(t *testing.T) {
			s, store, cache, _, token, _ := newCachedTest(t, testLifetime)
			cache.data[sessionCacheKey(hashToken(token))] = []byte(entry)

			if got, err := s.Lookup(ctx, token); err != nil || got.UserID != 42 {
				t.Errorf("Lookup = %+v, %v; want the session from Postgres", got, err)
			}
			if store.count("get") != 1 {
				t.Error("Postgres wasn't asked")
			}
		})
	}
}

// A cached session whose row is gone (deleted by a logout whose cache
// update failed): the slide finds no row, the request is refused, and the
// stale entry is replaced by the marker.
func TestSlideFindingNoRowEndsTheCachedSession(t *testing.T) {
	s, store, cache, clock, token, _ := newCachedTest(t, testLifetime)
	_, _ = s.Lookup(ctx, token) // cached
	delete(store.sessions, hex.EncodeToString(hashToken(token)))

	clock.advance(2 * time.Hour) // due for a slide
	if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Errorf("err = %v, want ErrNoSession", err)
	}
	if !cache.isMarker(sessionCacheKey(hashToken(token))) {
		t.Error("the stale entry wasn't replaced by the marker")
	}
}

// A fan who closes the tab right after logout: the request's context is
// cancelled once Postgres has deleted the session. The marker must still
// be written.
func TestLogoutMarksTheCacheEvenIfTheRequestEnds(t *testing.T) {
	s, _, cache, _, token, _ := newCachedTest(t, testLifetime)
	_, _ = s.Lookup(ctx, token) // cached

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Delete(cancelled, token); err != nil {
		t.Fatal(err)
	}
	if !cache.isMarker(sessionCacheKey(hashToken(token))) {
		t.Error("the cached session survived because the request ended")
	}
}

// The race the marker closes (reproduced in review): a lookup misses the
// cache and reads the session from Postgres; a logout deletes it, in
// Postgres and in the cache; then the lookup fills the cache with its
// copy. That lookup started before the logout and may still finish, but
// its copy must not keep the deleted token working afterwards.
func TestLateCacheFillCannotUndoALogout(t *testing.T) {
	for name, logout := range map[string]func(s *Sessions, store *fakeStore, token string){
		"logout":             func(s *Sessions, _ *fakeStore, token string) { _ = s.Delete(ctx, token) },
		"log out everywhere": func(s *Sessions, store *fakeStore, _ string) { _ = logOutEverywhere(s, store, 42) },
	} {
		t.Run(name, func(t *testing.T) {
			s, store, _, _, token, _ := newCachedTest(t, testLifetime)
			store.afterGet = func() { logout(s, store, token) } // right after the read

			if _, err := s.Lookup(ctx, token); err != nil {
				t.Fatalf("the lookup that raced: %v", err)
			}
			if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
				t.Errorf("after the logout: %v, want ErrNoSession (the late copy must not be cached)", err)
			}
		})
	}
}

// A marker answers "no session" at once, without asking Postgres.
func TestDeletedMarkerAnswersWithoutPostgres(t *testing.T) {
	s, store, cache, _, token, _ := newCachedTest(t, testLifetime)
	cache.data[sessionCacheKey(hashToken(token))] = []byte(deletedMarker)

	if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Errorf("err = %v, want ErrNoSession", err)
	}
	if store.count("get") != 0 {
		t.Error("Postgres was asked")
	}
}

// A logout with a token that has no session writes nothing: made-up
// tokens must not fill the cache with markers.
func TestLogoutOfAnUnknownTokenWritesNoMarker(t *testing.T) {
	s, _, cache, _, _, log := newCachedTest(t, testLifetime)
	unknown := unstoredToken(testTokens, 42)

	if err := s.Delete(ctx, unknown); err != nil {
		t.Fatal(err)
	}
	if len(cache.data) != 0 || slices.Contains(*log, "cache.set") {
		t.Errorf("cache written: %v", *log)
	}
}

// Log out everywhere marks several sessions in one SetMany, whose own
// limit is the worker's 2 s; a fan is waiting, so the markers get 200 ms.
func TestMarkingDeletedHasAShortDeadline(t *testing.T) {
	s, store, cache, _, _, log := newCachedTest(t, testLifetime)
	newFanSession(t, s, store) // a second device
	*log = nil

	if err := logOutEverywhere(s, store, 42); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(*log, "cache.setmany") {
		t.Fatalf("calls %v, want the markers in one SetMany", *log)
	}
	if cache.writeDeadline <= 0 || cache.writeDeadline > markDeletedTimeout {
		t.Errorf("the markers' write had %s left, want at most %s", cache.writeDeadline, markDeletedTimeout)
	}
}
