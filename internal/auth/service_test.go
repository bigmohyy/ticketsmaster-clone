package auth

// The service against the real Postgres, each test in a rolled-back
// transaction (skipped without DATABASE_URL). Password hashing uses cheap
// settings so the tests stay fast; the lockout is in memory, except in the
// burst test, which also runs on the real limits Redis.

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/redisx"
)

const goodPassword = "correct horse battery staple"

var testPolicy = LockoutPolicy{Failures: 5, Duration: 15 * time.Minute, ChallengeFailures: 100, ChallengeWindow: 24 * time.Hour}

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
	svc, err := NewService(repo, sessions, hasher, ratelimit.NewMemoryLockout(100), ratelimit.NewMemoryCeiling(100), testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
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
	return name + "-" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36) + "@test.invalid"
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
	if _, err := st.svc.Login(ctx, LoginInput{Email: " " + strings.ToUpper(email), Password: goodPassword, Client: "203.0.113.7"}); err != nil {
		t.Errorf("login with the email as typed: %v", err)
	}
	// One lockout counter, however the email is typed.
	_, _ = st.svc.Login(ctx, LoginInput{Email: strings.ToUpper(email), Password: "a wrong password", Client: "203.0.113.7"})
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
	if _, err := st.repo.get(ctx, hashToken(got.Token), got.User.ID, time.Now()); err != nil {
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

	got, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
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

	_, wrongPassword := st.svc.Login(ctx, LoginInput{Email: email, Password: "not the password at all", Client: "203.0.113.7"})
	_, noAccount := st.svc.Login(ctx, LoginInput{Email: uniqueEmail("nobody"), Password: goodPassword, Client: "203.0.113.7"})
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
// never lock: nothing is counted for them (decided 2026-11-27, after
// review; see TestUnknownEmailLeavesNoLockoutKey).
func TestLoginLocksOnTheFifthFailure(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("lock")
	st.signup(t, email)
	for i := 1; i <= 4; i++ {
		if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"}); errCode(err) != "invalid_credentials" {
			t.Fatalf("failure %d: %v, want invalid_credentials", i, err)
		}
	}
	_, err := st.svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"})
	e, _ := apperr.As(err)
	if errCode(err) != "login_locked" || e.RetryAfter <= 14*time.Minute || e.RetryAfter > 15*time.Minute {
		t.Fatalf("5th failure: %v (retry after %s), want login_locked for about 15m", err, e.RetryAfter)
	}
	_, err = st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
	if e, _ := apperr.As(err); errCode(err) != "login_locked" || e.RetryAfter <= 14*time.Minute || e.RetryAfter > 15*time.Minute {
		t.Errorf("the right password while locked: %v, want login_locked for the rest of the window", err)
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
		_, _ = st.svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "198.51.100.1"})
	}

	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); err != nil {
		t.Errorf("the same email from another IP: %v, want logged in", err)
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: other, Password: goodPassword, Client: "198.51.100.1"}); err != nil {
		t.Errorf("another email from the same IP: %v, want logged in", err)
	}
}

// The right password on the last allowed attempt (the 5th) still logs in.
func TestTheRightPasswordOnTheLastAttemptLogsIn(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("last")
	st.signup(t, email)
	for range 4 {
		_, _ = st.svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"})
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); err != nil {
		t.Errorf("the 5th attempt with the right password: %v, want logged in", err)
	}
}

// Twelve wrong logins in a row for one account from one IP: exactly 5
// passwords are compared (4 answer 401, the 5th login_locked), and the
// other 7 are refused by the peek, before any hashing.
func TestTwelveTriesFromOneIPCompareFive(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("twelve")
	st.signup(t, email)
	compared := st.hasher.compared.Load()
	var codes []string
	for range 12 {
		_, err := st.svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"})
		codes = append(codes, errCode(err))
	}
	if n := st.hasher.compared.Load() - compared; n != 5 {
		t.Errorf("%d passwords compared, want 5", n)
	}
	want := []string{"invalid_credentials", "invalid_credentials", "invalid_credentials", "invalid_credentials"}
	for range 8 {
		want = append(want, "login_locked")
	}
	if strings.Join(codes, ",") != strings.Join(want, ",") {
		t.Errorf("answers %v, want 4 invalid_credentials then 8 login_locked", codes)
	}
}

