package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// A session is what login creates: the cookie holds a random token, and
// the server keeps only the token's SHA-256 hash with the user and expiry
// (docs/api-design.md → "Step 3 design" 3.2 and 3.3). Three layers:
//
//   - Repository: the sessions table (Postgres, the truth).
//   - cachedSessionStore: the same methods, with Redis in front of the
//     lookups (session_cache.go): the decorator pattern, like
//     catalog.CachedStore.
//   - Sessions: the rules (tokens, lifetimes, when to slide), on either.

// ErrNoSession means a token doesn't lead to a valid session: unknown,
// malformed, expired or deleted. The middleware treats them all alike.
var ErrNoSession = errors.New("auth: no valid session")

// errPasswordChanged means CreateSession found a different password hash
// than the one the login verified: the password changed meanwhile, and the
// login answers 401 (see CreateSession in db/queries/auth.sql).
var errPasswordChanged = errors.New("auth: password changed during login")

// Session is a valid session: whose it is, and until when.
type Session struct {
	UserID int64 `json:"user_id"`
	// ExpiresAt is when it stops working unless activity extends it.
	ExpiresAt time.Time `json:"expires_at"`
	// AbsoluteExpiresAt is the hard limit, which never moves.
	AbsoluteExpiresAt time.Time `json:"absolute_expires_at"`
}

// A session token is 32 random bytes (256 bits, far beyond guessing)
// followed by a 16-byte tag: an HMAC of the random part with the server's
// SESSION_TOKEN_SECRET. 48 bytes, 64 characters in base64url.
//
// The tag is not what makes a token hard to guess: the random part does
// that. It lets the server tell a token it issued from a made-up one with
// one HMAC, before any Redis or Postgres read (decided 2026-11-26, build
// step 6). Without it, a made-up cookie and a valid one whose session
// isn't cached look the same until Postgres answers, so the only defence
// against floods of made-up cookies was a per-IP limit on failed lookups,
// and that let anyone on a shared IP (campus, office, carrier NAT) get every
// logged-in fan behind it refused (found in review). With the tag, made-up
// cookies cost nothing and no such limit exists. Dead real tokens (expired,
// logged out) still reach a lookup, but only signup and login make real
// tokens, and both are limited; the cache then remembers "no session" for
// 5 minutes, and SessionReadLimit caps each token's Postgres reads.
const (
	tokenRandomBytes = 32
	tokenTagBytes    = 16
	tokenBytes       = tokenRandomBytes + tokenTagBytes
	// minTokenSecret is the shortest SESSION_TOKEN_SECRET accepted.
	minTokenSecret = 32
)

// tokenLen is a token's length as text: 48 bytes in base64url without
// padding.
var tokenLen = base64.RawURLEncoding.EncodedLen(tokenBytes) // 64

// tokenTagContext is mixed into every tag, so the secret's tags can't be
// mistaken for an HMAC made for any other purpose. Bump the version to
// change the token format.
const tokenTagContext = "ticketsmaster session token v1:"

// tokenSigner makes and checks session tokens with the server's secret.
type tokenSigner struct {
	key []byte
}

func newTokenSigner(key []byte) (tokenSigner, error) {
	if len(key) < minTokenSecret {
		return tokenSigner{}, fmt.Errorf("auth: the session token secret must be at least %d bytes", minTokenSecret)
	}
	return tokenSigner{key: key}, nil
}

// newToken returns a new token, for the cookie, and its hash, for the
// database. The token itself is never stored.
func (t tokenSigner) newToken() (token string, hash []byte) {
	b := make([]byte, tokenBytes)
	_, _ = rand.Read(b[:tokenRandomBytes]) // never fails (crypto/rand, Go 1.24+)
	copy(b[tokenRandomBytes:], t.tag(b[:tokenRandomBytes]))
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token)
}

// tag is the first tokenTagBytes of HMAC-SHA256(secret, context + random).
func (t tokenSigner) tag(random []byte) []byte {
	mac := hmac.New(sha256.New, t.key)
	mac.Write([]byte(tokenTagContext))
	mac.Write(random)
	return mac.Sum(nil)[:tokenTagBytes]
}

