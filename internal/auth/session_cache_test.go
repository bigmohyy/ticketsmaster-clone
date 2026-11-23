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
	if !strings.HasPrefix(key, "auth:session:v1:") || len(key) != len("auth:session:v1:")+64 {
		t.Errorf("key %q, want auth:session:v1: and the hash in hex", key)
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
// without asking Postgres. The session here is at its absolute limit
// (idle = absolute), so it can't slide: nothing but the cache's own expiry
// check stands between the expired entry and a logged-in request. (A
// session that could slide would be refused by the slide's Postgres call,
// which would hide a missing check.)
func TestCachedEntryPastItsExpiryIsNoSession(t *testing.T) {
	s, store, cache, clock, token, _ := newCachedTest(t, SessionLifetime{Idle: 2 * time.Hour, Absolute: 2 * time.Hour})
	_, _ = s.Lookup(ctx, token) // cached, expiring at t0+2h
	// Redis would drop the entry by itself at the expiry; keep it, as a
	// Redis whose clock runs behind, or a TTL rounded up, would.
	key := sessionCacheKey(hashToken(token))
	entry := cache.data[key]

	clock.t = t0.Add(2 * time.Hour)
	cache.data[key] = entry
	if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Errorf("err = %v, want ErrNoSession", err)
	}
	if store.count("get") != 1 || store.count("slide") != 0 {
		t.Errorf("Postgres was asked (%d reads, %d slides) about an entry the cache could answer",
			store.count("get"), store.count("slide"))
	}
}

// Made-up but well-formed tokens are never cached: there are endless
// numbers of them.
func TestUnknownTokensAreNotCached(t *testing.T) {
	s, _, cache, _, _, _ := newCachedTest(t, testLifetime)
	unknown, _ := newToken()

	if _, err := s.Lookup(ctx, unknown); !errors.Is(err, ErrNoSession) {
		t.Fatalf("err = %v, want ErrNoSession", err)
	}
	if _, ok := cache.data[sessionCacheKey(hashToken(unknown))]; ok {
		t.Error("an unknown token was cached")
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
		change     func(s *Sessions, clock *testClock, token string) error
		want       []string
		wantMarker bool
	}{
		"slide": {
			func(s *Sessions, clock *testClock, token string) error {
				clock.advance(2 * time.Hour)
				_, err := s.Lookup(ctx, token)
				return err
			},
			[]string{"cache.get", "store.slide", "cache.delete"}, false,
		},
		"logout": {
			func(s *Sessions, _ *testClock, token string) error { return s.Delete(ctx, token) },
			[]string{"store.delete", "cache.set"}, true,
		},
		"log out everywhere": {
			func(s *Sessions, _ *testClock, _ string) error { return s.DeleteAll(ctx, 42) },
			[]string{"store.deleteUser", "cache.set"}, true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, _, cache, clock, token, log := newCachedTest(t, testLifetime)
			_, _ = s.Lookup(ctx, token) // cached
			*log = nil

			if err := tt.change(s, clock, token); err != nil {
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
	for name, logout := range map[string]func(s *Sessions, token string){
		"logout":             func(s *Sessions, token string) { _ = s.Delete(ctx, token) },
		"log out everywhere": func(s *Sessions, _ string) { _ = s.DeleteAll(ctx, 42) },
	} {
		t.Run(name, func(t *testing.T) {
			s, store, _, _, token, _ := newCachedTest(t, testLifetime)
			store.afterGet = func() { logout(s, token) } // right after the read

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
	unknown, _ := newToken()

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

	if err := s.DeleteAll(ctx, 42); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(*log, "cache.setmany") {
		t.Fatalf("calls %v, want the markers in one SetMany", *log)
	}
	if cache.writeDeadline <= 0 || cache.writeDeadline > markDeletedTimeout {
		t.Errorf("the markers' write had %s left, want at most %s", cache.writeDeadline, markDeletedTimeout)
	}
}