// The review's burst: 30 parallel wrong logins for one email from one IP.
// Each is counted before any hashing, so exactly 5 passwords are compared
// (4 answer 401, the 5th login_locked) and the other 25 are refused at
// once, however many hashing slots are free. With the count taken after
// the check, every request passed "locked?" first, and 12 were compared.
//
// It runs on both lockouts (memory, and the real Redis when
// RATE_LIMIT_REDIS_URL is set), and counts the comparisons themselves, not
// only the answers. All 30 pass the peek before the lookup together; the
// atomic count after it is what holds them to 5. An email without an
// account is counted nowhere (decided 2026-11-27, after review): all 30
// get the dummy hash and a 401 (capped per IP by RATE_LIMIT_LOGIN), and no
// lockout key is left.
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
				// One store for both is fine here: nothing fills it.
				svc, err := NewService(repo, sessions, hasher, lockout, lockout, testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
				if err != nil {
					t.Fatal(err)
				}
				email := uniqueEmail("burst")
				if hasAccount {
					createCommittedUser(t, pool, repo, hasher, email)
				}
				if rl, ok := lockout.(*ratelimit.RedisLockout); ok {
					t.Cleanup(func() {
						_ = rl.Reset(context.Background(), svc.lockoutRule, svc.lockoutKey(email, "203.0.113.7"))
						_ = rl.Reset(context.Background(), svc.challengeRule, svc.emailKey(email))
					})
				}

				var wrong, locked, other atomic.Int64
				start := make(chan struct{})
				var wg sync.WaitGroup
				for range 30 {
					wg.Go(func() {
						<-start
						_, err := svc.Login(ctx, LoginInput{Email: email, Password: "a guess", Client: "203.0.113.7"})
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
				wantCompared, wantWrong, wantLocked := int64(5), int64(4), int64(26)
				if !hasAccount {
					wantCompared, wantWrong, wantLocked = 30, 30, 0
				}
				if n := hasher.compared.Load(); n != wantCompared {
					t.Errorf("%d passwords compared, want exactly %d", n, wantCompared)
				}
				if wrong.Load() != wantWrong || locked.Load() != wantLocked || other.Load() != 0 {
					t.Errorf("%d answered 401, %d login_locked, %d other; want %d, %d and 0",
						wrong.Load(), locked.Load(), other.Load(), wantWrong, wantLocked)
				}
				if !hasAccount {
					if a, err := lockout.Peek(ctx, svc.lockoutRule, svc.lockoutKey(email, "203.0.113.7")); err != nil || a.Count != 0 {
						t.Errorf("the lockout holds %+v, %v for an unknown email, want nothing", a, err)
					}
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
	client, err := redisx.NewClient(url, 30, redisx.WithDialTimeout(testRedisCallTimeout))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	warmRedis(t, client, 30)
	l := ratelimit.NewRedisLockout(client, ratelimit.WithCallTimeout(testRedisCallTimeout))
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
	if _, err := st.svc.Login(reqCtx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); err != nil {
		t.Fatal(err)
	}
	release := fillHasher(t, st.hasher)
	_, _ = st.svc.Login(reqCtx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}) // busy: refunded
	release()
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
		_, _ = st.svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"})
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"}); errCode(err) != "invalid_credentials" {
			t.Fatalf("failure %d after a success: %v, want the count to have started over", i, err)
		}
	}
}

// Busy answers refund both counts on the real limits Redis too: the
// refunds to 0 delete the keys, so none is left (skipped without
// RATE_LIMIT_REDIS_URL).
func TestLoginWhenHashingIsBusyLeavesNoRedisKey(t *testing.T) {
	st := newServiceTest(t)
	store := testRedisLockout(t)
	svc, err := NewService(st.repo, st.sessions, st.hasher, store, store, testPolicy,
		[]byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	email := uniqueEmail("busy-redis")
	st.signup(t, email)
	release := fillHasher(t, st.hasher)
	for range 3 {
		if _, err := svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"}); errCode(err) != "server_busy" {
			t.Fatalf("err = %v, want server_busy", err)
		}
	}
	release()
	assertNoRedisKey(t, "ratelimit:"+lockoutRuleName+":v1:"+svc.lockoutKey(email, "203.0.113.7"))
	assertNoRedisKey(t, "ratelimit:"+challengeRuleName+":v1:"+svc.emailKey(email))
}

// With every hashing slot busy, login answers server_busy at once, and the
// attempt is refunded: no password was checked, so it doesn't count.
func TestLoginWhenHashingIsBusy(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("busy")
	st.signup(t, email)

	release := fillHasher(t, st.hasher)
	for range 6 {
		_, err := st.svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"})
		if errCode(err) != "server_busy" {
			t.Fatalf("err = %v, want server_busy", err)
		}
	}
	// An email without an account is hashed too (the dummy check that makes
	// it take as long as a real one), so it is just as busy.
	if _, err := st.svc.Login(ctx, LoginInput{Email: uniqueEmail("nobody"), Password: "a password", Client: "203.0.113.7"}); errCode(err) != "server_busy" {
		t.Errorf("unknown email while busy: %v, want server_busy (it must do the same work)", err)
	}
	release()
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 0 {
		t.Errorf("%d attempts left counted after 6 busy answers, want 0 (refunded)", n)
	}
	if n := st.ceilingSoFar(t, email); n != 0 {
		t.Errorf("the ceiling holds %d attempts after 6 busy answers, want 0 (refunded too)", n)
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); err != nil {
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

	_, err := st.svc.Login(ctx, LoginInput{Email: email, Password: long, Client: "203.0.113.7"})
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

	_, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
	if errCode(err) != "invalid_credentials" {
		t.Errorf("err = %v, want 401 invalid_credentials", err)
	}
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 0 {
		t.Errorf("%d attempts left counted, want 0 (refunded)", n)
	}
	if n := st.ceilingSoFar(t, email); n != 0 {
		t.Errorf("the ceiling holds %d attempts, want 0 (refunded too)", n)
	}
}

// The right password, but the session can't be stored: a 500, and both
// attempts are refunded (the password was right, so it isn't a failure).
func TestLoginRefundsWhenTheSessionFails(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("no-session")
	st.signup(t, email)
	st.sessions.store = failingStore{st.repo}

	_, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
	if err == nil || errCode(err) != "" {
		t.Fatalf("err = %v, want an internal error", err)
	}
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 0 {
		t.Errorf("%d attempts left on the email + IP, want 0 (refunded)", n)
	}
	if n := st.ceilingSoFar(t, email); n != 0 {
		t.Errorf("the ceiling holds %d attempts, want 0 (refunded)", n)
	}
}

// testChangeLimit is the password-change limit at its defaults
// (RATE_LIMIT_PASSWORD_CHANGE 20/1h; the current-password lockout follows
// testPolicy, 5/15m), with stores of its own.
func testChangeLimit() PasswordChangeLimit {
	return PasswordChangeLimit{Changes: ratelimit.NewMemoryCeiling(100), Checks: ratelimit.NewMemoryCeiling(100),
		Rule: ratelimit.Rule{Limit: 20, Per: time.Hour}}
}

// fillHasher takes every free slot of h, so hashing answers busy, and
// returns a release that frees them (safe to call twice). t.Cleanup frees
// them too, so a test that stops early never leaves the hasher full.
func fillHasher(t *testing.T, h *PasswordHasher) (release func()) {
	t.Helper()
	var releases []func()
	for {
		r, err := h.acquire()
		if err != nil {
			break // every slot taken
		}
		releases = append(releases, r)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			for _, r := range releases {
				r()
			}
		})
	}
	t.Cleanup(release)
	return release
}

