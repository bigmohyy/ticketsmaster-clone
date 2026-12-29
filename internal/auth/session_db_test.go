package auth

// These tests run Sessions against the real Postgres (and the real Redis
// for the cache), each in a transaction that is rolled back. They skip
// unless DATABASE_URL (and REDIS_URL) are set.

import (
	"errors"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// testTx returns a transaction rolled back when the test ends.
func testTx(t *testing.T) pgx.Tx {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	pool, err := database.NewPool(ctx, url, database.DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	return tx
}

// createDBUser inserts a fan with password hash "stored-hash".
func createDBUser(t *testing.T, tx pgx.Tx) int64 {
	t.Helper()
	u, err := db.New(tx).CreateUser(ctx, db.CreateUserParams{
		Email:        "sessions-" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36) + "@test.invalid",
		PasswordHash: "stored-hash", FirstName: "Session", LastName: "Test",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	return u.UserID
}

// dbClock starts with nanoseconds, which Postgres can't store: Sessions
// must round to the microsecond, or the times it computes and the ones it
// reads back wouldn't match.
func dbClock() *testClock { return &testClock{t: t0.Add(123456789 * time.Nanosecond)} }

func TestSessionsAgainstPostgres(t *testing.T) {
	tx := testTx(t)
	userID := createDBUser(t, tx)
	repo := NewRepository(tx)
	clock := dbClock()
	s, err := NewSessions(repo, nil, testReadLimit(), testLifetime, testTokenSecret, clock.now)
	if err != nil {
		t.Fatal(err)
	}

	token, created, err := s.Create(ctx, userID, "stored-hash")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := s.Lookup(ctx, token)
	if err != nil || got != created {
		t.Fatalf("Lookup = %+v, %v; want exactly what Create returned, %+v", got, err, created)
	}

	// Two hours later the lookup slides the expiry, in Postgres.
	clock.advance(2 * time.Hour)
	got, err = s.Lookup(ctx, token)
	want := clock.t.Truncate(time.Microsecond).Add(testLifetime.Idle)
	if err != nil || !got.ExpiresAt.Equal(want) {
		t.Fatalf("after 2h: %+v, %v; want expires %s", got, err, want)
	}
	row, err := db.New(tx).GetSession(ctx, db.GetSessionParams{TokenHash: hashToken(token), UserID: userID, Now: clock.t})
	if err != nil || !row.ExpiresAt.Equal(want) {
		t.Errorf("Postgres has %s, %v; want %s", row.ExpiresAt, err, want)
	}

	// A login whose verified hash is no longer stored creates nothing.
	if _, _, err := s.Create(ctx, userID, "an outdated hash"); !errors.Is(err, errPasswordChanged) {
		t.Errorf("Create with an outdated hash: %v, want errPasswordChanged", err)
	}

	// A password change from this device ends the others.
	other, _, _ := s.Create(ctx, userID, "stored-hash")
	hashes, err := repo.DeleteOtherSessions(ctx, userID, hashToken(token))
	if err != nil || len(hashes) != 1 {
		t.Fatalf("DeleteOtherSessions = %d hashes, %v; want 1", len(hashes), err)
	}
	if _, err := s.Lookup(ctx, other); !errors.Is(err, ErrNoSession) {
		t.Errorf("the other device: %v, want ErrNoSession", err)
	}

	if err := s.Delete(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Errorf("after logout: %v, want ErrNoSession", err)
	}
}

// The whole path with the real Redis: the first lookup caches the session
// under its hash, for at most 5 minutes; logout removes the entry.
func TestSessionsWithTheRealRedisCache(t *testing.T) {
	tx := testTx(t)
	redisCache := realRedisCache(t)

	userID := createDBUser(t, tx)
	clock := dbClock()
	repo := NewRepository(tx)
	s, err := NewSessions(repo, redisCache, testReadLimit(), testLifetime, testTokenSecret, clock.now)
	if err != nil {
		t.Fatal(err)
	}
	giveRedisTime(s)
	token, created, err := s.Create(ctx, userID, "stored-hash")
	if err != nil {
		t.Fatal(err)
	}
	key := sessionCacheKey(hashToken(token))
	t.Cleanup(func() { _ = redisCache.Delete(ctx, key) }) // if the test fails midway

	if got, err := s.Lookup(ctx, token); err != nil || got != created {
		t.Fatalf("first Lookup = %+v, %v; want %+v", got, err, created)
	}
	left, found, err := redisCache.TTL(ctx, key)
	if err != nil || !found || left <= 0 || left > sessionCacheTTL {
		t.Fatalf("cache entry: found %v, %s left, %v; want cached for at most %s", found, left, err, sessionCacheTTL)
	}
	if got, err := s.Lookup(ctx, token); err != nil || got != created {
		t.Errorf("Lookup from the cache = %+v, %v; want %+v (times included)", got, err, created)
	}

	if err := s.Delete(ctx, token); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := redisCache.Get(ctx, key); string(v) != string(deletedMarker) {
		t.Errorf("cache entry after the logout %q, want the deleted marker", v)
	}
	if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Errorf("after logout: %v, want ErrNoSession", err)
	}

	// Log out everywhere: both devices' cache entries go too.
	phone, _, _ := s.Create(ctx, userID, "stored-hash")
	laptop, _, _ := s.Create(ctx, userID, "stored-hash")
	cacheEntries(t, s, redisCache, phone, laptop)
	if err := logOutEverywhere(s, repo, userID); err != nil {
		t.Fatal(err)
	}
	expectLoggedOut(t, s, redisCache, phone, laptop)

	// DeleteOtherSessions, then MarkDeleted with the hashes it returned.
	// (The password change ends every session now, decided 2026-11-28;
	// DeleteOtherSessions is kept for a later "log out my other devices".)
	keep, _, _ := s.Create(ctx, userID, "stored-hash")
	other, _, _ := s.Create(ctx, userID, "stored-hash")
	cacheEntries(t, s, redisCache, keep, other)
	hashes, err := repo.DeleteOtherSessions(ctx, userID, hashToken(keep))
	if err != nil || len(hashes) != 1 {
		t.Fatalf("DeleteOtherSessions = %d hashes, %v; want 1", len(hashes), err)
	}
	s.MarkDeleted(ctx, hashes)
	expectLoggedOut(t, s, redisCache, other)
	if _, err := s.Lookup(ctx, keep); err != nil {
		t.Errorf("the session that changed the password: %v, want still logged in", err)
	}
	_ = s.Delete(ctx, keep)
}

// cacheEntries looks each token up, so its session is cached, and checks
// that it is.
func cacheEntries(t *testing.T, s *Sessions, c *cache.Redis, tokens ...string) {
	t.Helper()
	for _, token := range tokens {
		key := sessionCacheKey(hashToken(token))
		t.Cleanup(func() { _ = c.Delete(ctx, key) })
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		if _, found, _ := c.Get(ctx, key); !found {
			t.Fatal("the session wasn't cached")
		}
	}
}

// expectLoggedOut checks that each token's session is gone: marked
// deleted in Redis, and gone from Postgres.
func expectLoggedOut(t *testing.T, s *Sessions, c *cache.Redis, tokens ...string) {
	t.Helper()
	for i, token := range tokens {
		if v, _, _ := c.Get(ctx, sessionCacheKey(hashToken(token))); string(v) != string(deletedMarker) {
			t.Errorf("token %d: cache entry %q, want the deleted marker", i+1, v)
		}
		if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
			t.Errorf("token %d: %v, want ErrNoSession", i+1, err)
		}
	}
}

// realRedisCache returns the cache Redis (skipped without REDIS_URL), its
// calls given testRedisCallTimeout: these tests check what the cache does,
// and under the whole suite at once a call can pass the programs' 200 ms
// (the lookups would then quietly use Postgres and a cache check fail for
// the wrong reason; the flaky tests' round, 2026-12-29).
func realRedisCache(t *testing.T) *cache.Redis {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set; skipping test that needs Redis")
	}
	redisCache, err := cache.NewRedis(url, cache.WithCallTimeout(testRedisCallTimeout))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { redisCache.Close() })
	if err := redisCache.Ping(ctx); err != nil {
		t.Fatalf("Redis: %v", err)
	}
	return redisCache
}

