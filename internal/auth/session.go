package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// A session is what signup and login create: the cookie holds a signed
// token (see tokenSigner), and the server keeps only the token's SHA-256
// hash with the user and expiry (docs/api-design.md → "Step 3 design" 3.2
// and 3.3). The layers, from the bottom:
//
//   - Repository: the sessions table (Postgres, the truth).
//   - readLimitedStore: the same methods, with each user's Postgres reads
//     capped (session_reads.go).
//   - cachedSessionStore: the same methods, with Redis in front of the
//     lookups (session_cache.go), when there is a cache: the decorator
//     pattern, like catalog.CachedStore.
//   - Sessions: the rules (tokens, lifetimes, when to slide), on top.

// ErrNoSession means a token doesn't lead to a valid session: unknown,
// malformed, expired, deleted, or not matching its row. The middleware
// treats them all alike.
var ErrNoSession = errors.New("auth: no valid session")

// errPasswordChanged means CreateSession found a different password hash
// than the one the login verified: the password changed meanwhile, and the
// login answers 401 (see CreateSession in db/queries/auth.sql).
var errPasswordChanged = errors.New("auth: password changed during login")

// Session is a valid session: whose it is, and until when.
type Session struct {
	UserID int64 `json:"user_id"`
	// OrgID and Role are an organizer session's organization and the
	// member's role in it (step 6); zero and "" for a fan session.
	OrgID int64  `json:"org_id,omitempty"`
	Role  string `json:"role,omitempty"`
	// ExpiresAt is when it stops working unless activity extends it.
	ExpiresAt time.Time `json:"expires_at"`
	// AbsoluteExpiresAt is the hard limit, which never moves.
	AbsoluteExpiresAt time.Time `json:"absolute_expires_at"`
}

// A session token is 64 bytes, 86 characters in base64url (format v2,
// decided 2026-11-26, after review):
//
//	random (32) | user ID (8) | absolute expiry (8) | tag (16)
//
// The random part (256 bits, far beyond guessing) is what makes a token
// impossible to guess. The user ID (int64, big-endian) and the session's
// absolute expiry (Unix seconds, int64, big-endian) are the session's own,
// copied into the token when it is made. The tag is the first 16 bytes of
// HMAC-SHA256(SESSION_TOKEN_SECRET, context | the 48 bytes before it), so
// nobody without the secret can make a token or change any of its bytes.
//
// What the tag buys, all before any Redis or Postgres read:
//
//   - A made-up cookie costs one HMAC (D1 in docs/api-design.md 3.4).
//     Without the tag, a made-up cookie and a valid one whose session isn't
//     cached look the same until Postgres answers, and the only defence was
//     a per-IP limit on failed lookups, which let anyone on a shared IP get
//     every fan behind it refused (found in review).
//   - A token past its absolute expiry is refused by the server's clock
//     alone: every token has a hard end, whatever the cache or the database
//     hold.
//   - The user ID keys SessionReadLimit, so all of an account's tokens share
//     one budget of Postgres reads (D14).
//
// The user ID and expiry are not secret: the cookie is HttpOnly, and they
// are only ever compared with the session row, which stays the truth (see
// Lookup).
const (
	tokenRandomBytes  = 32
	tokenUserIDBytes  = 8
	tokenExpiryBytes  = 8
	tokenTagBytes     = 16
	tokenPayloadBytes = tokenRandomBytes + tokenUserIDBytes + tokenExpiryBytes // what the tag signs
	tokenBytes        = tokenPayloadBytes + tokenTagBytes
	// minTokenSecret is the shortest SESSION_TOKEN_SECRET accepted.
	minTokenSecret = 32
)

// tokenLen is a token's length as text: 64 bytes in base64url without
// padding.
var tokenLen = base64.RawURLEncoding.EncodedLen(tokenBytes) // 86

// tokenTagContext is mixed into every tag, so the secret's tags can't be
// mistaken for an HMAC made for any other purpose. Its version is the
// token format's: v1 was random | tag, so a v1 token can never verify as
// v2 (its length differs too, but the context doesn't rely on that).
const tokenTagContext = "ticketsmaster session token v2:"