// failingAttempts is a Lockout whose Attempt always fails.
type failingAttempts struct{ ratelimit.Lockout }

func (failingAttempts) Attempt(context.Context, ratelimit.LockoutRule, string) (ratelimit.Attempt, error) {
	return ratelimit.Attempt{}, errors.New("ceiling store down")
}

// The ceiling's store fails (it has its own memory fallback, so only a bug
// gets here): a 500 before any hashing, and the email + IP attempt already
// counted is refunded.
func TestLoginRefundsTheLockoutWhenTheCeilingFails(t *testing.T) {
	st := newServiceTest(t)
	svc, err := NewService(st.repo, st.sessions, st.hasher, ratelimit.NewMemoryLockout(100),
		failingAttempts{ratelimit.NewMemoryCeiling(100)}, testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	st.svc = svc
	email := uniqueEmail("ceiling-down")
	st.signup(t, email)
	compared := st.hasher.compared.Load()

	if _, err := svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); err == nil || errCode(err) != "" {
		t.Fatalf("err = %v, want an internal error", err)
	}
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 0 {
		t.Errorf("%d attempts left on the email + IP, want 0 (refunded)", n)
	}
	if n := st.hasher.compared.Load() - compared; n != 0 {
		t.Errorf("%d passwords compared, want 0", n)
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

	release := fillHasher(t, st.hasher)
	verified := st.svc.rehash(ctx, account, goodPassword)
	release()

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

	got, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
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

	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7", OldToken: first.Token}); err != nil {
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
	laptop, _ := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
	tablet, _ := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})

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
	other, _ := NewService(st.repo, st.sessions, st.hasher, ratelimit.NewMemoryLockout(1), ratelimit.NewMemoryLockout(1), testPolicy, []byte(strings.Repeat("x", 32)), nil, testChangeLimit())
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
	if _, err := NewService(nil, nil, nil, nil, nil, testPolicy, make([]byte, 31), nil, testChangeLimit()); err == nil {
		t.Error("a 31-byte secret was accepted")
	}
}

