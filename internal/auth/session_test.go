package auth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

var ctx = context.Background()

// testClock is a clock the test moves by hand.
type testClock struct{ t time.Time }

func (c *testClock) now() time.Time          { return c.t }
func (c *testClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// t0 is when each test starts: to the microsecond, like the database.
var t0 = time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

var testLifetime = SessionLifetime{Idle: 7 * 24 * time.Hour, Absolute: 30 * 24 * time.Hour}

// testTokenSecret signs every test session's tokens; testTokens makes
// tokens those sessions accept (issued here, but stored nowhere).
var (
	testTokenSecret = []byte(strings.Repeat("s", minTokenSecret))
	testTokens      = tokenSigner{key: testTokenSecret, context: tokenTagContext}
)

// fakeStore is an in-memory sessionStore that behaves like the queries:
// sessions are valid strictly before expires_at and found only for their
// own user, sliding is capped at the
// absolute limit, create checks the verified password hash. It records
// what was called, in order, in log (shared with fakeSessionCache).
type fakeStore struct {
	sessions       map[string]Session // by hex token hash
	passwordHashes map[int64]string   // what users.password_hash holds
	slideErr       error
	getErr         error         // fails every get, like Postgres down
	slideDeadline  time.Duration // time the last slide's context had left
	getDeadline    time.Duration // time the last get's context had left
	afterGet       func()        // run once, right after the next get reads
	log            *[]string
}

func newFakeStore(log *[]string) *fakeStore {
	return &fakeStore{sessions: map[string]Session{}, passwordHashes: map[int64]string{}, log: log}
}

func (f *fakeStore) record(op string) { *f.log = append(*f.log, "store."+op) }

func (f *fakeStore) create(_ context.Context, tokenHash []byte, userID int64, verifiedHash string,
	_, expiresAt, absoluteExpiresAt time.Time) (bool, error) {
	f.record("create")
	if f.passwordHashes[userID] != verifiedHash {
		return false, nil
	}
	f.sessions[hex.EncodeToString(tokenHash)] = Session{UserID: userID, ExpiresAt: expiresAt, AbsoluteExpiresAt: absoluteExpiresAt}
	return true, nil
}

func (f *fakeStore) get(ctx context.Context, tokenHash []byte, userID int64, now time.Time) (Session, error) {
	f.record("get")
	if deadline, ok := ctx.Deadline(); ok {
		f.getDeadline = time.Until(deadline)
	}
	if f.getErr != nil {
		return Session{}, f.getErr
	}
	s, ok := f.sessions[hex.EncodeToString(tokenHash)]
	if hook := f.afterGet; hook != nil {
		f.afterGet = nil
		hook() // e.g. a logout, between this read and the cache fill
	}
	if !ok || s.UserID != userID || !s.ExpiresAt.After(now) {
		return Session{}, ErrNoSession
	}
	return s, nil
}

func (f *fakeStore) slide(ctx context.Context, tokenHash []byte, expiresAt, now time.Time) (time.Time, error) {
	f.record("slide")
	if deadline, ok := ctx.Deadline(); ok {
		f.slideDeadline = time.Until(deadline)
	}
	if f.slideErr != nil {
		return time.Time{}, f.slideErr
	}
	key := hex.EncodeToString(tokenHash)
	s, ok := f.sessions[key]
	if !ok || !s.ExpiresAt.After(now) {
		return time.Time{}, ErrNoSession
	}
	if expiresAt.After(s.AbsoluteExpiresAt) {
		expiresAt = s.AbsoluteExpiresAt
	}
	s.ExpiresAt = expiresAt
	f.sessions[key] = s
	return expiresAt, nil
}

func (f *fakeStore) delete(_ context.Context, tokenHash []byte) (bool, error) {
	f.record("delete")
	key := hex.EncodeToString(tokenHash)
	_, ok := f.sessions[key]
	delete(f.sessions, key)
	return ok, nil
}

func (f *fakeStore) deleteUser(_ context.Context, userID int64) ([][]byte, error) {
	f.record("deleteUser")
	var hashes [][]byte
	for key, s := range f.sessions {
		if s.UserID == userID {
			h, _ := hex.DecodeString(key)
			hashes = append(hashes, h)
			delete(f.sessions, key)
		}
	}
	return hashes, nil
}

func (f *fakeStore) count(op string) int {
	n := 0
	for _, e := range *f.log {
		if e == "store."+op {
			n++
		}
	}
	return n
}

// newTestSessions returns Sessions on store, with cache in front of it
// when cache isn't nil, as NewSessions builds them, with a test clock.
func newTestSessions(store sessionStore, cache *fakeSessionCache, lifetime SessionLifetime) (*Sessions, *testClock) {
	clock := &testClock{t: t0}
	s := &Sessions{store: store, lifetime: lifetime, tokens: testTokens, now: clock.now,
		slideFailures: logging.NewThrottled(logging.ThrottleEvery, time.Now), mismatches: logging.NewThrottled(logging.ThrottleEvery, time.Now)}
	if cache != nil {
		cached := newCachedSessionStore(store, cache)
		s.store, s.markDeleted = cached, cached.markDeleted
	}
	return s, clock
}

// unstoredToken returns a token tokens signs for userID, still within its
// absolute expiry by the test clocks (t0) and the real one, whose session
// was never stored: an issued token that leads to no session.
func unstoredToken(tokens tokenSigner, userID int64) string {
	from := time.Now()
	if from.Before(t0) {
		from = t0
	}
	token, _ := tokens.newToken(userID, from.Add(testLifetime.Absolute))
	return token
}

// authentic reports whether tokens accepts token.
func authentic(tokens tokenSigner, token string) bool {
	_, ok := tokens.parse(token)
	return ok
}

// newFanSession creates a session for user 42 (password hash "h").
func newFanSession(t *testing.T, s *Sessions, store *fakeStore) string {
	t.Helper()
	store.passwordHashes[42] = "h"
	token, _, err := s.Create(ctx, 42, "h")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return token
}

// captureLogs sends slog's default logger to a buffer for this test.
func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNewSessionsChecksTheLifetime(t *testing.T) {
	repo := NewRepository(nil) // never called here
	tests := map[string]struct {
		lifetime SessionLifetime
		wantErr  bool
	}{
		"the defaults":              {testLifetime, false},
		"idle equal to absolute":    {SessionLifetime{Idle: 2 * time.Hour, Absolute: 2 * time.Hour}, false},
		"idle of one hour":          {SessionLifetime{Idle: time.Hour, Absolute: 2 * time.Hour}, true},
		"idle longer than absolute": {SessionLifetime{Idle: 3 * time.Hour, Absolute: 2 * time.Hour}, true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := NewSessions(repo, nil, testReadLimit(), tt.lifetime, testTokenSecret, time.Now)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewSessions err = %v, want an error: %v", err, tt.wantErr)
			}
		})
	}
}

