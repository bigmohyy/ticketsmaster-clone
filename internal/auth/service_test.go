package auth

// The service against the real Postgres, each test in a rolled-back
// transaction (skipped without DATABASE_URL). Password hashing uses cheap
// settings so the tests stay fast; the lockout is in memory, except in the
// burst test, which also runs on the real limits Redis.

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/redisx"
)

const goodPassword = "correct horse battery staple"

var testPolicy = LockoutPolicy{Failures: 5, Duration: 15 * time.Minute}

type serviceTest struct {
	svc      *Service
	repo     *Repository
	sessions *Sessions
	hasher   *PasswordHasher
	queries  *db.Queries
	tx       pgx.Tx // the test's transaction, rolled back at its end
}

func newServiceTest(t *testing.T) serviceTest {
	t.Helper()
	tx := testTx(t)
	repo := NewRepository(tx)
	sessions, err := NewSessions(repo, nil, testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	hasher := newPasswordHasher(cheapParams, 4)
	svc, err := NewService(repo, sessions, hasher, ratelimit.NewMemoryLockout(100), testPolicy, []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return serviceTest{svc: svc, repo: repo, sessions: sessions, hasher: hasher, queries: db.New(tx), tx: tx}
}

// attemptsSoFar returns how many attempts the lockout holds for email + IP,
// by counting one more (so 1 means none were left counted).
func (st serviceTest) attemptsSoFar(t *testing.T, email, client string) int {
	t.Helper()
	a, err := st.svc.lockout.Attempt(ctx, st.svc.lockoutRule, st.svc.lockoutKey(email, client))
	if err != nil {
		t.Fatal(err)
	}
	return a.Count - 1
}

func uniqueEmail(name string) string {
	return name + "-" + strconv.FormatInt(time.Now().UnixNano(), 10) + "@test.invalid"
}

func (st serviceTest) signup(t *testing.T, email string) LoggedIn {
	t.Helper()
	got, err := st.svc.Signup(ctx, SignupInput{Email: email, Password: goodPassword, FirstName: "Test", LastName: "Fan"}, "")
	if err != nil {
		t.Fatalf("Signup: %v", err)
	}
	return got
}

// errCode returns the apperr code of err, or "" for any other error.
func errCode(err error) string {
	if e, ok := apperr.As(err); ok {
		return e.Code
	}
	return ""
}

// Signup creates the account, stores only a hash of the password, and
// logs the fan in.
func TestSignupCreatesTheAccountAndLogsIn(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("signup")
	got := st.signup(t, email)

	if got.User.ID == 0 || got.User.Email != email || got.User.FirstName != "Test" {
		t.Errorf("user = %+v", got.User)
	}
	if s, err := st.sessions.Lookup(ctx, got.Token); err != nil || s.UserID != got.User.ID {
		t.Errorf("the new token: %+v, %v; want the new user's session", s, err)
	}
	stored, _ := st.queries.GetUserByEmail(ctx, email)
	if !strings.HasPrefix(stored.PasswordHash, "$argon2id$") || strings.Contains(stored.PasswordHash, goodPassword) {
		t.Errorf("stored password %q, want an argon2id hash", stored.PasswordHash)
	}
}

// Signup normalizes the email itself, not only the request validation: the
// service is the one place every caller goes through.
func TestSignupAndLoginNormalizeTheEmail(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("normalize")
	got := st.signup(t, "  "+strings.ToUpper(email)+" ")
	if got.User.Email != email {
		t.Errorf("stored email %q, want %q", got.User.Email, email)
	}
	if _, err := st.svc.Login(ctx, " "+strings.ToUpper(email), goodPassword, "203.0.113.7", ""); err != nil {
		t.Errorf("login with the email as typed: %v", err)
	}
	// One lockout counter, however the email is typed.
	_, _ = st.svc.Login(ctx, strings.ToUpper(email), "a wrong password", "203.0.113.7", "")
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 1 {
		t.Errorf("%d attempts counted for the normalized email, want 1", n)
	}
}

// Signing up while logged in ends the browser's old session, like login.
func TestSignupEndsTheBrowsersOldSession(t *testing.T) {
	st := newServiceTest(t)
	first := st.signup(t, uniqueEmail("first"))
	if _, err := st.svc.Signup(ctx, SignupInput{Email: uniqueEmail("second"), Password: goodPassword, FirstName: "Test", LastName: "Fan"}, first.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := st.sessions.Lookup(ctx, first.Token); !errors.Is(err, ErrNoSession) {
		t.Errorf("the old session: %v, want ended", err)
	}
}

// failingStore refuses every session.
type failingStore struct{ sessionStore }

func (failingStore) create(context.Context, []byte, int64, string, time.Time, time.Time, time.Time) (bool, error) {
	return false, errors.New("not this store")
}

// Signup stores the session through its own transaction, never through
// Sessions' usual store (outside the transaction): with that store broken,
// signup still works, and the session is there.
func TestSignupCreatesTheSessionInItsTransaction(t *testing.T) {
	st := newServiceTest(t)
	st.sessions.store = failingStore{st.repo}
	got := st.signup(t, uniqueEmail("in-tx"))
	if _, err := st.repo.get(ctx, hashToken(got.Token), time.Now()); err != nil {
		t.Errorf("the session: %v, want stored", err)
	}
}

// The account and its session are one transaction: when storing the
// session fails, Signup leaves no account behind, so the fan's retry
// signs up instead of answering 409 email_taken. The failure is real: a
// trigger refuses every new session, created inside the test's own
// transaction, so it vanishes with the rollback and no one else sees it.
// (Other tests writing sessions wait for this one meanwhile: the trigger
// locks the table.)
func TestSignupLeavesNoAccountWhenItsSessionFails(t *testing.T) {
	st := newServiceTest(t)
	for _, sql := range []string{
		`CREATE FUNCTION test_refuse_sessions() RETURNS trigger LANGUAGE plpgsql AS
		 $$ BEGIN RAISE EXCEPTION 'test: no new sessions'; END $$`,
		`CREATE TRIGGER test_refuse_sessions BEFORE INSERT ON sessions
		 FOR EACH ROW EXECUTE FUNCTION test_refuse_sessions()`,
	} {
		if _, err := st.tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	email := uniqueEmail("rollback")
	in := SignupInput{Email: email, Password: goodPassword, FirstName: "Roll", LastName: "Back"}

	if _, err := st.svc.Signup(ctx, in, ""); err == nil || errCode(err) != "" {
		t.Fatalf("Signup with sessions refused: %v, want a plain error (a 500)", err)
	}
	if _, err := st.repo.userByEmail(ctx, email); !errors.Is(err, errNoUser) {
		t.Fatalf("the account: %v, want none (rolled back with the session)", err)
	}

	if _, err := st.tx.Exec(ctx, `DROP TRIGGER test_refuse_sessions ON sessions`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.svc.Signup(ctx, in, ""); err != nil {
		t.Errorf("the retry: %v, want signed up (not 409)", err)
	}
}

func TestSignupRefusesATakenEmail(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("taken")
	st.signup(t, email)

	_, err := st.svc.Signup(ctx, SignupInput{Email: email, Password: goodPassword, FirstName: "Other", LastName: "Fan"}, "")
	if errCode(err) != "email_taken" || apperr.KindOf(err) != apperr.KindConflict {
		t.Errorf("err = %v, want 409 email_taken", err)
	}
}

func TestLoginWithTheRightPassword(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("login")
	signedUp := st.signup(t, email)

	got, err := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", "")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if got.User != signedUp.User || got.Token == signedUp.Token {
		t.Errorf("login = %+v, want the same user with a new token", got)
	}
	if _, err := st.sessions.Lookup(ctx, got.Token); err != nil {
		t.Errorf("the login's token: %v", err)
	}
}

// A wrong password and an email without an account get the same answer:
// a login must not reveal which emails have accounts.
func TestWrongPasswordAndUnknownEmailLookTheSame(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("same")
	st.signup(t, email)

	_, wrongPassword := st.svc.Login(ctx, email, "not the password at all", "203.0.113.7", "")
	_, noAccount := st.svc.Login(ctx, uniqueEmail("nobody"), goodPassword, "203.0.113.7", "")
	for name, err := range map[string]error{"wrong password": wrongPassword, "no account": noAccount} {
		if errCode(err) != "invalid_credentials" || apperr.KindOf(err) != apperr.KindUnauthorized {
			t.Errorf("%s: err = %v, want 401 invalid_credentials", name, err)
		}
	}
	if wrongPassword.Error() != noAccount.Error() {
		t.Errorf("the answers differ: %q and %q", wrongPassword, noAccount)
	}
}

// The agreed lockout: the 5th wrong password already answers login_locked
// (decided 2026-11-24), for the rest of the 15 minutes; even the right
// password is refused then, before any hashing. Emails without an account
// lock the same way (decided 2026-11-24), or the lockout itself would
// reveal which emails have accounts.
func TestLoginLocksOnTheFifthFailure(t *testing.T) {
	for name, hasAccount := range map[string]bool{"an account": true, "no account": false} {
		t.Run(name, func(t *testing.T) {
			st := newServiceTest(t)
			email := uniqueEmail("lock")
			if hasAccount {
				st.signup(t, email)
			}
			for i := 1; i <= 4; i++ {
				if _, err := st.svc.Login(ctx, email, "a wrong password", "203.0.113.7", ""); errCode(err) != "invalid_credentials" {
					t.Fatalf("failure %d: %v, want invalid_credentials", i, err)
				}
			}
			_, err := st.svc.Login(ctx, email, "a wrong password", "203.0.113.7", "")
			e, _ := apperr.As(err)
			if errCode(err) != "login_locked" || e.RetryAfter <= 14*time.Minute || e.RetryAfter > 15*time.Minute {
				t.Fatalf("5th failure: %v (retry after %s), want login_locked for about 15m", err, e.RetryAfter)
			}
			if _, err := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", ""); errCode(err) != "login_locked" {
				t.Errorf("the right password while locked: %v, want login_locked", err)
			}
		})
	}
}

// The lockout is per email + IP: another IP, or another email, is not
// locked (email alone would let anyone lock a fan out).
func TestLockoutIsPerEmailAndIP(t *testing.T) {
	st := newServiceTest(t)
	email, other := uniqueEmail("victim"), uniqueEmail("other")
	st.signup(t, email)
	st.signup(t, other)
	for range 5 {
		_, _ = st.svc.Login(ctx, email, "a wrong password", "198.51.100.1", "")
	}

	if _, err := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", ""); err != nil {
		t.Errorf("the same email from another IP: %v, want logged in", err)
	}
	if _, err := st.svc.Login(ctx, other, goodPassword, "198.51.100.1", ""); err != nil {
		t.Errorf("another email from the same IP: %v, want logged in", err)
	}
}

// The right password on the last allowed attempt (the 5th) still logs in.
func TestTheRightPasswordOnTheLastAttemptLogsIn(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("last")
	st.signup(t, email)
	for range 4 {
		_, _ = st.svc.Login(ctx, email, "a wrong password", "203.0.113.7", "")
	}
	if _, err := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", ""); err != nil {
		t.Errorf("the 5th attempt with the right password: %v, want logged in", err)
	}
}

// The review's burst: 30 parallel wrong logins for one email from one IP.
// Each is counted before any hashing, so exactly 5 passwords are compared
// (4 answer 401, the 5th login_locked) and the other 25 are refused at
// once, however many hashing slots are free. With the count taken after
// the check, every request passed "locked?" first, and 12 were compared.
//
// It runs on both lockouts (memory, and the real Redis when
// RATE_LIMIT_REDIS_URL is set), for an existing account and for an email
// without one, and counts the comparisons themselves, not only the
// answers.
func TestLoginBurstComparesAtMostTheAllowedPasswords(t *testing.T) {
	pool := testPool(t) // parallel queries: a transaction serves one at a time
	lockouts := map[string]func(t *testing.T) ratelimit.Lockout{
		"memory": func(*testing.T) ratelimit.Lockout { return ratelimit.NewMemoryLockout(100) },
		"redis":  testRedisLockout,
	}
	for lockoutName, newLockout := range lockouts {
		for _, hasAccount := range []bool{true, false} {
			t.Run(lockoutName+"/account="+strconv.FormatBool(hasAccount), func(t *testing.T) {
				lockout := newLockout(t)
				repo := NewRepository(pool)
				sessions, err := NewSessions(repo, nil, testReadLimit(), testLifetime, testTokenSecret, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				// 30 slots: no server_busy, so the lockout is the only limit.
				hasher := newPasswordHasher(cheapParams, 30)
				svc, err := NewService(repo, sessions, hasher, lockout, testPolicy, []byte(strings.Repeat("k", 32)))
				if err != nil {
					t.Fatal(err)
				}
				email := uniqueEmail("burst")
				if hasAccount {
					createCommittedUser(t, pool, repo, hasher, email)
				}
				if rl, ok := lockout.(*ratelimit.RedisLockout); ok {
					t.Cleanup(func() { _ = rl.Reset(context.Background(), svc.lockoutRule, svc.lockoutKey(email, "203.0.113.7")) })
				}

				var wrong, locked, other atomic.Int64
				start := make(chan struct{})
				var wg sync.WaitGroup
				for range 30 {
					wg.Go(func() {
						<-start
						_, err := svc.Login(ctx, email, "a guess", "203.0.113.7", "")
						switch errCode(err) {
						case "invalid_credentials":
							wrong.Add(1)
						case "login_locked":
							locked.Add(1)
						default:
							other.Add(1)
							t.Errorf("unexpected answer: %v", err)
						}
					})
				}
				close(start)
				wg.Wait()
				if n := hasher.compared.Load(); n != 5 {
					t.Errorf("%d passwords compared, want exactly 5", n)
				}
				if wrong.Load() != 4 || locked.Load() != 26 || other.Load() != 0 {
					t.Errorf("%d answered 401, %d login_locked, %d other; want 4, 26 and 0",
						wrong.Load(), locked.Load(), other.Load())
				}
			})
		}
	}
}

// testRedisLockout returns a lockout on the real limits Redis, or skips
// the test without RATE_LIMIT_REDIS_URL.
func testRedisLockout(t *testing.T) ratelimit.Lockout {
	t.Helper()
	url := os.Getenv("RATE_LIMIT_REDIS_URL")
	if url == "" {
		t.Skip("RATE_LIMIT_REDIS_URL not set; skipping test that needs the limits Redis")
	}
	client, err := redisx.NewClient(url, 30)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	warmRedis(t, client, 30)
	l := ratelimit.NewRedisLockout(client)
	if err := l.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return l
}

// warmRedis opens n connections first, so a burst doesn't time out while
// dialing them all at once.
func warmRedis(t *testing.T, client *redis.Client, n int) {
	t.Helper()
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() { _ = client.Ping(ctx).Err() })
	}
	wg.Wait()
}