// spyChallenges is a ChallengeVerifier that records what it was asked and
// answers ok, err.
type spyChallenges struct {
	mu    sync.Mutex
	calls []string // "token@ip"
	ok    bool
	err   error
}

func (s *spyChallenges) Verify(_ context.Context, token string, ip netip.Addr) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, token+"@"+ip.String())
	return s.ok, s.err
}

// newCeilingTest is a service test whose challenge ceiling is 3 failed
// logins per email, with challenges as its verifier.
func newCeilingTest(t *testing.T, challenges ChallengeVerifier) serviceTest {
	t.Helper()
	st := newServiceTest(t)
	policy := testPolicy
	policy.ChallengeFailures = 3
	svc, err := NewService(st.repo, st.sessions, st.hasher, ratelimit.NewMemoryLockout(100), ratelimit.NewMemoryCeiling(100), policy, []byte(strings.Repeat("k", 32)), challenges, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	st.svc = svc
	return st
}

// The challenge ceiling counts in its own store, never in the lockout's
// (decided 2026-11-27, after review): in one memory table, a flood of
// logins for random emails would fill it with 24-hour ceiling counts, and
// the evictions would hit the 15-minute lockouts, active ones too.
func TestChallengeCeilingHasItsOwnStore(t *testing.T) {
	st := newServiceTest(t)
	lockout, ceiling := ratelimit.NewMemoryLockout(100), ratelimit.NewMemoryCeiling(100)
	svc, err := NewService(st.repo, st.sessions, st.hasher, lockout, ceiling, testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		email := uniqueEmail("own-store" + strconv.Itoa(i))
		st.signup(t, email)
		_, _ = svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"})
	}
	if lockout.Len() != 3 || ceiling.Len() != 3 {
		t.Errorf("lockout table %d entries, ceiling table %d; want 3 each (one email + IP, one email per login)", lockout.Len(), ceiling.Len())
	}
}

// ceilingSoFar returns how many attempts the challenge ceiling holds for
// email, by counting one more and refunding it.
func (st serviceTest) ceilingSoFar(t *testing.T, email string) int {
	t.Helper()
	key := st.svc.emailKey(normalizeEmail(email))
	a, err := st.svc.ceiling.Attempt(ctx, st.svc.challengeRule, key)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.svc.ceiling.Refund(ctx, st.svc.challengeRule, key)
	return a.Count - 1
}

// A login for an email without an account leaves no ceiling count, in
// memory or in Redis (decided 2026-11-27, after review: option d), so
// made-up emails can't fill the ceiling's store. Its answer is unchanged:
// the same 401 as a wrong password, after the same hashing.
func TestUnknownEmailLeavesNoCeilingCount(t *testing.T) {
	stores := map[string]func(*testing.T) ratelimit.Lockout{
		"memory": func(*testing.T) ratelimit.Lockout { return ratelimit.NewMemoryCeiling(100) },
		"redis":  testRedisLockout,
	}
	for name, newStore := range stores {
		t.Run(name, func(t *testing.T) {
			st := newServiceTest(t)
			ceiling := newStore(t)
			svc, err := NewService(st.repo, st.sessions, st.hasher, ratelimit.NewMemoryLockout(100), ceiling,
				testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
			if err != nil {
				t.Fatal(err)
			}
			st.svc = svc
			email := uniqueEmail("nobody")
			for range 3 {
				_, err := svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
				if errCode(err) != "invalid_credentials" {
					t.Fatalf("unknown email: %v, want invalid_credentials", err)
				}
			}
			if m, ok := ceiling.(*ratelimit.MemoryLockout); ok && m.Len() != 0 {
				t.Errorf("%d ceiling windows after logins for an unknown email, want 0", m.Len())
			}
			if n := st.ceilingSoFar(t, email); n != 0 {
				t.Errorf("the ceiling holds %d attempts for an unknown email, want 0", n)
			}
			if name == "redis" {
				assertNoRedisKey(t, "ratelimit:"+challengeRuleName+":v1:"+svc.emailKey(email))
			}
		})
	}
}

// assertNoRedisKey fails if key exists in the limits Redis.
func assertNoRedisKey(t *testing.T, key string) {
	t.Helper()
	client, err := redisx.NewClient(os.Getenv("RATE_LIMIT_REDIS_URL"), 1, redisx.WithDialTimeout(testRedisCallTimeout))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if n, err := client.Exists(ctx, key).Result(); err != nil || n != 0 {
		t.Errorf("EXISTS = %d, %v; want the key absent", n, err)
	}
}

// A wrong password for a real email keeps its ceiling count, and each
// failure adds one, as before.
func TestRealEmailCeilingCountGrows(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("counted")
	st.signup(t, email)
	st.failFromManyIPs(t, email, 2)
	if n := st.ceilingSoFar(t, email); n != 2 {
		t.Errorf("ceiling count %d after 2 wrong passwords, want 2", n)
	}
}

// With the real policy (100 failures per email per 24h), the 101st login
// needs a challenge, even with the right password.
func TestChallengeAfter100Failures(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("hundred")
	st.signup(t, email)
	st.failFromManyIPs(t, email, 100)
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); errCode(err) != "login_challenge_required" {
		t.Errorf("after 100 failures: %v, want login_challenge_required", err)
	}
}

// In memory mode, a flood of logins for made-up emails leaves a victim's
// count at the ceiling in place: they never reach the ceiling's table.
func TestMadeUpEmailFloodKeepsTheVictimsCeiling(t *testing.T) {
	st := newServiceTest(t)
	policy := testPolicy
	policy.ChallengeFailures = 3
	ceiling := ratelimit.NewMemoryCeiling(5)
	svc, err := NewService(st.repo, st.sessions, st.hasher, ratelimit.NewMemoryLockout(1000), ceiling,
		policy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	st.svc = svc
	victim := uniqueEmail("victim")
	st.signup(t, victim)
	st.failFromManyIPs(t, victim, 3)
	for i := range 50 {
		_, _ = svc.Login(ctx, LoginInput{Email: uniqueEmail("flood" + strconv.Itoa(i)), Password: goodPassword, Client: "192.0.2.1"})
	}
	if ceiling.Len() != 1 {
		t.Errorf("%d ceiling windows after the flood, want only the victim's", ceiling.Len())
	}
	if _, err := svc.Login(ctx, LoginInput{Email: victim, Password: goodPassword, Client: "203.0.113.7"}); errCode(err) != "login_challenge_required" {
		t.Errorf("the victim after the flood: %v, want login_challenge_required (its count survived)", err)
	}
}

// A login for an email without an account leaves no email + IP lockout
// key, in memory or in Redis (decided 2026-11-27, after review): it is
// counted only after the lookup finds an account. So it never locks either,
// however often it is tried from one IP.
func TestUnknownEmailLeavesNoLockoutKey(t *testing.T) {
	stores := map[string]func(*testing.T) ratelimit.Lockout{
		"memory": func(*testing.T) ratelimit.Lockout { return ratelimit.NewMemoryLockout(100) },
		"redis":  testRedisLockout,
	}
	for name, newStore := range stores {
		t.Run(name, func(t *testing.T) {
			st := newServiceTest(t)
			lockout := newStore(t)
			svc, err := NewService(st.repo, st.sessions, st.hasher, lockout, ratelimit.NewMemoryCeiling(100),
				testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
			if err != nil {
				t.Fatal(err)
			}
			email := uniqueEmail("nobody")
			for i := 1; i <= 7; i++ {
				if _, err := svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); errCode(err) != "invalid_credentials" {
					t.Fatalf("login %d for an unknown email: %v, want invalid_credentials (never locked)", i, err)
				}
			}
			if m, ok := lockout.(*ratelimit.MemoryLockout); ok && m.Len() != 0 {
				t.Errorf("%d lockout windows after logins for an unknown email, want 0", m.Len())
			}
			if name == "redis" {
				assertNoRedisKey(t, "ratelimit:"+lockoutRuleName+":v1:"+svc.lockoutKey(email, "203.0.113.7"))
			}
		})
	}
}

// In memory mode, a flood of logins for made-up emails, from the very IP
// a real fan is locked out from, leaves that lockout in place, even in a
// table with room for 5: they never reach it.
func TestMadeUpEmailFloodKeepsARealLockout(t *testing.T) {
	st := newServiceTest(t)
	lockout := ratelimit.NewMemoryLockout(5)
	svc, err := NewService(st.repo, st.sessions, st.hasher, lockout, ratelimit.NewMemoryCeiling(100),
		testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	st.svc = svc
	victim := uniqueEmail("victim")
	st.signup(t, victim)
	for range 5 {
		_, _ = svc.Login(ctx, LoginInput{Email: victim, Password: "a wrong password", Client: "198.51.100.1"})
	}
	for i := range 50 {
		_, _ = svc.Login(ctx, LoginInput{Email: uniqueEmail("flood" + strconv.Itoa(i)), Password: goodPassword, Client: "198.51.100.1"})
	}
	if lockout.Len() != 1 {
		t.Errorf("%d lockout windows after the flood, want only the victim's", lockout.Len())
	}
	if _, err := svc.Login(ctx, LoginInput{Email: victim, Password: goodPassword, Client: "198.51.100.1"}); errCode(err) != "login_locked" {
		t.Errorf("the locked email + IP after the flood: %v, want login_locked (its lockout survived)", err)
	}
}

// countingDB counts the statements sent through it, and the transactions
// begun on it.
type countingDB struct {
	Conn
	n atomic.Int64
}

func (c *countingDB) Begin(ctx context.Context) (pgx.Tx, error) {
	c.n.Add(1)
	return c.Conn.Begin(ctx)
}

func (c *countingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.n.Add(1)
	return c.Conn.Exec(ctx, sql, args...)
}

func (c *countingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.n.Add(1)
	return c.Conn.Query(ctx, sql, args...)
}

func (c *countingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.n.Add(1)
	return c.Conn.QueryRow(ctx, sql, args...)
}

// A login for an email + IP that is already locked is refused by the peek,
// before the account lookup (decided 2026-11-27, after review): no Postgres
// read and no hashing, so a locked-out guesser costs one store call.
func TestLockedLoginReadsNoPostgres(t *testing.T) {
	st := newServiceTest(t)
	counter := &countingDB{Conn: st.tx}
	svc, err := NewService(NewRepository(counter), st.sessions, st.hasher, ratelimit.NewMemoryLockout(100), ratelimit.NewMemoryCeiling(100),
		testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	email := uniqueEmail("locked")
	st.signup(t, email)
	for range 5 {
		_, _ = svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "203.0.113.7"})
	}
	reads, compared := counter.n.Load(), st.hasher.compared.Load()
	if reads == 0 {
		t.Fatal("the counter saw no statement for 5 logins; it isn't wired in")
	}
	for range 3 {
		if _, err := svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); errCode(err) != "login_locked" {
			t.Fatalf("login while locked: %v, want login_locked", err)
		}
	}
	if n := counter.n.Load() - reads; n != 0 {
		t.Errorf("%d Postgres statements for 3 locked logins, want 0", n)
	}
	if n := st.hasher.compared.Load() - compared; n != 0 {
		t.Errorf("%d passwords compared for 3 locked logins, want 0", n)
	}
}

// failFromManyIPs makes n wrong-password logins for email, each from its
// own IP, so the email + IP lockout never trips: credential stuffing.
func (st serviceTest) failFromManyIPs(t *testing.T, email string, n int) {
	t.Helper()
	for i := range n {
		_, err := st.svc.Login(ctx, LoginInput{Email: email, Password: "a wrong password", Client: "198.51.100." + strconv.Itoa(i+1)})
		if errCode(err) != "invalid_credentials" {
			t.Fatalf("failure %d: %v, want invalid_credentials", i+1, err)
		}
	}
}

// The review's case: wrong passwords for one email from many IPs. Past the
// ceiling, a login without a challenge is refused with login_challenge_required,
// even with the right password, and checks no password; with a valid
// challenge it logs in, and the success resets the ceiling.
func TestChallengeCeilingPerEmail(t *testing.T) {
	st := newCeilingTest(t, DevChallenges{})
	email := uniqueEmail("stuffed")
	st.signup(t, email)
	st.failFromManyIPs(t, email, 3)

	_, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
	if errCode(err) != "login_challenge_required" {
		t.Fatalf("the right password over the ceiling, no challenge: %v, want login_challenge_required", err)
	}
	if e, _ := apperr.As(err); e.RetryAfter != 0 {
		t.Errorf("Retry-After %s, want none: waiting isn't the way through", e.RetryAfter)
	}
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 0 {
		t.Errorf("the refused login left %d attempts on its email + IP, want 0 (refunded)", n)
	}

	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7", ChallengeToken: DevChallengeToken}); err != nil {
		t.Fatalf("with the challenge: %v, want logged in", err)
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.8"}); err != nil {
		t.Errorf("after a success, no challenge: %v, want logged in (the ceiling was reset)", err)
	}
}