// The cookie gets a random token; the store gets only its hash, never the
// token, and the lifetimes start now.
func TestCreateStoresOnlyTheTokensHash(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, _ := newTestSessions(store, nil, testLifetime)
	store.passwordHashes[42] = "h"

	token, session, err := s.Create(ctx, 42, "h")
	if err != nil {
		t.Fatal(err)
	}
	if !authentic(s.tokens, token) || len(token) != 86 {
		t.Errorf("token %q is not 86 characters of base64url with a valid tag", token)
	}
	stored, ok := store.sessions[hex.EncodeToString(hashToken(token))]
	if !ok {
		t.Fatal("no session stored under the token's hash")
	}
	if _, ok := store.sessions[token]; ok {
		t.Error("the token itself was stored")
	}
	want := Session{UserID: 42, ExpiresAt: t0.Add(testLifetime.Idle), AbsoluteExpiresAt: t0.Add(testLifetime.Absolute)}
	if stored != want || session != want {
		t.Errorf("stored %+v, returned %+v; want %+v", stored, session, want)
	}

	other, _, _ := s.Create(ctx, 42, "h")
	if other == token {
		t.Error("two sessions got the same token")
	}
}

// If the password changed after the login checked it, no session is made.
func TestCreateRefusesWhenThePasswordChanged(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, _ := newTestSessions(store, nil, testLifetime)
	store.passwordHashes[42] = "the new password's hash"

	if _, _, err := s.Create(ctx, 42, "the hash the login verified"); !errors.Is(err, errPasswordChanged) {
		t.Errorf("err = %v, want errPasswordChanged", err)
	}
	if len(store.sessions) != 0 {
		t.Error("a session was stored")
	}
}