// createCommittedUser stores a fan through the pool (committed, since the
// burst can't share a transaction) and deletes it when the test ends.
func createCommittedUser(t *testing.T, pool *pgxpool.Pool, repo *Repository, hasher *PasswordHasher, email string) {
	t.Helper()
	hash, err := hasher.Hash(goodPassword)
	if err != nil {
		t.Fatal(err)
	}
	u, err := repo.createUser(ctx, email, hash, "Burst", "Test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM users WHERE user_id = $1", u.ID) })
}

// spyLockout records whether Reset and Refund got a context the request
// can still cancel.
type spyLockout struct {
	ratelimit.Lockout
	resetCancellable, refundCancellable bool
}

func (s *spyLockout) Reset(ctx context.Context, rule ratelimit.LockoutRule, key string) error {
	s.resetCancellable = ctx.Done() != nil
	return s.Lockout.Reset(ctx, rule, key)
}

func (s *spyLockout) Refund(ctx context.Context, rule ratelimit.LockoutRule, key string) error {
	s.refundCancellable = ctx.Done() != nil
	return s.Lockout.Refund(ctx, rule, key)
}

// The reset after a login, and a refund, run even if the fan disconnects
// at that moment: neither may be cut short by the request's cancellation.
func TestResetAndRefundIgnoreTheRequestsCancellation(t *testing.T) {
	st := newServiceTest(t)
	spy := &spyLockout{Lockout: st.svc.lockout}
	st.svc.lockout = spy
	email := uniqueEmail("cancel")
	st.signup(t, email)

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if _, err := st.svc.Login(reqCtx, email, goodPassword, "203.0.113.7", ""); err != nil {
		t.Fatal(err)
	}
	var releases []func()
	for range 4 {
		release, _ := st.hasher.acquire()
		releases = append(releases, release)
	}
	_, _ = st.svc.Login(reqCtx, email, goodPassword, "203.0.113.7", "") // busy: refunded
	for _, release := range releases {
		release()
	}
	if spy.resetCancellable || spy.refundCancellable {
		t.Errorf("cancellable: reset %v, refund %v; want neither", spy.resetCancellable, spy.refundCancellable)
	}
}