// A wrong challenge is refused like none, and refunded: refusals never pile
// up on the email + IP lockout, so they can't lock the fan out either.
func TestChallengeCeilingRefusalsAreRefunded(t *testing.T) {
	st := newCeilingTest(t, DevChallenges{})
	email := uniqueEmail("refund")
	st.signup(t, email)
	st.failFromManyIPs(t, email, 3)

	for i := range 10 {
		_, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7", ChallengeToken: "a forged token"})
		if errCode(err) != "login_challenge_required" {
			t.Fatalf("refusal %d: %v, want login_challenge_required (never login_locked)", i+1, err)
		}
	}
	if n := st.attemptsSoFar(t, email, "203.0.113.7"); n != 0 {
		t.Errorf("%d attempts left on the email + IP after 10 refusals, want 0", n)
	}
	if n := st.ceilingSoFar(t, email); n != 3 {
		t.Errorf("the ceiling holds %d attempts after 10 refusals, want 3 (the refusals refunded)", n)
	}
}

// A verifier that hangs is refused once the check's own deadline passes:
// login_challenge_required (fail closed), in about that deadline, not the
// request's.
func TestChallengeVerifierThatHangs(t *testing.T) {
	st := newCeilingTest(t, hangingChallenges{})
	st.svc.challengeTimeout = 50 * time.Millisecond
	email := uniqueEmail("hangs")
	st.signup(t, email)
	st.failFromManyIPs(t, email, 3)
	logs := captureLogs(t)

	// The request has its own 3s deadline, like REQUEST_TIMEOUT: without
	// the check's own one, the login would wait until then, and fail this
	// test in seconds rather than hang it.
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := st.svc.Login(reqCtx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7", ChallengeToken: "t"})
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %s, want about the 50ms deadline", took)
	}
	if errCode(err) != "login_challenge_required" {
		t.Errorf("err = %v, want login_challenge_required", err)
	}
	if !strings.Contains(logs.String(), "login challenge check failed") {
		t.Errorf("log %q, want the failed check", logs.String())
	}
}

