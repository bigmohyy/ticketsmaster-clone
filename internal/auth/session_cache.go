package auth

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// SessionCache stores bytes for a limited time. *cache.Redis implements it
// (the cache Redis, decided 2026-11-23: entries are pure cache, Postgres
// has the truth, so an evicted entry only costs one Postgres read).
type SessionCache interface {
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// SetNX stores value only if key doesn't exist yet (Redis SET NX).
	SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (stored bool, err error)
	// SetMany stores several keys in one round trip.
	SetMany(ctx context.Context, values map[string][]byte, ttl time.Duration) error
	Delete(ctx context.Context, keys ...string) error
}

// sessionCacheTTL is the longest a session stays cached (agreed), and how
// long a "deleted" marker stays.
const sessionCacheTTL = 5 * time.Minute

// deletedMarker is the cache value of a session that was deleted (logout,
// log out everywhere, password change). See cachedSessionStore. A const
// string, not a []byte variable, so no code can change it by accident.
const deletedMarker = "deleted"

// markDeletedTimeout bounds writing the markers. Logout and log out
// everywhere wait for it on a fan's request, so it gets the same short
// limit as a single cache call, also when several markers go in one
// SetMany (whose own limit, meant for the worker's bulk writes, is 2 s).
const markDeletedTimeout = 200 * time.Millisecond

// sessionCacheKey is e.g. "auth:session:v2:3f5a…" (the token's SHA-256 in
// hex). Bump the version if Session's fields change.
func sessionCacheKey(tokenHash []byte) string {
	return sessionCacheKeyPrefix + hex.EncodeToString(tokenHash)
}

// sessionCacheKeyPrefix and orgSessionCacheKeyPrefix start the cache keys
// of fan and organizer sessions: e.g. "auth:org-session:v1:3f5a…". Their
// own prefixes keep one kind's entry from ever answering for the other.
// The fan prefix is v2 since step 6 (Session gained org_id and role, and
// the decoder now refuses a fan entry carrying either): entries written by
// the old code are simply never read again and expire within 5 minutes.
const (
	sessionCacheKeyPrefix    = "auth:session:v2:"
	orgSessionCacheKeyPrefix = "auth:org-session:v1:"
)

// cachedSessionStore is a sessionStore that keeps valid sessions in a
// cache in front of another store (the repository): the decorator pattern,
// like catalog.CachedStore. Every request with a cookie looks its session
// up, so most of them never reach Postgres.
//
// The cache never makes a request fail (Redis stays optional): if it is
// down or holds something unreadable, the session is read from Postgres.
// Changes always go to Postgres first, then to the cache.
//
// Deleting leaves a marker, filling never overwrites (decided 2026-11-23).
// The race this closes: a lookup misses the cache and reads the session
// from Postgres; a logout deletes it, in Postgres and in the cache; then
// the lookup writes its copy into the cache, and the deleted token works
// until that copy expires. That matters most for "log out everywhere" and
// the password change, whose whole point is to cut someone off now. So:
//
//   - A delete writes deletedMarker over the entry (plain SET, which
//     overwrites a copy written just before), for sessionCacheTTL.
//   - A lookup fills the cache with SET NX, which never overwrites: a copy
//     arriving after the delete finds the marker and is dropped.
//   - A lookup that finds the marker answers ErrNoSession at once.
//
// The marker must outlive any lookup still holding a copy. A lookup's
// read, Postgres included, and its fill share one deadline (lookupTimeout,
// 2 s): a fill later than that fails with its context. So a copy can only
// arrive within 2 s of its read, far within the marker's 5 minutes.
//
// A slide, which keeps the session valid, still just removes the entry. A
// lookup that read the old expiry may fill it back right after; that only
// costs one more slide (see slide), never a session that should be gone.
//
// What is left: if writing the marker fails, or Redis evicts it under
// memory pressure (allkeys-lfu), the race reopens for that session, as it
// was before: a copy lives at most sessionCacheTTL.
type cachedSessionStore struct {
	next  sessionStore
	cache SessionCache
	// prefix starts every key: sessionCacheKeyPrefix or
	// orgSessionCacheKeyPrefix.
	prefix string
	// org is true for organizer sessions: an entry must then carry an
	// organization and a known role to be readable (decodeCachedSession).
	org bool
	// markTimeout bounds a marker write (markDeleted); zero means
	// markDeletedTimeout. Only tests change it: a loaded test machine can
	// take longer than 200 ms to dial Redis again.
	markTimeout time.Duration
	// readFailures and writeFailures log failed cache reads and writes at
	// most every 10 s: while Redis is down, every request with a cookie
	// fails the same way.
	readFailures, writeFailures *logging.Throttled
	// slideDeleteFailures and markerFailures do the same for the calls that
	// bypass the cache's breaker (decided 2026-12-08, after review): during
	// an outage each of them still tries Redis, and fails, on every slide,
	// logout and password change.
	slideDeleteFailures, markerFailures *logging.Throttled
}