// A successful login forgets the earlier failures.
func TestSuccessfulLoginResetsTheLockout(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("reset")
	st.signup(t, email)
	for range 4 {
		_, _ = st.svc.Login(ctx, email, "a wrong password", "203.0.113.7", "")
	}
	if _, err := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", ""); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		if _, err := st.svc.Login(ctx, email, "a wrong password", "203.0.113.7", ""); errCode(err) != "invalid_credentials" {
			t.Fatalf("failure %d after a success: %v, want the count to have started over", i, err)
		}
	}
}

// With every hashing slot busy, login answers server_busy at once, and the
// attempt is refunded: no password was checked, so it doesn't count.
func TestLoginWhenHashingIsBusy(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("busy")
	st.signup(t, email)

	var releases []func()
	for range 4 { // all of the test hasher's slots
		release, _ := st.hasher.acquire()
		releases = append(releases, release)
	}
	for range 6 {
		_, err := st.svc.Login(ctx, email, "a wrong password", "203.0.113.7", "")
		if errCode(err) != "server_busy" {
			t.Fatalf("err = %v, want server_busy", err)
		}
	}
	// An email without an account is hashed too (the dummy check that makes
	// it take as long as a real one), so it is just as busy.
	if _, err := st.svc.Login(ctx, uniqueEmail("nobody"), "a password", "203.0.113.7", ""); errCode(err) != "server_busy" {
		t.Errorf("unknown email while busy: %v, want server_busy (it must do the same work)", err)
	}
	for _, release := range releases {
		release()
	}
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 0 {
		t.Errorf("%d attempts left counted after 6 busy answers, want 0 (refunded)", n)
	}
	if _, err := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", ""); err != nil {
		t.Errorf("after the busy spell: %v, want logged in (busy answers are not failures)", err)
	}
}