// testRedisCallTimeout is what each call to a real Redis gets in the
// tests that check behaviour, not speed: long enough for a machine running
// the whole suite under -race.
const testRedisCallTimeout = 2 * time.Second

// The review's replay against the real Redis and Postgres: a logged-out
// token whose logout marker has expired, replayed 200 times, reads Postgres
// once; the "no session" marker answers the rest, for 5 minutes.
func TestDeadTokenReplayWithTheRealRedis(t *testing.T) {
	tx := testTx(t)
	redisCache := realRedisCache(t)
	userID := createDBUser(t, tx)

	s, err := NewSessions(NewRepository(tx), nil, testReadLimit(), testLifetime, testTokenSecret, dbClock().now)
	if err != nil {
		t.Fatal(err)
	}
	postgres := &countingStore{sessionStore: NewRepository(tx)}
	cached := newCachedSessionStore(postgres, redisCache)
	s.store, s.markDeleted = cached, cached.markDeleted
	giveRedisTime(s)

	token, _, err := s.Create(ctx, userID, "stored-hash")
	if err != nil {
		t.Fatal(err)
	}
	key := sessionCacheKey(hashToken(token))
	t.Cleanup(func() { _ = redisCache.Delete(ctx, key) })
	if err := s.Delete(ctx, token); err != nil {
		t.Fatal(err)
	}
	if err := redisCache.Delete(ctx, key); err != nil { // the logout marker's 5 minutes are up
		t.Fatal(err)
	}

	for i := range 200 {
		if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
			t.Fatalf("replay %d: %v, want ErrNoSession", i+1, err)
		}
	}
	if postgres.gets != 1 {
		t.Errorf("200 replays read Postgres %d times, want 1", postgres.gets)
	}
	v, _, _ := redisCache.Get(ctx, key)
	left, found, _ := redisCache.TTL(ctx, key)
	if string(v) != deletedMarker || !found || left <= 0 || left > sessionCacheTTL {
		t.Errorf("cache entry %q with %s left, want the deleted marker for at most %s", v, left, sessionCacheTTL)
	}
}