// Made-up cookies are refused before any lookup: they cost no Redis or
// Postgres call.
func TestLookupRefusesMalformedTokensWithoutALookup(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, _ := newTestSessions(store, newFakeSessionCache(&log), testLifetime)
	valid := unstoredToken(testTokens, 42)

	for name, token := range map[string]string{
		"empty":           "",
		"too short":       valid[:85],
		"too long":        valid + "A",
		"not base64url":   "!" + valid[1:],
		"standard base64": "+" + valid[1:],
		"with padding":    valid[:84] + "==",
		"spaces":          strings.Repeat(" ", tokenLen),
	} {
		if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
			t.Errorf("%s: err = %v, want ErrNoSession", name, err)
		}
	}
	if len(log) != 0 {
		t.Errorf("malformed tokens were looked up: %v", log)
	}
}

func TestLookupUntilTheSessionExpires(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, clock := newTestSessions(store, nil, testLifetime)
	token := newFanSession(t, s, store)

	clock.advance(30 * time.Minute)
	if got, err := s.Lookup(ctx, token); err != nil || got.UserID != 42 {
		t.Fatalf("Lookup = %+v, %v; want user 42", got, err)
	}
	unknown := unstoredToken(testTokens, 42)
	if _, err := s.Lookup(ctx, unknown); !errors.Is(err, ErrNoSession) {
		t.Errorf("an unknown token: err = %v, want ErrNoSession", err)
	}

	clock.t = t0.Add(testLifetime.Idle) // exactly at expires_at
	if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Errorf("at the expiry: err = %v, want ErrNoSession", err)
	}
}

// Activity pushes the expiry to now + idle, at most once an hour.
func TestLookupSlidesAtMostOnceAnHour(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, clock := newTestSessions(store, nil, testLifetime)
	token := newFanSession(t, s, store)

	clock.t = t0.Add(time.Hour) // pushed exactly an hour ago: not yet
	if _, err := s.Lookup(ctx, token); err != nil || store.count("slide") != 0 {
		t.Fatalf("after 1h: err %v, %d slides; want none", err, store.count("slide"))
	}

	clock.t = t0.Add(time.Hour + time.Microsecond)
	got, err := s.Lookup(ctx, token)
	if want := clock.t.Add(testLifetime.Idle); err != nil || store.count("slide") != 1 || !got.ExpiresAt.Equal(want) {
		t.Fatalf("after 1h and a moment: %+v, %v, %d slides; want expires %s after one slide", got, err, store.count("slide"), want)
	}

	clock.advance(59 * time.Minute) // pushed 59 minutes ago
	if _, err := s.Lookup(ctx, token); err != nil || store.count("slide") != 1 {
		t.Errorf("59 minutes after a slide: err %v, %d slides; want still 1", err, store.count("slide"))
	}
}

// Sliding never passes the absolute limit, and once a session has reached
// it, lookups stop trying (no write, no cache entry emptied, per request).
func TestLookupStopsSlidingAtTheAbsoluteLimit(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, clock := newTestSessions(store, nil, SessionLifetime{Idle: 2 * time.Hour, Absolute: 3 * time.Hour})
	token := newFanSession(t, s, store)

	clock.t = t0.Add(90 * time.Minute) // now + idle = t0+3h30, capped at t0+3h
	got, err := s.Lookup(ctx, token)
	if err != nil || !got.ExpiresAt.Equal(t0.Add(3*time.Hour)) {
		t.Fatalf("slide past the limit = %+v, %v; want capped at %s", got, err, t0.Add(3*time.Hour))
	}

	clock.t = t0.Add(170 * time.Minute) // over an hour since, but at the limit
	if _, err := s.Lookup(ctx, token); err != nil || store.count("slide") != 1 {
		t.Errorf("at the absolute limit: err %v, %d slides; want no new slide", err, store.count("slide"))
	}
}

// A failed slide doesn't fail the request: the session is still valid
// (decided 2026-11-23).
func TestLookupKeepsTheSessionWhenSlidingFails(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, clock := newTestSessions(store, nil, testLifetime)
	token := newFanSession(t, s, store)
	logs := captureLogs(t)
	store.slideErr = errors.New("slide session: connection refused")

	clock.advance(2 * time.Hour)
	got, err := s.Lookup(ctx, token)
	if err != nil || got.UserID != 42 || !got.ExpiresAt.Equal(t0.Add(testLifetime.Idle)) {
		t.Errorf("Lookup = %+v, %v; want the session with its old expiry", got, err)
	}
	if !strings.Contains(logs.String(), "session slide failed") {
		t.Errorf("no warning logged: %s", logs.String())
	}

	// With Postgres down, every request due for a slide fails alike: the
	// warning is written once per 10 s, not once per request.
	for range 5 {
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(logs.String(), "session slide failed"); n != 1 {
		t.Errorf("%d warnings for 6 failed slides within 10 s, want 1", n)
	}
}

// A session deleted between the read and the slide is gone.
func TestLookupEndsWhenTheSessionVanishesBeforeTheSlide(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, clock := newTestSessions(store, nil, testLifetime)
	token := newFanSession(t, s, store)
	store.slideErr = ErrNoSession

	clock.advance(2 * time.Hour)
	if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Errorf("err = %v, want ErrNoSession", err)
	}
}