// authentic reports whether token is one this server could have issued:
// the right length, strict base64url, and a tag that matches (compared in
// constant time). Anything else is refused before any lookup, so made-up
// cookies cost us one HMAC.
func (t tokenSigner) authentic(token string) bool {
	if len(token) != tokenLen {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(b) != tokenBytes {
		return false
	}
	return hmac.Equal(b[tokenRandomBytes:], t.tag(b[:tokenRandomBytes]))
}

// hashToken is the SHA-256 of a token. A plain hash is enough here, unlike
// passwords: the token holds 256 random bits, so there is nothing to guess.
func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// sessionStore is what Sessions needs to keep sessions. Repository
// implements it, and so does cachedSessionStore, which wraps it.
type sessionStore interface {
	// create stores a session if verifiedHash is still the user's password
	// hash; created is false if it isn't.
	create(ctx context.Context, tokenHash []byte, userID int64, verifiedHash string,
		createdAt, expiresAt, absoluteExpiresAt time.Time) (created bool, err error)
	// get returns the session valid at now, or ErrNoSession.
	get(ctx context.Context, tokenHash []byte, now time.Time) (Session, error)
	// slide moves the expiry to expiresAt, capped at the absolute limit,
	// and returns the new one; ErrNoSession if it is no longer valid.
	slide(ctx context.Context, tokenHash []byte, expiresAt, now time.Time) (time.Time, error)
	// delete removes one session and reports whether there was one;
	// deleting a missing one is not an error.
	delete(ctx context.Context, tokenHash []byte) (deleted bool, err error)
	// deleteUser removes all of a user's sessions and returns their hashes.
	deleteUser(ctx context.Context, userID int64) ([][]byte, error)
}

func (r *Repository) create(ctx context.Context, tokenHash []byte, userID int64, verifiedHash string,
	createdAt, expiresAt, absoluteExpiresAt time.Time) (bool, error) {
	n, err := r.q.CreateSession(ctx, db.CreateSessionParams{
		TokenHash: tokenHash, UserID: userID, VerifiedHash: verifiedHash,
		CreatedAt: createdAt, ExpiresAt: expiresAt, AbsoluteExpiresAt: absoluteExpiresAt,
	})
	if err != nil {
		return false, fmt.Errorf("create session: %w", err)
	}
	return n == 1, nil
}

func (r *Repository) get(ctx context.Context, tokenHash []byte, now time.Time) (Session, error) {
	row, err := r.q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, fmt.Errorf("get session: %w", err)
	}
	// pgx returns times in the machine's time zone; Sessions works in UTC
	// (see Sessions.clock). The same instant, but one form everywhere.
	return Session{UserID: row.UserID, ExpiresAt: row.ExpiresAt.UTC(), AbsoluteExpiresAt: row.AbsoluteExpiresAt.UTC()}, nil
}