// A row changed behind the token's back (its user, or its absolute
// expiry) is no session, against the real Postgres: what the token says is
// compared with the row Postgres returns, to the second.
func TestSessionNotMatchingItsTokenAgainstPostgres(t *testing.T) {
	changes := map[string]string{
		"another user":            "UPDATE sessions SET user_id = $2 WHERE token_hash = $1",
		"another absolute expiry": "UPDATE sessions SET absolute_expires_at = absolute_expires_at + interval '1 second' WHERE token_hash = $1 AND $2::bigint > 0",
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			captureLogs(t)
			tx := testTx(t)
			userID, otherID := createDBUser(t, tx), createDBUser(t, tx)
			s, err := NewSessions(NewRepository(tx), nil, testReadLimit(), testLifetime, testTokenSecret, dbClock().now)
			if err != nil {
				t.Fatal(err)
			}
			token, _, err := s.Create(ctx, userID, "stored-hash")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Lookup(ctx, token); err != nil {
				t.Fatalf("before the change: %v, want the session", err)
			}
			if _, err := tx.Exec(ctx, change, hashToken(token), otherID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
				t.Errorf("after the change: %v, want ErrNoSession", err)
			}
		})
	}
}

// giveRedisTime gives s's marker writes and slides the tests' Redis budget
// (testRedisCallTimeout) instead of the program's 200 ms and 500 ms: the
// bounds are the design, but under the full suite's load a real Redis
// call can take longer, and these tests check what is written, not how
// fast.
func giveRedisTime(s *Sessions) {
	s.slideTimeout = testRedisCallTimeout
	if cached, ok := s.store.(*cachedSessionStore); ok {
		cached.markTimeout = testRedisCallTimeout
	}
}