// hangingChallenges never answers until its context ends.
type hangingChallenges struct{}

func (hangingChallenges) Verify(ctx context.Context, _ string, _ netip.Addr) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// The ceiling counts the email after normalizing it, so case and spaces
// don't give an attacker fresh counts.
func TestChallengeCeilingNormalizesTheEmail(t *testing.T) {
	st := newCeilingTest(t, DevChallenges{})
	email := uniqueEmail("norm")
	st.signup(t, email)
	st.failFromManyIPs(t, strings.ToUpper(email), 1)
	st.failFromManyIPs(t, " "+email+" ", 1)
	st.failFromManyIPs(t, email, 1)

	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); errCode(err) != "login_challenge_required" {
		t.Errorf("after 3 failures under 3 spellings: %v, want login_challenge_required", err)
	}
}

// Under the ceiling the verifier is never asked, even with a token; over
// it, it gets the token and the client's address. It fails closed: a
// verifier that can't be reached, a refused token, or no verifier at all
// is login_challenge_required, and the failure is logged.
func TestChallengeVerifierUse(t *testing.T) {
	spy := &spyChallenges{ok: true}
	st := newCeilingTest(t, spy)
	email := uniqueEmail("spy")
	st.signup(t, email)
	ip := netip.MustParseAddr("203.0.113.7")

	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7", RemoteIP: ip, ChallengeToken: "t"}); err != nil {
		t.Fatal(err)
	}
	if len(spy.calls) != 0 {
		t.Errorf("verifier asked %v under the ceiling, want never", spy.calls)
	}

	st.failFromManyIPs(t, email, 3)
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7", RemoteIP: ip, ChallengeToken: "t"}); err != nil {
		t.Fatalf("over the ceiling with an accepted token: %v", err)
	}
	if len(spy.calls) != 1 || spy.calls[0] != "t@203.0.113.7" {
		t.Errorf("verifier calls %v, want the token and the client's address once", spy.calls)
	}

	logs := captureLogs(t)
	st.failFromManyIPs(t, email, 3)
	spy.ok, spy.err = false, errors.New("provider unreachable")
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7", ChallengeToken: "t"}); errCode(err) != "login_challenge_required" {
		t.Errorf("verifier down: %v, want login_challenge_required (fail closed)", err)
	}
	if !strings.Contains(logs.String(), "login challenge check failed") {
		t.Errorf("log %q, want the failed check", logs.String())
	}

	none := newCeilingTest(t, nil)
	other := uniqueEmail("none")
	none.signup(t, other)
	none.failFromManyIPs(t, other, 3)
	if _, err := none.svc.Login(ctx, LoginInput{Email: other, Password: goodPassword, Client: "203.0.113.7", ChallengeToken: DevChallengeToken}); errCode(err) != "login_challenge_required" {
		t.Errorf("no verifier: %v, want login_challenge_required", err)
	}
}