// A password over the byte cap is a 400 before anything else: not hashed,
// not normalized, and not counted as an attempt. Signup refuses it too.
func TestTooLongPasswordIsRefusedFirst(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("long")
	st.signup(t, email)
	long := strings.Repeat("ﷺ", maxPasswordBytes) // expands under NFKC

	_, err := st.svc.Login(ctx, email, long, "203.0.113.7", "")
	if apperr.KindOf(err) != apperr.KindInvalid {
		t.Errorf("login: %v, want 400", err)
	}
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 0 {
		t.Errorf("%d attempts counted, want 0", n)
	}
	_, err = st.svc.Signup(ctx, SignupInput{Email: uniqueEmail("long2"), Password: long, FirstName: "Test", LastName: "Fan"}, "")
	if apperr.KindOf(err) != apperr.KindInvalid {
		t.Errorf("signup: %v, want 400", err)
	}
}

// changingStore changes the user's password just before the session is
// stored: the race CreateSession guards against.
type changingStore struct {
	sessionStore
	change func()
}

func (c changingStore) create(ctx context.Context, tokenHash []byte, userID int64, verifiedHash string,
	createdAt, expiresAt, absoluteExpiresAt time.Time) (bool, error) {
	c.change()
	return c.sessionStore.create(ctx, tokenHash, userID, verifiedHash, createdAt, expiresAt, absoluteExpiresAt)
}