// userSessionDeleter is a store that can delete all of a user's sessions:
// the Repository, or the fake one.
type userSessionDeleter interface {
	deleteUser(ctx context.Context, userID int64) ([][]byte, error)
}

// logOutEverywhere does to one kind of session what Service.LogoutAll does
// inside its transaction: delete the user's sessions in the store, then
// mark them deleted in the cache.
func logOutEverywhere(s *Sessions, store userSessionDeleter, userID int64) error {
	hashes, err := store.deleteUser(ctx, userID)
	s.MarkDeleted(ctx, hashes)
	return err
}

func TestDeleteEndsOneSessionAndLogOutEverywhereEveryOne(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, _ := newTestSessions(store, nil, testLifetime)
	phone := newFanSession(t, s, store)
	laptop := newFanSession(t, s, store)
	store.passwordHashes[7] = "x"
	otherFan, _, _ := s.Create(ctx, 7, "x")

	if err := s.Delete(ctx, phone); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(ctx, phone); !errors.Is(err, ErrNoSession) {
		t.Errorf("the deleted session: %v, want ErrNoSession", err)
	}
	if _, err := s.Lookup(ctx, laptop); err != nil {
		t.Errorf("the other device: %v, want still logged in", err)
	}
	if err := s.Delete(ctx, "not a token"); err != nil {
		t.Errorf("Delete of a malformed token: %v, want nil", err)
	}

	if err := logOutEverywhere(s, store, 42); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(ctx, laptop); !errors.Is(err, ErrNoSession) {
		t.Errorf("after log out everywhere: %v, want ErrNoSession", err)
	}
	if _, err := s.Lookup(ctx, otherFan); err != nil {
		t.Errorf("another fan's session after log out everywhere: %v, want untouched", err)
	}
}

// The slide gets its own short deadline: during a database outage it must
// fail fast, not hold every request for the pool's 5 s connect timeout.
func TestSlideHasItsOwnShortDeadline(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, clock := newTestSessions(store, nil, testLifetime)
	token := newFanSession(t, s, store)

	clock.advance(2 * time.Hour)
	if _, err := s.Lookup(ctx, token); err != nil { // ctx has no deadline
		t.Fatal(err)
	}
	if store.slideDeadline <= 0 || store.slideDeadline > slideTimeout {
		t.Errorf("the slide had %s left, want at most %s", store.slideDeadline, slideTimeout)
	}
}

// Finding a session has its own deadline: the lookup runs before the
// request's timeout middleware, so a stuck database must not hold every
// request with a cookie.
func TestLookupHasItsOwnDeadline(t *testing.T) {
	var log []string
	store := newFakeStore(&log)
	s, _ := newTestSessions(store, nil, testLifetime)
	token := newFanSession(t, s, store)

	if _, err := s.Lookup(ctx, token); err != nil { // ctx has no deadline
		t.Fatal(err)
	}
	if store.getDeadline <= 0 || store.getDeadline > lookupTimeout {
		t.Errorf("the read had %s left, want at most %s", store.getDeadline, lookupTimeout)
	}
}

// A token is 86 characters: 32 random bytes, the user ID, the absolute
// expiry in Unix seconds, and a 16-byte tag. It round-trips: parse gives
// back the user and the expiry, to the second, in UTC.
func TestTokenSignerRoundTrip(t *testing.T) {
	expiry := t0.Add(testLifetime.Absolute)
	token, hash := testTokens.newToken(42, expiry.Add(700*time.Millisecond)) // the fraction is dropped
	claims, ok := testTokens.parse(token)
	if !ok || len(token) != 86 || !bytes.Equal(hash, hashToken(token)) {
		t.Fatalf("token %q (%d characters), parsed %v; want 86 characters that parse", token, len(token), ok)
	}
	if claims.userID != 42 || !claims.absoluteExpiresAt.Equal(expiry) || claims.absoluteExpiresAt.Location() != time.UTC {
		t.Errorf("claims %+v, want user 42 until %s, in UTC", claims, expiry)
	}
	if again, _ := testTokens.newToken(42, expiry); again == token {
		t.Error("two tokens are the same: the random part isn't random")
	}
}