func newCachedSessionStore(next sessionStore, c SessionCache) *cachedSessionStore {
	return newCachedSessionStoreFor(next, c, sessionCacheKeyPrefix)
}

func newCachedSessionStoreFor(next sessionStore, c SessionCache, prefix string) *cachedSessionStore {
	throttled := func() *logging.Throttled { return logging.NewThrottled(logging.ThrottleEvery, time.Now) }
	return &cachedSessionStore{next: next, cache: c, prefix: prefix, org: prefix == orgSessionCacheKeyPrefix, readFailures: throttled(), writeFailures: throttled(),
		slideDeleteFailures: throttled(), markerFailures: throttled()}
}

// key is tokenHash's cache key.
func (c *cachedSessionStore) key(tokenHash []byte) string {
	return c.prefix + hex.EncodeToString(tokenHash)
}

// get returns the cached session if there is one; else it reads it from
// next and caches it (if nothing is cached by then), for sessionCacheTTL
// or until it expires, whichever is sooner.
//
// "No session" is cached too (found in review, 2026-11-26): when next
// answers ErrNoSession, the deleted marker is written (SET NX, never over
// an existing entry) for sessionCacheTTL. Without it, one dead token
// (logged out more than 5 minutes ago, or expired, which never gets a
// marker) replayed as fast as possible read Postgres on every request:
// LoadSession runs before the per-client and global limits, so only the
// in-progress cap and the pool bounded it. With the marker, each dead
// token costs about one Postgres read per 5 minutes. Only signed tokens
// before their own absolute expiry get here (Sessions.Lookup refuses the
// others before any read), so
// markers can't pile up for made-up strings: only signup and login make
// tokens, and both are limited. A token can't turn valid later either: its
// session row exists before the token is ever sent to a browser, and an
// expired session never comes back. Only a definite "no session" is
// cached, never a Postgres error or the read cap's refusal (see
// SessionReadLimit).
//
// userID only passes through, to the read cap below.
func (c *cachedSessionStore) get(ctx context.Context, tokenHash []byte, userID int64, now time.Time) (Session, error) {
	key := c.key(tokenHash)
	b, found, err := c.cache.Get(ctx, key)
	readFailed := err != nil
	switch {
	case readFailed:
		// No key in the log, here or in err (cache.Redis leaves keys out of
		// its errors): it contains the token's hash.
		c.readFailures.Warn(ctx, "session cache read failed, using the database", "error", err)
	case found && string(b) == deletedMarker:
		return Session{}, ErrNoSession
	case found:
		if s, ok := decodeCachedSession(b, c.org); ok {
			if !s.ExpiresAt.After(now) {
				return Session{}, ErrNoSession
			}
			return s, nil
		}
		// Remove it, so the fill below (SET NX, which never overwrites) can
		// replace it. Before reading Postgres, not after: a logout from
		// here on writes its marker after this delete, and the fill then
		// leaves the marker alone.
		slog.WarnContext(ctx, "session cache entry unreadable, using the database")
		if err := c.cache.Delete(ctx, key); err != nil && !errors.Is(err, cache.ErrSkipped) {
			// A skipped delete isn't logged per call: the cache's breaker
			// reports the outage.
			slog.WarnContext(ctx, "session cache delete of an unreadable entry failed", "error", err)
		}
	}

	s, err := c.next.get(ctx, tokenHash, userID, now)
	// If the read just failed, Redis is most likely down: writing would
	// only make the request wait for another timeout.
	if errors.Is(err, ErrNoSession) && !readFailed {
		c.fill(ctx, key, []byte(deletedMarker), sessionCacheTTL)
	}
	if err != nil {
		return Session{}, err
	}
	if ttl := min(sessionCacheTTL, s.ExpiresAt.Sub(now)); !readFailed && ttl > 0 {
		if b, err := json.Marshal(s); err == nil {
			c.fill(ctx, key, b, ttl)
		}
	}
	return s, nil
}

// fill writes value under key unless the key already holds something
// (SET NX: never over a "deleted" marker, see above). A failed write is
// logged and ignored: Postgres has the truth, so it only costs speed.
func (c *cachedSessionStore) fill(ctx context.Context, key string, value []byte, ttl time.Duration) {
	if _, err := c.cache.SetNX(ctx, key, value, ttl); err != nil {
		c.writeFailures.Warn(ctx, "session cache write failed", "error", err)
	}
}