func (r *Repository) slide(ctx context.Context, tokenHash []byte, expiresAt, now time.Time) (time.Time, error) {
	got, err := r.q.SlideSession(ctx, db.SlideSessionParams{TokenHash: tokenHash, ExpiresAt: expiresAt, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrNoSession
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("slide session: %w", err)
	}
	return got.UTC(), nil
}

func (r *Repository) delete(ctx context.Context, tokenHash []byte) (bool, error) {
	n, err := r.q.DeleteSession(ctx, tokenHash)
	if err != nil {
		return false, fmt.Errorf("delete session: %w", err)
	}
	return n == 1, nil
}

func (r *Repository) deleteUser(ctx context.Context, userID int64) ([][]byte, error) {
	hashes, err := r.q.DeleteUserSessions(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("delete user sessions: %w", err)
	}
	return hashes, nil
}

// DeleteOtherSessions removes all of a user's sessions except the one
// whose token hashes to keepHash, and returns their hashes. It takes the
// hash, not the token: the plain token never reaches the data layer. It is
// for the password change, inside its transaction: after
// UpdateUserPasswordHash, in one READ COMMITTED transaction (see "Password
// change order" in docs/api-design.md 3.5). The caller then passes the
// hashes to Sessions.MarkDeleted, after the commit.
func (r *Repository) DeleteOtherSessions(ctx context.Context, userID int64, keepHash []byte) ([][]byte, error) {
	hashes, err := r.q.DeleteOtherUserSessions(ctx, db.DeleteOtherUserSessionsParams{
		UserID: userID, Keep: keepHash,
	})
	if err != nil {
		return nil, fmt.Errorf("delete other sessions: %w", err)
	}
	return hashes, nil
}

// SessionLifetime is how long sessions last (SESSION_IDLE_TIMEOUT and
// SESSION_ABSOLUTE_TIMEOUT).
type SessionLifetime struct {
	// Idle is how long a session lasts without activity.
	Idle time.Duration
	// Absolute is how long it lasts at most, active or not.
	Absolute time.Duration
}

// slideEvery is how often activity may push a session's expiry forward:
// at most one database write per session per hour, not one per request.
const slideEvery = time.Hour

// slideTimeout bounds the slide's database write. A slide is housekeeping:
// if Postgres is down, the request goes on without it (see Lookup), and it
// must not first wait for the pool's 5 s connect timeout. Without this,
// about an hour into a database outage nearly every logged-in request
// would be due to slide and take 5 s, even those served from Redis.
const slideTimeout = 500 * time.Millisecond

// lookupTimeout bounds finding a session: the cache read, the Postgres
// read on a miss, and the cache fill after it. The lookup runs before the
// request's own timeout middleware (docs/api-design.md 3.4), so without
// it, a stuck database would hold every request that carries a cookie.
// It also bounds how late a fill can come after its Postgres read, which
// the cache's "deleted" markers rely on (see cachedSessionStore).
const lookupTimeout = 2 * time.Second

// Sessions creates, finds and ends sessions. Its store is the repository,
// or the repository behind the Redis cache.
type Sessions struct {
	store       sessionStore
	markDeleted func(ctx context.Context, hashes [][]byte) // nil without a cache
	lifetime    SessionLifetime
	tokens      tokenSigner
	now         func() time.Time
	// slideFailures logs failed slides at most every 10 s: with Postgres
	// down and Redis up, every request due for a slide fails alike.
	slideFailures *throttledLog
}

// NewSessions returns sessions kept in repo, and cached in cache when it
// isn't nil. reads caps each token's Postgres reads (see SessionReadLimit;
// required). tokenSecret signs the tokens (SESSION_TOKEN_SECRET, at least
// 32 bytes; changing it logs every fan out). now is the clock (time.Now,
// or a fake in tests).
//
// Without Redis, pass a nil interface, never a nil *cache.Redis: an
// interface holding a nil pointer is not nil, and the first lookup would
// call Get on nil (the same trap as the optional pingers in main).
func NewSessions(repo *Repository, cache SessionCache, reads SessionReadLimit, lifetime SessionLifetime,
	tokenSecret []byte, now func() time.Time) (*Sessions, error) {
	if lifetime.Idle <= slideEvery || lifetime.Absolute < lifetime.Idle {
		// With an idle timeout of an hour or less, sliding (at most once an
		// hour) would never happen in time.
		return nil, fmt.Errorf("session lifetime: idle %s must be over %s and at most absolute %s",
			lifetime.Idle, slideEvery, lifetime.Absolute)
	}
	tokens, err := newTokenSigner(tokenSecret)
	if err != nil {
		return nil, err
	}
	// Postgres, behind the read cap, behind the cache: cache hits never
	// count against the cap.
	limited, err := newReadLimitedStore(repo, reads)
	if err != nil {
		return nil, err
	}
	s := &Sessions{store: limited, lifetime: lifetime, tokens: tokens, now: now, slideFailures: newThrottledLog(throttledLogEvery)}
	if cache != nil {
		cached := newCachedSessionStore(limited, cache)
		s.store, s.markDeleted = cached, cached.markDeleted
	}
	return s, nil
}

// clock returns now as the database stores it: to the microsecond, in
// UTC, without Go's monotonic reading. Times computed in Go and times read
// back from Postgres then compare equal.
func (s *Sessions) clock() time.Time {
	return s.now().UTC().Truncate(time.Microsecond)
}

// Create starts a session for userID and returns its token, for the
// cookie. verifiedHash is the password hash the login just checked (or
// signup just stored): if the user's hash has changed since, nothing is
// created and errPasswordChanged is returned.
func (s *Sessions) Create(ctx context.Context, userID int64, verifiedHash string) (token string, session Session, err error) {
	return s.createIn(ctx, s.store, userID, verifiedHash)
}

// createIn is Create, storing the session in store: Sessions' own, or a
// Repository inside a transaction (signup creates the account and its
// session together). Skipping the cache that way loses nothing: the cache
// doesn't hold new sessions, only ones a lookup has read.
func (s *Sessions) createIn(ctx context.Context, store sessionStore, userID int64, verifiedHash string) (token string, session Session, err error) {
	now := s.clock()
	token, hash := s.tokens.newToken()
	session = Session{
		UserID:            userID,
		ExpiresAt:         now.Add(s.lifetime.Idle),
		AbsoluteExpiresAt: now.Add(s.lifetime.Absolute),
	}
	created, err := store.create(ctx, hash, userID, verifiedHash, now, session.ExpiresAt, session.AbsoluteExpiresAt)
	if err != nil {
		return "", Session{}, err
	}
	if !created {
		return "", Session{}, errPasswordChanged
	}
	return token, session, nil
}

// Lookup returns the session token leads to, or ErrNoSession (a
// *tooManyReadsError when the token is over its read cap). When the
// session's expiry was last pushed over an hour ago, and it hasn't reached
// its absolute limit, Lookup pushes it to now + idle (sliding).
//
// If that push fails, the request still goes through with the session as
// it is (decided 2026-11-23): it is still valid, and the next request
// tries again. Other errors (the database is down) are returned.
func (s *Sessions) Lookup(ctx context.Context, token string) (Session, error) {
	if !s.tokens.authentic(token) {
		return Session{}, ErrNoSession
	}
	now := s.clock()
	hash := hashToken(token)
	getCtx, cancelGet := context.WithTimeout(ctx, lookupTimeout)
	session, err := s.store.get(getCtx, hash, now)
	cancelGet()
	if err != nil {
		return Session{}, err
	}
	if !s.dueForSlide(session, now) {
		return session, nil
	}

	slideCtx, cancel := context.WithTimeout(ctx, slideTimeout)
	defer cancel()
	expiresAt, err := s.store.slide(slideCtx, hash, now.Add(s.lifetime.Idle), now)
	switch {
	case errors.Is(err, ErrNoSession):
		return Session{}, ErrNoSession // deleted or expired a moment ago
	case err != nil:
		s.slideFailures.warn(ctx, "session slide failed; the session stays valid until its current expiry",
			"user_id", session.UserID, "error", err)
		return session, nil
	}
	session.ExpiresAt = expiresAt
	return session, nil
}

// dueForSlide reports whether session's expiry should move now: it was
// last pushed over slideEvery ago (now + idle is that far past it), and
// it hasn't reached the absolute limit yet. Without the second test, a
// session at its limit (the last 7 days of 30) would "slide" on every
// request, writing nothing new and emptying its cache entry each time.
func (s *Sessions) dueForSlide(session Session, now time.Time) bool {
	return now.Add(s.lifetime.Idle).Sub(session.ExpiresAt) > slideEvery &&
		session.ExpiresAt.Before(session.AbsoluteExpiresAt)
}

// Delete ends the session token leads to (logout on this device). An
// unknown or malformed token is not an error: the result is the same.
func (s *Sessions) Delete(ctx context.Context, token string) error {
	if !s.tokens.authentic(token) {
		return nil
	}
	_, err := s.store.delete(ctx, hashToken(token))
	return err
}

// DeleteAll ends every session of userID (log out everywhere).
func (s *Sessions) DeleteAll(ctx context.Context, userID int64) error {
	_, err := s.store.deleteUser(ctx, userID)
	return err
}

// MarkDeleted tells the cache that sessions are gone, after
// Repository.DeleteOtherSessions has deleted them in a transaction that is
// now committed (the password change). Their cache entries become
// "deleted" markers, so a lookup that read them just before the delete
// can't put them back (see cachedSessionStore). Without a cache it does
// nothing. It never fails: a failure is logged, and a cached entry left
// behind expires within the cache's 5 minutes.
func (s *Sessions) MarkDeleted(ctx context.Context, hashes [][]byte) {
	if s.markDeleted != nil {
		s.markDeleted(ctx, hashes)
	}
}