// Changing any byte, in any part, makes a token this server never issued;
// so does another secret, the wrong length, anything but strict base64url,
// a user ID of 0 or less (signed, but a bug), and the v1 format.
func TestTokenSignerRefuses(t *testing.T) {
	token, _ := testTokens.newToken(42, t0.Add(testLifetime.Absolute))
	raw, _ := base64.RawURLEncoding.DecodeString(token)
	flip := func(i int) string {
		b := bytes.Clone(raw)
		b[i] ^= 0x80
		return base64.RawURLEncoding.EncodeToString(b)
	}
	other := tokenSigner{key: []byte(strings.Repeat("o", minTokenSecret)), context: tokenTagContext}
	otherServers, _ := other.newToken(42, t0.Add(testLifetime.Absolute))
	zeroUser, _ := testTokens.newToken(0, t0.Add(testLifetime.Absolute))
	negativeUser, _ := testTokens.newToken(-1, t0.Add(testLifetime.Absolute))

	userAt, expiryAt := tokenRandomBytes, tokenRandomBytes+tokenUserIDBytes
	refused := map[string]string{
		"random part, first byte": flip(0),
		"random part, last byte":  flip(userAt - 1),
		"user ID, first byte":     flip(userAt),
		"user ID, last byte":      flip(expiryAt - 1),
		"expiry, first byte":      flip(expiryAt),
		"expiry, last byte":       flip(tokenPayloadBytes - 1),
		"tag, first byte":         flip(tokenPayloadBytes),
		"tag, last byte":          flip(tokenBytes - 1),
		"signed with another key": otherServers,
		"one character short":     token[:tokenLen-1],
		"one character long":      token + "A",
		"not base64url":           "!" + token[1:],
		"standard base64":         "+" + token[1:],
		"padded":                  token[:tokenLen-2] + "==",
		"user ID 0":               zeroUser,
		"negative user ID":        negativeUser,
		"v1: random and tag":      v1Token(raw[:tokenRandomBytes]),
		"v2's layout, v1 context": signedWith("ticketsmaster session token v1:", raw[:tokenPayloadBytes]),
		"empty":                   "",
	}
	for name, token := range refused {
		if _, ok := testTokens.parse(token); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, ok := testTokens.parse(signedWith(tokenTagContext, raw[:tokenPayloadBytes])); !ok {
		t.Error("signedWith doesn't sign like newToken: the v1 cases above prove nothing")
	}
}

// signedWith returns payload followed by its tag, made with context and
// the test secret, as a token.
func signedWith(context string, payload []byte) string {
	mac := hmac.New(sha256.New, testTokenSecret)
	mac.Write([]byte(context))
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(append(bytes.Clone(payload), mac.Sum(nil)[:tokenTagBytes]...))
}

// v1Token is a token in the old format: 32 random bytes and their tag, 64
// characters.
func v1Token(random []byte) string {
	return signedWith("ticketsmaster session token v1:", random)
}

// A session's absolute expiry is cut to the whole second, so the token and
// the row hold the same instant; the idle expiry keeps its microseconds,
// and is capped at the absolute one when idle = absolute.
func TestCreateCutsTheAbsoluteExpiryToTheSecond(t *testing.T) {
	for name, lifetime := range map[string]SessionLifetime{
		"idle under absolute": testLifetime,
		"idle = absolute":     {Idle: 2 * time.Hour, Absolute: 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore(&[]string{})
			s, clock := newTestSessions(store, nil, lifetime)
			clock.t = t0.Add(123456789 * time.Nanosecond)
			token := newFanSession(t, s, store)

			absolute := t0.Add(lifetime.Absolute) // t0 is a whole second
			idle := minTime(t0.Add(123456*time.Microsecond).Add(lifetime.Idle), absolute)
			stored := store.sessions[hex.EncodeToString(hashToken(token))]
			if !stored.AbsoluteExpiresAt.Equal(absolute) || !stored.ExpiresAt.Equal(idle) {
				t.Errorf("stored %+v, want expiry %s and absolute %s", stored, idle, absolute)
			}
			if claims, _ := s.tokens.parse(token); claims.userID != 42 || !claims.absoluteExpiresAt.Equal(stored.AbsoluteExpiresAt) {
				t.Errorf("token says %+v, want user 42 until the row's %s", claims, stored.AbsoluteExpiresAt)
			}
		})
	}
}