// orgTokenTagContext is the context of organizer session tokens (step 6,
// D2 A). With its own context, a fan token can never verify as an
// organizer token, or the reverse, though both are signed with
// SESSION_TOKEN_SECRET.
const orgTokenTagContext = "ticketsmaster organizer session token v1:"

// tokenSigner makes and checks session tokens with the server's secret.
type tokenSigner struct {
	key []byte
	// context is mixed into every tag: tokenTagContext for fan sessions,
	// orgTokenTagContext for organizer sessions.
	context string
}

// newTokenSigner returns the signer of fan session tokens.
func newTokenSigner(key []byte) (tokenSigner, error) {
	return newTokenSignerFor(key, tokenTagContext)
}

// newTokenSignerFor returns a signer whose tags carry context.
func newTokenSignerFor(key []byte, context string) (tokenSigner, error) {
	if len(key) < minTokenSecret {
		return tokenSigner{}, fmt.Errorf("auth: the session token secret must be at least %d bytes", minTokenSecret)
	}
	return tokenSigner{key: key, context: context}, nil
}

// tokenClaims is what a token says about its session, once its tag has
// been checked.
type tokenClaims struct {
	userID int64
	// absoluteExpiresAt is the session's hard end, to the second, in UTC.
	absoluteExpiresAt time.Time
}

// newToken returns a new token for userID's session that ends at
// absoluteExpiresAt (to the second: the fraction is dropped), for the
// cookie, and its hash, for the database. The token itself is never stored.
func (t tokenSigner) newToken(userID int64, absoluteExpiresAt time.Time) (token string, hash []byte) {
	b := make([]byte, tokenBytes)
	_, _ = rand.Read(b[:tokenRandomBytes]) // never fails (crypto/rand, Go 1.24+)
	binary.BigEndian.PutUint64(b[tokenRandomBytes:], uint64(userID))
	binary.BigEndian.PutUint64(b[tokenRandomBytes+tokenUserIDBytes:], uint64(absoluteExpiresAt.Unix()))
	copy(b[tokenPayloadBytes:], t.tag(b[:tokenPayloadBytes]))
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token)
}

// tag is the first tokenTagBytes of HMAC-SHA256(secret, context | payload).
func (t tokenSigner) tag(payload []byte) []byte {
	mac := hmac.New(sha256.New, t.key)
	mac.Write([]byte(t.context))
	mac.Write(payload)
	return mac.Sum(nil)[:tokenTagBytes]
}