// decodeCachedSession reads a cache entry. Anything that isn't a complete
// session counts as unreadable, including valid JSON like "null" or "{}":
// those decode to a zero Session, which would otherwise read as "expired"
// and log the fan out, instead of falling back to Postgres. org says which
// kind the entry must be: an organizer session needs an organization and a
// known role (an entry without them would pass RequireOrganizer with no
// rights, or with a role the code doesn't know); a fan session has
// neither.
func decodeCachedSession(b []byte, org bool) (Session, bool) {
	var s Session
	if err := json.Unmarshal(b, &s); err != nil {
		return Session{}, false
	}
	if s.UserID <= 0 || s.ExpiresAt.IsZero() || s.AbsoluteExpiresAt.IsZero() {
		return Session{}, false
	}
	if org && (s.OrgID <= 0 || !ValidRole(s.Role)) {
		return Session{}, false
	}
	if !org && (s.OrgID != 0 || s.Role != "") {
		return Session{}, false
	}
	return s, true
}

// create only writes to next: the first lookup caches the new session.
func (c *cachedSessionStore) create(ctx context.Context, tokenHash []byte, userID int64, verifiedHash string,
	createdAt, expiresAt, absoluteExpiresAt time.Time) (bool, error) {
	return c.next.create(ctx, tokenHash, userID, verifiedHash, createdAt, expiresAt, absoluteExpiresAt)
}

// slide moves the expiry in next, then removes the cache entry, which
// still holds the old expiry: the next lookup caches the new one. If the
// session turns out to be gone (ErrNoSession), it is marked deleted.
//
// If the removal fails, the entry keeps the old expiry, so every request
// finds the session due and slides it again, one Postgres write each,
// until the entry expires: at most sessionCacheTTL (5 minutes). Bounded,
// and only while Redis fails deletes but answers reads. The same happens
// if a lookup that read the old expiry fills the cache right after the
// removal: one more slide.
func (c *cachedSessionStore) slide(ctx context.Context, tokenHash []byte, expiresAt, now time.Time) (time.Time, error) {
	got, err := c.next.slide(ctx, tokenHash, expiresAt, now)
	switch {
	case err == nil:
		key := c.key(tokenHash)
		// Past the cache's breaker (decided 2026-12-08): see markDeleted. So
		// during an outage a slide (once a day per session) waits up to the
		// call's 200 ms limit.
		if err := c.cache.Delete(cache.BypassBreaker(context.WithoutCancel(ctx)), key); err != nil {
			c.slideDeleteFailures.Warn(ctx, "session cache delete after a slide failed", "error", err)
		}
	case errors.Is(err, ErrNoSession):
		c.markDeleted(ctx, [][]byte{tokenHash})
	}
	return got, err
}

// delete removes the session from next, then marks it deleted in the
// cache. If next had no such session, nothing is written: a logout with a
// made-up token must not fill the cache with markers.
func (c *cachedSessionStore) delete(ctx context.Context, tokenHash []byte) (bool, error) {
	deleted, err := c.next.delete(ctx, tokenHash)
	if err != nil || !deleted {
		return deleted, err
	}
	c.markDeleted(ctx, [][]byte{tokenHash})
	return true, nil
}

// markDeleted writes deletedMarker for each session, overwriting whatever
// is cached, in one call. A failure is only logged (decided 2026-11-23):
// the change is already in Postgres, and an entry left behind expires
// within sessionCacheTTL. Failing the logout instead would leave the fan
// unsure whether they are logged out.
//
// It runs even if the request has ended: a fan who closes the tab right
// after clicking logout must not leave a cached session behind just
// because the request's context was cancelled between the Postgres delete
// and this write. It gets its own limit instead (markDeletedTimeout).
//
// It always goes to Redis, past the cache's breaker (decided 2026-12-08,
// after review: option A), as the delete after a slide does: skipped while
// the breaker is open, a marker would leave a cached copy of the deleted
// session behind, usable again once the breaker closes, for up to its 5
// minutes. Logouts are rare enough that waiting the 200 ms limit during an
// outage costs little. Its failures are logged at most every 10 s
// (markerFailures), with the count left out.
func (c *cachedSessionStore) markDeleted(ctx context.Context, hashes [][]byte) {
	if len(hashes) == 0 {
		return
	}
	timeout := c.markTimeout
	if timeout == 0 {
		timeout = markDeletedTimeout
	}
	ctx, cancel := context.WithTimeout(cache.BypassBreaker(context.WithoutCancel(ctx)), timeout)
	defer cancel()
	var err error
	if len(hashes) == 1 {
		err = c.cache.Set(ctx, c.key(hashes[0]), []byte(deletedMarker), sessionCacheTTL)
	} else {
		markers := make(map[string][]byte, len(hashes))
		for _, h := range hashes {
			markers[c.key(h)] = []byte(deletedMarker)
		}
		err = c.cache.SetMany(ctx, markers, sessionCacheTTL)
	}
	if err != nil {
		c.markerFailures.Warn(ctx, "session cache update after a delete failed; cached entries expire within the cache TTL",
			"sessions", len(hashes), "ttl", sessionCacheTTL.String(), "error", err)
	}
}