// A token past its own absolute expiry is refused by the clock alone: no
// cache read, no read cap, no Postgres read, no marker, and logout makes no
// store call either. A second before, it works. (idle = absolute, so the
// row is valid until that same instant.)
func TestLookupRefusesATokenPastItsOwnExpiry(t *testing.T) {
	log := &[]string{}
	store := newFakeStore(log)
	limiter := &spyLimiter{Limiter: ratelimit.NewMemory(10)}
	limited, err := newReadLimitedStore(store, SessionReadLimit{Limiter: limiter, Rule: ratelimit.Rule{Limit: 100, Per: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	cache := newFakeSessionCache(log)
	s, clock := newTestSessions(limited, cache, SessionLifetime{Idle: 2 * time.Hour, Absolute: 2 * time.Hour})
	token := newFanSession(t, s, store)

	clock.t = t0.Add(2*time.Hour - time.Second)
	if got, err := s.Lookup(ctx, token); err != nil || got.UserID != 42 {
		t.Fatalf("a second before: %+v, %v; want the session", got, err)
	}
	delete(cache.data, sessionCacheKey(hashToken(token))) // so a lookup would reach Postgres
	*log, limiter.keys = nil, nil

	for name, at := range map[string]time.Time{"at the expiry": t0.Add(2 * time.Hour), "a day later": t0.Add(26 * time.Hour)} {
		clock.t = at
		if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
			t.Errorf("%s: err = %v, want ErrNoSession", name, err)
		}
		if err := s.Delete(ctx, token); err != nil {
			t.Errorf("%s: logout: %v", name, err)
		}
	}
	if len(*log) != 0 || len(limiter.keys) != 0 || len(cache.data) != 0 {
		t.Errorf("calls %v, limiter %v, cache %v; want none of them touched", *log, limiter.keys, cache.data)
	}
}

// A row whose absolute expiry differs from what its token says is no
// session: that can only be a bug or a leaked secret. It is logged at
// ERROR, at most every 10 s, never with the token or its hash.
func TestLookupRefusesASessionThatDoesntMatchItsToken(t *testing.T) {
	cases := map[string]func(*Session){
		"a later absolute expiry": func(s *Session) { s.AbsoluteExpiresAt = s.AbsoluteExpiresAt.Add(time.Second) },
		"an earlier one":          func(s *Session) { s.AbsoluteExpiresAt = s.AbsoluteExpiresAt.Add(-time.Hour) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			store := newFakeStore(&[]string{})
			s, _ := newTestSessions(store, nil, testLifetime)
			token := newFanSession(t, s, store)
			key := hex.EncodeToString(hashToken(token))
			row := store.sessions[key]
			change(&row)
			store.sessions[key] = row

			for range 3 {
				if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
					t.Fatalf("err = %v, want ErrNoSession", err)
				}
			}
			text := logs.String()
			if n := strings.Count(text, `level=ERROR msg="session doesn't match its signed token`); n != 1 {
				t.Errorf("%d ERROR lines for 3 lookups within 10 s, want 1: %s", n, text)
			}
			if strings.Contains(text, token) || strings.Contains(text, key) {
				t.Errorf("log %q holds the token or its hash", text)
			}
		})
	}
}

// A row of another user than its token names is "no session" from the
// store itself (GetSession filters on user_id): the cache gets the "no
// session" marker, never the wrong session.
func TestRowOfAnotherUserIsNeverCached(t *testing.T) {
	s, store, cache, _, token, _ := newCachedTest(t, testLifetime)
	key := hex.EncodeToString(hashToken(token))
	row := store.sessions[key]
	row.UserID = 7
	store.sessions[key] = row

	if _, err := s.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Fatalf("err = %v, want ErrNoSession", err)
	}
	assertMarker(t, cache, sessionCacheKey(hashToken(token)))
}

func TestNewSessionsRefusesAShortTokenSecret(t *testing.T) {
	if _, err := NewSessions(NewRepository(nil), nil, testReadLimit(), testLifetime, make([]byte, minTokenSecret-1), time.Now); err == nil {
		t.Error("a 31-byte token secret was accepted")
	}
}