// parse returns what token says, if it is one this server could have
// issued: the right length, strict base64url, a tag that matches (compared
// in constant time), and a user ID above 0. Anything else is refused before
// any lookup, so made-up cookies cost us one HMAC.
func (t tokenSigner) parse(token string) (tokenClaims, bool) {
	if len(token) != tokenLen {
		return tokenClaims{}, false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(b) != tokenBytes {
		return tokenClaims{}, false
	}
	if !hmac.Equal(b[tokenPayloadBytes:], t.tag(b[:tokenPayloadBytes])) {
		return tokenClaims{}, false
	}
	userID := int64(binary.BigEndian.Uint64(b[tokenRandomBytes:]))
	if userID <= 0 {
		return tokenClaims{}, false // signed by us, so a bug: refuse it
	}
	expiry := int64(binary.BigEndian.Uint64(b[tokenRandomBytes+tokenUserIDBytes:]))
	return tokenClaims{userID: userID, absoluteExpiresAt: time.Unix(expiry, 0).UTC()}, true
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
	// get returns userID's session valid at now, or ErrNoSession. userID is
	// the user the token names (signed): the repository finds only a row of
	// that user (GetSession), and the read cap uses it as its key.
	get(ctx context.Context, tokenHash []byte, userID int64, now time.Time) (Session, error)
	// slide moves the expiry to expiresAt, capped at the absolute limit,
	// and returns the new one; ErrNoSession if it is no longer valid.
	slide(ctx context.Context, tokenHash []byte, expiresAt, now time.Time) (time.Time, error)
	// delete removes one session and reports whether there was one;
	// deleting a missing one is not an error.
	delete(ctx context.Context, tokenHash []byte) (deleted bool, err error)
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

// get finds the session only if it belongs to userID: a row of another
// user is "no session", so it never reaches the cache (found in review,
// 2026-11-26).
func (r *Repository) get(ctx context.Context, tokenHash []byte, userID int64, now time.Time) (Session, error) {
	row, err := r.q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash, UserID: userID, Now: now})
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
// hash, not the token: the plain token never reaches the data layer. It
// was meant for the password change, which now ends every session instead
// (decided 2026-11-28, D10), so nothing uses it yet; kept for a later "log
// out my other devices" (docs/open-items.md). Used inside a transaction
// after a password update, the caller passes the hashes to
// Sessions.MarkDeleted after the commit.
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
	store sessionStore
	// createOrg stores an organizer session (Repository.createOrgSession)
	// and returns the member's role; nil for fan sessions. New sessions
	// skip the cache and the read cap anyway (see createIn), so it calls the
	// repository directly.
	createOrg   func(ctx context.Context, tokenHash []byte, userID, orgID int64, verifiedHash string, createdAt, expiresAt, absoluteExpiresAt time.Time) (role string, created bool, err error)
	markDeleted func(ctx context.Context, hashes [][]byte) // nil without a cache
	lifetime    SessionLifetime
	tokens      tokenSigner
	now         func() time.Time
	// slideFailures logs failed slides at most every 10 s: with Postgres
	// down and Redis up, every request due for a slide fails alike.
	slideFailures *logging.Throttled
	// mismatches logs, at ERROR and at most every 10 s, sessions whose
	// absolute expiry doesn't match their signed token (see Lookup).
	mismatches *logging.Throttled
	// slideTimeout bounds a slide (the database write and the cache delete
	// after it); zero means the slideTimeout constant. Only tests change it,
	// for a loaded test machine.
	slideTimeout time.Duration
}

// NewSessions returns sessions kept in repo, and cached in cache when it
// isn't nil. reads caps each user's Postgres session reads (see
// SessionReadLimit; required). tokenSecret signs the tokens
// (SESSION_TOKEN_SECRET, at least 32 bytes; changing it logs every fan
// out). now is the clock (time.Now, or a fake in tests).
//
// Without Redis, pass a nil interface, never a nil *cache.Redis: an
// interface holding a nil pointer is not nil, and the first lookup would
// call Get on nil (the same trap as the optional pingers in main).
func NewSessions(repo *Repository, cache SessionCache, reads SessionReadLimit, lifetime SessionLifetime,
	tokenSecret []byte, now func() time.Time) (*Sessions, error) {
	return newSessions(repo, tokenTagContext, sessionCacheKeyPrefix, cache, reads, lifetime, tokenSecret, now)
}

// NewOrgSessions returns organizer sessions (step 6, D2 A): the same rules
// as NewSessions, kept in org_sessions, with tokens of their own context
// and cache entries of their own prefix, so a fan session and an organizer
// session can never be taken for each other. reads is the same per-user
// cap as the fan sessions' (one person, one budget of Postgres reads).
func NewOrgSessions(repo *Repository, cache SessionCache, reads SessionReadLimit, lifetime SessionLifetime,
	tokenSecret []byte, now func() time.Time) (*Sessions, error) {
	s, err := newSessions(orgSessionStore{r: repo}, orgTokenTagContext, orgSessionCacheKeyPrefix, cache, reads, lifetime, tokenSecret, now)
	if err != nil {
		return nil, err
	}
	s.createOrg = repo.createOrgSession
	return s, nil
}