// A password changed between the check and the session: 401, no session,
// and the attempt is refunded (the password was right a moment ago).
func TestLoginRacingAPasswordChange(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("race")
	fan := st.signup(t, email)
	st.sessions.store = changingStore{sessionStore: st.repo, change: func() {
		if _, err := st.queries.UpdateUserPasswordHash(ctx, db.UpdateUserPasswordHashParams{UserID: fan.User.ID, PasswordHash: "changed meanwhile"}); err != nil {
			t.Error(err)
		}
	}}

	_, err := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", "")
	if errCode(err) != "invalid_credentials" {
		t.Errorf("err = %v, want 401 invalid_credentials", err)
	}
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 0 {
		t.Errorf("%d attempts left counted, want 0 (refunded)", n)
	}
}

// A re-hash that can't run (every slot busy) never fails the login: the
// old hash stays, and is the one the session is created with.
func TestBusyRehashKeepsTheLogin(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("busy-rehash")
	old := newPasswordHasher(argon2Params{memory: 32, time: 2, threads: 1, saltLen: 16, keyLen: 32}, 1)
	oldHash, _ := old.Hash(goodPassword)
	if _, err := st.repo.createUser(ctx, email, oldHash, "Busy", "Rehash"); err != nil {
		t.Fatal(err)
	}
	account, err := st.repo.userByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}

	var releases []func()
	for range 4 {
		release, _ := st.hasher.acquire()
		releases = append(releases, release)
	}
	verified := st.svc.rehash(ctx, account, goodPassword)
	for _, release := range releases {
		release()
	}

	if verified != oldHash {
		t.Errorf("rehash returned another hash while busy, want the old one")
	}
	if stored, _ := st.queries.GetUserByEmail(ctx, email); stored.PasswordHash != oldHash {
		t.Error("the stored hash changed while hashing was busy")
	}
	if _, _, err := st.sessions.Create(ctx, account.ID, verified); err != nil {
		t.Errorf("the session with the old hash: %v, want created", err)
	}
}

