package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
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
	testTokens      = tokenSigner{key: testTokenSecret}
)

// fakeStore is an in-memory sessionStore that behaves like the queries:
// sessions are valid strictly before expires_at, sliding is capped at the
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

func (f *fakeStore) get(ctx context.Context, tokenHash []byte, now time.Time) (Session, error) {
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
	if !ok || !s.ExpiresAt.After(now) {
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
	s := &Sessions{store: store, lifetime: lifetime, tokens: testTokens, now: clock.now, slideFailures: newThrottledLog(throttledLogEvery)}
	if cache != nil {
		cached := newCachedSessionStore(store, cache)
		s.store, s.markDeleted = cached, cached.markDeleted
	}
	return s, clock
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
	if !s.tokens.authentic(token) || len(token) != 64 {
		t.Errorf("token %q is not 64 characters of base64url with a valid tag", token)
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
	valid, _ := testTokens.newToken()

	for name, token := range map[string]string{
		"empty":           "",
		"too short":       valid[:42],
		"too long":        valid + "A",
		"not base64url":   "!" + valid[1:],
		"standard base64": "+" + valid[1:],
		"with padding":    valid[:42] + "=",
		"spaces":          strings.Repeat(" ", 43),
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
	unknown, _ := testTokens.newToken()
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

func TestDeleteEndsOneSessionAndDeleteAllEveryOne(t *testing.T) {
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

	if err := s.DeleteAll(ctx, 42); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(ctx, laptop); !errors.Is(err, ErrNoSession) {
		t.Errorf("after DeleteAll: %v, want ErrNoSession", err)
	}
	if _, err := s.Lookup(ctx, otherFan); err != nil {
		t.Errorf("another fan's session after DeleteAll: %v, want untouched", err)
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

// A token is 64 characters: 32 random bytes and a 16-byte tag. Only the
// secret that made it accepts it; changing any bit, of the random part or
// the tag, makes it a token this server never issued.
func TestTokenSigner(t *testing.T) {
	token, hash := testTokens.newToken()
	if len(token) != 64 || !testTokens.authentic(token) || !bytes.Equal(hash, hashToken(token)) {
		t.Fatalf("token %q (%d characters), authentic %v; want 64 and true", token, len(token), testTokens.authentic(token))
	}
	if again, _ := testTokens.newToken(); again == token {
		t.Error("two tokens are the same: the random part isn't random")
	}
	other := tokenSigner{key: []byte(strings.Repeat("o", minTokenSecret))}
	if other.authentic(token) {
		t.Error("another secret accepts the token")
	}
	raw, _ := base64.RawURLEncoding.DecodeString(token)
	for _, i := range []int{0, tokenRandomBytes - 1, tokenRandomBytes, tokenBytes - 1} {
		changed := bytes.Clone(raw)
		changed[i] ^= 0x80
		if testTokens.authentic(base64.RawURLEncoding.EncodeToString(changed)) {
			t.Errorf("a token with byte %d changed is still accepted", i)
		}
	}
}

func TestNewSessionsRefusesAShortTokenSecret(t *testing.T) {
	if _, err := NewSessions(NewRepository(nil), nil, testReadLimit(), testLifetime, make([]byte, minTokenSecret-1), time.Now); err == nil {
		t.Error("a 31-byte token secret was accepted")
	}
}