func newSessions(repo sessionStore, tokenContext, cachePrefix string, cache SessionCache, reads SessionReadLimit,
	lifetime SessionLifetime, tokenSecret []byte, now func() time.Time) (*Sessions, error) {
	if lifetime.Idle <= slideEvery || lifetime.Absolute < lifetime.Idle {
		// With an idle timeout of an hour or less, sliding (at most once an
		// hour) would never happen in time.
		return nil, fmt.Errorf("session lifetime: idle %s must be over %s and at most absolute %s",
			lifetime.Idle, slideEvery, lifetime.Absolute)
	}
	tokens, err := newTokenSignerFor(tokenSecret, tokenContext)
	if err != nil {
		return nil, err
	}
	// Postgres, behind the read cap, behind the cache: cache hits never
	// count against the cap.
	limited, err := newReadLimitedStore(repo, reads)
	if err != nil {
		return nil, err
	}
	s := &Sessions{store: limited, lifetime: lifetime, tokens: tokens, now: now,
		slideFailures: logging.NewThrottled(logging.ThrottleEvery, time.Now), mismatches: logging.NewThrottled(logging.ThrottleEvery, time.Now)}
	if cache != nil {
		cached := newCachedSessionStoreFor(limited, cache, cachePrefix)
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
	if s.createOrg != nil {
		return "", Session{}, errors.New("create session: organizer sessions need an organization (CreateForOrg)") // a bug
	}
	return s.createIn(ctx, s.store, userID, verifiedHash)
}

// CreateForOrg starts an organizer session for userID in orgID and returns
// its token, and the session with the member's role as the insert read it
// (not as the caller last saw it: a role changed meanwhile shows the new
// one). Like Create, nothing is created if the password hash changed since
// verifiedHash was checked, and also if the person is no longer a member of
// orgID: both return errPasswordChanged.
func (s *Sessions) CreateForOrg(ctx context.Context, userID, orgID int64, verifiedHash string) (token string, session Session, err error) {
	if s.createOrg == nil {
		return "", Session{}, errors.New("create session: fan sessions have no organization (Create)") // a bug
	}
	if userID <= 0 || orgID <= 0 {
		return "", Session{}, fmt.Errorf("create session: invalid user %d or organization %d", userID, orgID)
	}
	now := s.clock()
	absolute := now.Add(s.lifetime.Absolute).Truncate(time.Second)
	session = Session{
		UserID: userID, OrgID: orgID,
		ExpiresAt:         minTime(now.Add(s.lifetime.Idle), absolute),
		AbsoluteExpiresAt: absolute,
	}
	token, hash := s.tokens.newToken(userID, absolute)
	role, created, err := s.createOrg(ctx, hash, userID, orgID, verifiedHash, now, session.ExpiresAt, session.AbsoluteExpiresAt)
	if err != nil {
		return "", Session{}, err
	}
	if !created {
		return "", Session{}, errPasswordChanged
	}
	session.Role = role
	return token, session, nil
}

// createIn is Create, storing the session in store: Sessions' own, or a
// Repository inside a transaction (signup creates the account and its
// session together). Skipping the cache that way loses nothing: the cache
// doesn't hold new sessions, only ones a lookup has read.
//
// The absolute expiry is cut to the whole second, so the token (which
// holds Unix seconds) and the row hold exactly the same instant; the idle
// expiry is capped at it, as a slide would.
func (s *Sessions) createIn(ctx context.Context, store sessionStore, userID int64, verifiedHash string) (token string, session Session, err error) {
	if userID <= 0 {
		return "", Session{}, fmt.Errorf("create session: invalid user ID %d", userID) // a bug: no token could name it
	}
	now := s.clock()
	absolute := now.Add(s.lifetime.Absolute).Truncate(time.Second)
	session = Session{
		UserID:            userID,
		ExpiresAt:         minTime(now.Add(s.lifetime.Idle), absolute),
		AbsoluteExpiresAt: absolute,
	}
	token, hash := s.tokens.newToken(userID, absolute)
	created, err := store.create(ctx, hash, userID, verifiedHash, now, session.ExpiresAt, session.AbsoluteExpiresAt)
	if err != nil {
		return "", Session{}, err
	}
	if !created {
		return "", Session{}, errPasswordChanged
	}
	return token, session, nil
}

// minTime returns the earlier of a and b.
func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// Lookup returns the session token leads to, or ErrNoSession (a
// *tooManyReadsError when the token's user is over the read cap). In this
// order (docs/api-design.md 3.3):
//
//  1. A token this server didn't issue (see tokenSigner.parse):
//     ErrNoSession, with no store call.
//  2. A token past its own absolute expiry (by the service's clock):
//     ErrNoSession, with no cache read, no read cap and no Postgres read,
//     so no marker either. Its row, if the cleanup job hasn't deleted it
//     yet, is expired too: both hold the same instant.
//  3. The store: the cache, then the read cap (keyed by the token's user)
//     and Postgres, which finds the row only if it belongs to the token's
//     user (a row of another user is "no session", cached as the marker,
//     decided 2026-11-26).
//  4. A session whose user or absolute expiry differs from the token's:
//     ErrNoSession, logged at ERROR (at most every 10 s, never with the
//     token or its hash). Both are copied into the token from the row when
//     it is made, so this is a bug, or someone holding the secret. The user
//     is checked here too, not only by Postgres's user_id filter (step 3),
//     because a cache entry is read by the token's hash alone (found in
//     review, 2026-11-27): an entry naming another user must never log
//     this token in as that user.
//
// When the session's expiry was last pushed over an hour ago, and it hasn't
// reached its absolute limit, Lookup pushes it to now + idle (sliding). If
// that push fails, the request still goes through with the session as it
// is (decided 2026-11-23): it is still valid, and the next request tries
// again. Other errors (the database is down) are returned.
func (s *Sessions) Lookup(ctx context.Context, token string) (Session, error) {
	claims, ok := s.tokens.parse(token)
	if !ok {
		return Session{}, ErrNoSession
	}
	now := s.clock()
	if !claims.absoluteExpiresAt.After(now) {
		return Session{}, ErrNoSession
	}
	hash := hashToken(token)
	getCtx, cancelGet := context.WithTimeout(ctx, lookupTimeout)
	session, err := s.store.get(getCtx, hash, claims.userID, now)
	cancelGet()
	if err != nil {
		return Session{}, err
	}
	if session.UserID != claims.userID || !session.AbsoluteExpiresAt.Equal(claims.absoluteExpiresAt) {
		s.mismatches.Error(ctx, "session doesn't match its signed token; refused (a bug, or a leaked SESSION_TOKEN_SECRET)",
			"token_user_id", claims.userID)
		return Session{}, ErrNoSession
	}
	if !s.dueForSlide(session, now) {
		return session, nil
	}

	slideLimit := s.slideTimeout
	if slideLimit == 0 {
		slideLimit = slideTimeout
	}
	slideCtx, cancel := context.WithTimeout(ctx, slideLimit)
	defer cancel()
	expiresAt, err := s.store.slide(slideCtx, hash, now.Add(s.lifetime.Idle), now)
	switch {
	case errors.Is(err, ErrNoSession):
		return Session{}, ErrNoSession // deleted or expired a moment ago
	case err != nil:
		s.slideFailures.Warn(ctx, "session slide failed; the session stays valid until its current expiry",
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
// unknown or malformed token is not an error: the result is the same. A
// token this server didn't issue, or one past its absolute expiry (whose
// session can't be used any more), needs no store call.
func (s *Sessions) Delete(ctx context.Context, token string) error {
	claims, ok := s.tokens.parse(token)
	if !ok || !claims.absoluteExpiresAt.After(s.clock()) {
		return nil
	}
	_, err := s.store.delete(ctx, hashToken(token))
	return err
}

// MarkDeleted tells the cache that sessions are gone, after a transaction
// that deleted them (the password change, PATCH /me). Their cache entries
// become "deleted" markers, so a lookup that read them just before the
// delete can't put them back (see cachedSessionStore). The password change
// calls it whatever the transaction's outcome (decided 2026-11-30): after a
// commit, after a commit whose result is unknown, and after a rollback too
// (an error, or the request cancelled, between the delete and the commit),
// when the sessions still exist and look logged out for up to the markers'
// 5 minutes: accepted, the window is milliseconds. Without a cache it does
// nothing. It never fails: a failure is logged, and a cached entry left
// behind expires within the cache's 5 minutes.
func (s *Sessions) MarkDeleted(ctx context.Context, hashes [][]byte) {
	if s.markDeleted != nil {
		s.markDeleted(ctx, hashes)
	}
}