// A hash made with older settings is replaced at login, and the session is
// made with the new one.
func TestLoginRehashesAnOldHash(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("rehash")
	old := newPasswordHasher(argon2Params{memory: 32, time: 2, threads: 1, saltLen: 16, keyLen: 32}, 1)
	oldHash, _ := old.Hash(goodPassword)
	if _, err := st.repo.createUser(ctx, email, oldHash, "Old", "Hash"); err != nil {
		t.Fatal(err)
	}

	got, err := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", "")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	stored, _ := st.queries.GetUserByEmail(ctx, email)
	if stored.PasswordHash == oldHash || !strings.HasPrefix(stored.PasswordHash, "$argon2id$v=19$m=64,t=1,p=1$") {
		t.Errorf("stored hash %q, want one with the current settings", stored.PasswordHash)
	}
	if _, err := st.sessions.Lookup(ctx, got.Token); err != nil {
		t.Errorf("the session after the re-hash: %v", err)
	}
}

// Logging in again on the same browser ends that browser's old session
// (decided 2026-11-24).
func TestLoginEndsTheBrowsersOldSession(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("again")
	first := st.signup(t, email)

	if _, err := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", first.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := st.sessions.Lookup(ctx, first.Token); !errors.Is(err, ErrNoSession) {
		t.Errorf("the old session: %v, want ended", err)
	}
}

func TestLogoutAndLogoutAll(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("logout")
	phone := st.signup(t, email)
	laptop, _ := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", "")
	tablet, _ := st.svc.Login(ctx, email, goodPassword, "203.0.113.7", "")

	// Logging out is always safe to repeat.
	for _, token := range []string{"", "not-a-token", phone.Token, phone.Token} {
		if err := st.svc.Logout(ctx, token); err != nil {
			t.Errorf("Logout(%q): %v", token, err)
		}
	}
	if _, err := st.sessions.Lookup(ctx, phone.Token); !errors.Is(err, ErrNoSession) {
		t.Error("the phone is still logged in")
	}

	// Another fan's session is left alone.
	other := st.signup(t, uniqueEmail("bystander"))

	if err := st.svc.LogoutAll(ctx, laptop.User.ID); err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"laptop": laptop.Token, "tablet": tablet.Token} {
		if _, err := st.sessions.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
			t.Errorf("%s still logged in after logout-all", name)
		}
	}
	if _, err := st.sessions.Lookup(ctx, other.Token); err != nil {
		t.Errorf("another fan's session: %v, want untouched", err)
	}
	// Repeating it is fine: there is nothing left to end.
	if err := st.svc.LogoutAll(ctx, laptop.User.ID); err != nil {
		t.Errorf("logout-all again: %v, want nil", err)
	}
}

// The lockout key holds no email: an HMAC with the server's secret, then
// the client's IP key.
func TestLockoutKeyHidesTheEmail(t *testing.T) {
	st := newServiceTest(t)
	key := st.svc.lockoutKey("fan@example.com", "203.0.113.7")
	if strings.Contains(key, "fan") || !strings.HasSuffix(key, ":203.0.113.7") || len(key) != 64+len(":203.0.113.7") {
		t.Errorf("key %q, want 64 hex characters of HMAC, then the IP", key)
	}
	if key != st.svc.lockoutKey("fan@example.com", "203.0.113.7") {
		t.Error("the key isn't stable")
	}
	other, _ := NewService(st.repo, st.sessions, st.hasher, ratelimit.NewMemoryLockout(1), testPolicy, []byte(strings.Repeat("x", 32)))
	if other.lockoutKey("fan@example.com", "203.0.113.7") == key {
		t.Error("another secret gives the same key: it isn't keyed")
	}
}

// testPool returns a pool on the test database (skipped without
// DATABASE_URL), for tests that run requests in parallel.
func testPool(t *testing.T) *pgxpool.Pool {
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
	return pool
}

func TestNewServiceRefusesAShortSecret(t *testing.T) {
	if _, err := NewService(nil, nil, nil, nil, testPolicy, make([]byte, 31)); err == nil {
		t.Error("a 31-byte secret was accepted")
	}
}