// deadlineChallenges records the deadline its Verify was given.
type deadlineChallenges struct {
	deadline    time.Time
	hasDeadline bool
}

func (d *deadlineChallenges) Verify(ctx context.Context, _ string, _ netip.Addr) (bool, error) {
	d.deadline, d.hasDeadline = ctx.Deadline()
	return true, nil
}

// The challenge check has its own deadline of challengeVerifyTimeout (3s,
// decided 2026-11-27, after review), even when the request has none: a
// slow provider can't hold a login for the whole request timeout.
func TestChallengeVerifierHasItsOwnDeadline(t *testing.T) {
	spy := &deadlineChallenges{}
	st := newCeilingTest(t, spy)
	email := uniqueEmail("deadline")
	st.signup(t, email)
	st.failFromManyIPs(t, email, 3)
	start := time.Now()
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7", ChallengeToken: "t"}); err != nil {
		t.Fatal(err)
	}
	if !spy.hasDeadline || spy.deadline.After(time.Now().Add(challengeVerifyTimeout)) || spy.deadline.Before(start.Add(challengeVerifyTimeout)) {
		t.Errorf("Verify's deadline %v (set: %v), want %s after the check started", spy.deadline, spy.hasDeadline, challengeVerifyTimeout)
	}
}

// NewService needs a usable challenge ceiling.
func TestNewServiceNeedsAChallengeCeiling(t *testing.T) {
	for name, policy := range map[string]LockoutPolicy{
		"no failures": {Failures: 5, Duration: time.Minute, ChallengeWindow: time.Hour},
		"no window":   {Failures: 5, Duration: time.Minute, ChallengeFailures: 100},
		// Positive, but below the stores' 1s minimum: every login would fail.
		"a sub-second window":         {Failures: 5, Duration: time.Minute, ChallengeFailures: 100, ChallengeWindow: 500 * time.Millisecond},
		"no lockout failures":         {Duration: time.Minute, ChallengeFailures: 100, ChallengeWindow: time.Hour},
		"a sub-second lockout window": {Failures: 5, Duration: 500 * time.Millisecond, ChallengeFailures: 100, ChallengeWindow: time.Hour},
	} {
		if _, err := NewService(nil, nil, nil, nil, nil, policy, make([]byte, 32), nil, testChangeLimit()); err == nil {
			t.Errorf("%s: no error, want the policy refused", name)
		}
	}
}
