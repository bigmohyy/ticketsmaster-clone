package auth

// GET and PATCH /me: the service against the real Postgres, each test in a
// rolled-back transaction (skipped without DATABASE_URL), and the handlers
// over HTTP.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

const newGoodPassword = "a brand new passphrase for this account"

func ptr(s string) *string { return &s }

// changeInput is a password change from goodPassword to newPassword.
func changeInput(newPassword string) UpdateMeInput {
	return UpdateMeInput{NewPassword: ptr(newPassword), CurrentPassword: ptr(goodPassword)}
}

// changesSoFar returns how many password-change tries svc holds for
// userID (PasswordChangeLimit), without counting one.
func changesSoFar(t *testing.T, svc *Service, userID int64) int {
	t.Helper()
	a, err := svc.changes.Peek(ctx, svc.changeRule, strconv.FormatInt(userID, 10))
	if err != nil {
		t.Fatal(err)
	}
	return a.Count
}

// serviceWith is a service like st's, at the default limits, on conn
// (st's transaction, or a hookConn over it), with the given change and
// check stores.
func serviceWith(t *testing.T, st serviceTest, conn Conn, changes, checks ratelimit.Lockout) *Service {
	t.Helper()
	svc, err := NewService(NewRepository(conn), st.sessions, st.hasher, ratelimit.NewMemoryLockout(100), ratelimit.NewMemoryCeiling(100),
		testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{},
		PasswordChangeLimit{Changes: changes, Checks: checks, Rule: testChangeLimit().Rule})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// checksSoFar returns how many current-password attempts svc's lockout
// holds for userID, without counting one.
func checksSoFar(t *testing.T, svc *Service, userID int64) int {
	t.Helper()
	a, err := svc.checks.Peek(ctx, svc.passwordCheckRule, strconv.FormatInt(userID, 10))
	if err != nil {
		t.Fatal(err)
	}
	return a.Count
}

// passwordChecksSoFar is checksSoFar for st's own service.
func (st serviceTest) passwordChecksSoFar(t *testing.T, userID int64) int {
	t.Helper()
	return checksSoFar(t, st.svc, userID)
}

// Me returns the fan's account; a user ID without an account (a session
// can't have one: the foreign key) is 401, like no session.
func TestMe(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("me"))
	got, err := st.svc.Me(ctx, fan.User.ID)
	if err != nil || got != fan.User {
		t.Errorf("Me = %+v, %v; want %+v", got, err, fan.User)
	}
	if _, err := st.svc.Me(ctx, fan.User.ID+1_000_000); errCode(err) != "unauthenticated" {
		t.Errorf("Me for no account: %v, want unauthenticated", err)
	}
}

// Names change without a password, trimmed, and leave every session alone.
func TestUpdateMeNames(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("names"))
	got, err := st.svc.UpdateMe(ctx, fan.User.ID, UpdateMeInput{FirstName: ptr("  Ada ")})
	if err != nil {
		t.Fatal(err)
	}
	if got.User.FirstName != "Ada" || got.User.LastName != fan.User.LastName || got.Token != "" {
		t.Errorf("UpdateMe = %+v; want first name Ada, last name kept, no new session", got)
	}
	if _, err := st.sessions.Lookup(ctx, fan.Token); err != nil {
		t.Errorf("the session after a name change: %v, want kept", err)
	}
	if _, err := st.svc.UpdateMe(ctx, fan.User.ID, UpdateMeInput{}); errCode(err) != "nothing_to_change" {
		t.Errorf("nothing to change: %v, want nothing_to_change", err)
	}
}

// A password change: the new password logs in, the old one doesn't, and
// every session of the fan has ended, this one included (decided
// 2026-11-28, option 4B), replaced by the new one in the result.
func TestPasswordChange(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("change")
	fan := st.signup(t, email)
	other, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
	if err != nil {
		t.Fatal(err)
	}

	got, err := st.svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword))
	if err != nil {
		t.Fatal(err)
	}
	if got.Token == "" || got.User != fan.User {
		t.Fatalf("UpdateMe = %+v; want the user unchanged and a new session", got)
	}
	for name, token := range map[string]string{"this session": fan.Token, "another device": other.Token} {
		if _, err := st.sessions.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
			t.Errorf("%s after the change: %v, want ended", name, err)
		}
	}
	if s, err := st.sessions.Lookup(ctx, got.Token); err != nil || s.UserID != fan.User.ID {
		t.Errorf("the new session: %+v, %v; want the fan's", s, err)
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.8"}); errCode(err) != "invalid_credentials" {
		t.Errorf("the old password: %v, want invalid_credentials", err)
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: newGoodPassword, Client: "203.0.113.8"}); err != nil {
		t.Errorf("the new password: %v, want logged in", err)
	}
}

// Names and a password in one request: both applied, and the new password
// is checked against the names the account will have.
func TestPasswordChangeWithNames(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("both"))

	in := changeInput("zebedee likes long walks home")
	in.FirstName = ptr("Zebedee")
	if _, err := st.svc.UpdateMe(ctx, fan.User.ID, in); errCode(err) != "validation_failed" {
		t.Fatalf("a new password holding the new first name: %v, want validation_failed", err)
	}
	if n := st.passwordChecksSoFar(t, fan.User.ID); n != 0 {
		t.Errorf("%d current-password attempts counted for a refused new password, want 0", n)
	}

	in = changeInput(newGoodPassword)
	in.FirstName, in.LastName = ptr("Grace"), ptr("Hopper")
	got, err := st.svc.UpdateMe(ctx, fan.User.ID, in)
	if err != nil || got.User.FirstName != "Grace" || got.User.LastName != "Hopper" || got.Token == "" {
		t.Errorf("UpdateMe = %+v, %v; want both names and a new session", got, err)
	}
}

// Wrong current passwords: 403, counted per user; the 5th already answers
// password_check_locked (like login_locked), and then even the right one
// is refused, before any hashing (decided 2026-11-28, option 1A). The
// password is never changed.
func TestPasswordChangeWrongCurrentPassword(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("wrong")
	fan := st.signup(t, email)
	wrong := UpdateMeInput{NewPassword: ptr(newGoodPassword), CurrentPassword: ptr("not the current password at all")}
	for i := 1; i <= 4; i++ {
		_, err := st.svc.UpdateMe(ctx, fan.User.ID, wrong)
		if errCode(err) != "wrong_current_password" || apperr.KindOf(err) != apperr.KindForbidden {
			t.Fatalf("wrong %d: %v, want 403 wrong_current_password", i, err)
		}
	}
	_, err := st.svc.UpdateMe(ctx, fan.User.ID, wrong)
	if e, _ := apperr.As(err); errCode(err) != "password_check_locked" || e.RetryAfter <= 14*time.Minute || e.RetryAfter > 15*time.Minute {
		t.Fatalf("5th wrong: %v, want password_check_locked for about 15m", err)
	}
	compared := st.hasher.compared.Load()
	if _, err := st.svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword)); errCode(err) != "password_check_locked" {
		t.Errorf("the right password while locked: %v, want password_check_locked", err)
	}
	if n := st.hasher.compared.Load() - compared; n != 0 {
		t.Errorf("%d passwords compared while locked, want 0", n)
	}
	if _, err := st.sessions.Lookup(ctx, fan.Token); err != nil {
		t.Errorf("the session after refused changes: %v, want kept", err)
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); err != nil {
		t.Errorf("the unchanged password: %v, want logged in", err)
	}
}

// A right current password resets the count.
func TestPasswordChangeResetsTheCount(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("reset"))
	wrong := UpdateMeInput{NewPassword: ptr(newGoodPassword), CurrentPassword: ptr("not the current password at all")}
	for range 3 {
		_, _ = st.svc.UpdateMe(ctx, fan.User.ID, wrong)
	}
	if _, err := st.svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword)); err != nil {
		t.Fatal(err)
	}
	if n := st.passwordChecksSoFar(t, fan.User.ID); n != 0 {
		t.Errorf("%d attempts after a right password, want 0 (reset)", n)
	}
}

// The new password equal to the current one: 400, nothing counted or
// hashed (decided 2026-11-28, option 6A).
func TestPasswordChangeToTheSamePassword(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("same"))
	compared := st.hasher.compared.Load()
	if _, err := st.svc.UpdateMe(ctx, fan.User.ID, changeInput(goodPassword)); errCode(err) != "same_password" {
		t.Errorf("err = %v, want same_password", err)
	}
	if n := st.passwordChecksSoFar(t, fan.User.ID); n != 0 || st.hasher.compared.Load() != compared {
		t.Errorf("%d attempts counted, %d compared; want neither", n, st.hasher.compared.Load()-compared)
	}
}

// Hashing busy: 429 server_busy, the attempt refunded, nothing changed.
func TestPasswordChangeWhenHashingIsBusy(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("busy-change")
	fan := st.signup(t, email)
	release := fillHasher(t, st.hasher)
	_, err := st.svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword))
	release()
	if errCode(err) != "server_busy" {
		t.Fatalf("err = %v, want server_busy", err)
	}
	if n := st.passwordChecksSoFar(t, fan.User.ID); n != 0 {
		t.Errorf("%d attempts left counted, want 0 (refunded)", n)
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); err != nil {
		t.Errorf("the unchanged password: %v, want logged in", err)
	}
}

// The password change writes only over the hash it checked: if another
// change landed in between, nothing is written (the service then checks
// the current password again: TestPasswordChangeAfterAReHash and
// TestPasswordChangeRacingAnotherChange).
func TestChangePasswordOnlyOverTheCheckedHash(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("stale")
	fan := st.signup(t, email)
	changed, err := st.repo.changePassword(ctx, fan.User.ID, "a hash that is no longer stored", "new hash")
	if err != nil || changed {
		t.Fatalf("changePassword over a stale hash = %v, %v; want nothing changed", changed, err)
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"}); err != nil {
		t.Errorf("the password after a refused change: %v, want unchanged", err)
	}
}

// hookConn is a Conn whose transactions run hooks at exact points of the
// real service code: beforeBegin before each transaction begins (n counts
// them from 1), afterFirst after the first statement inside each one. It
// is how the tests below make another device, or a racing login, act in
// the middle of a password change, without any test machinery in the
// production Service.
type hookConn struct {
	Conn
	beforeBegin func(n int)
	afterFirst  func()
	begun       int
	// failQuery makes every QueryRow outside a transaction whose SQL
	// contains it fail (e.g. "GetUserPasswordHash"); failBegin makes every
	// transaction fail to begin: database errors at exact points.
	failQuery string
	failExec  string // the same, for an Exec outside a transaction
	failBegin bool
	// failCommit commits, then reports an error: a commit whose result
	// the caller can't know (the connection lost during COMMIT).
	failCommit bool
}

// errHook is the database error hookConn injects.
var errHook = errors.New("hookConn: injected database error")

func (c *hookConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if c.failQuery != "" && strings.Contains(sql, c.failQuery) {
		return errRow{}
	}
	return c.Conn.QueryRow(ctx, sql, args...)
}

func (c *hookConn) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if c.failExec != "" && strings.Contains(sql, c.failExec) {
		return pgconn.CommandTag{}, errHook
	}
	return c.Conn.Exec(ctx, sql, args...)
}

// errRow is a row whose Scan fails with errHook.
type errRow struct{}

func (errRow) Scan(...any) error { return errHook }

func (c *hookConn) Begin(ctx context.Context) (pgx.Tx, error) {
	c.begun++
	if c.beforeBegin != nil {
		c.beforeBegin(c.begun)
	}
	if c.failBegin {
		return nil, errHook
	}
	tx, err := c.Conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &hookTx{Tx: tx, afterFirst: c.afterFirst, failCommit: c.failCommit}, nil
}

// hookTx runs afterFirst once, right after its first statement has run.
// (Every statement of the password change's transaction is an Exec or a
// Query, which run when called; a QueryRow would only run at its Scan.)
type hookTx struct {
	pgx.Tx
	afterFirst func()
	fired      bool
	failCommit bool
}

func (t *hookTx) Commit(ctx context.Context) error {
	if err := t.Tx.Commit(ctx); err != nil || !t.failCommit {
		return err
	}
	return errHook
}

func (t *hookTx) fire() {
	if !t.fired && t.afterFirst != nil {
		t.fired = true
		t.afterFirst()
	}
}

func (t *hookTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := t.Tx.Exec(ctx, sql, args...)
	t.fire()
	return tag, err
}

func (t *hookTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := t.Tx.Query(ctx, sql, args...)
	t.fire()
	return rows, err
}

func (t *hookTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := t.Tx.QueryRow(ctx, sql, args...)
	t.fire()
	return row
}

// hookedService is st's service on a hookConn over st's transaction.
func hookedService(t *testing.T, st serviceTest) (*Service, *hookConn) {
	t.Helper()
	hook := &hookConn{Conn: st.tx}
	svc, err := NewService(NewRepository(hook), st.sessions, st.hasher, ratelimit.NewMemoryLockout(100), ratelimit.NewMemoryCeiling(100),
		testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	return svc, hook
}

// The required order, checked on the real service code (found in review,
// 2026-11-28: the query-level test runs the statements in its own order,
// and moving the session delete first in the service passed every test).
// Right after the first statement of the password change's transaction, a
// login that verified the old password creates its session on another
// connection. With the hash updated first, that login waits for the
// change's row lock, then finds the new hash and creates nothing. With the
// delete first, its session would be committed after the delete and
// survive the change: this test fails.
func TestPasswordChangeOrderStopsARacingLogin(t *testing.T) {
	pool := testPool(t) // the race needs two connections and committed rows
	hasher := newPasswordHasher(cheapParams, 4)
	plain := NewRepository(pool)
	email := uniqueEmail("order")
	createCommittedUser(t, pool, plain, hasher, email)
	account, err := plain.userByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}

	hook := &hookConn{Conn: pool}
	repo := NewRepository(hook)
	sessions, err := NewSessions(repo, nil, testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(repo, sessions, hasher, ratelimit.NewMemoryLockout(100), ratelimit.NewMemoryCeiling(100),
		testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}

	racing := hashToken("racing-login-" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36))
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var pid int32
	if err := conn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	created := make(chan error, 1)
	hook.afterFirst = func() {
		go func() {
			now := time.Now()
			_, err := db.New(conn).CreateSession(ctx, db.CreateSessionParams{
				TokenHash: racing, UserID: account.ID, VerifiedHash: account.PasswordHash,
				CreatedAt: now, ExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(2 * time.Hour),
			})
			created <- err
		}()
		waitBlockedOrDone(t, pool, pid, created)
	}

	if _, err := svc.UpdateMe(ctx, account.ID, changeInput(newGoodPassword)); err != nil {
		t.Fatalf("UpdateMe: %v", err)
	}
	if err := <-created; err != nil {
		t.Fatalf("the racing login's CreateSession: %v", err)
	}
	if _, err := plain.get(ctx, racing, account.ID, time.Now()); !errors.Is(err, ErrNoSession) {
		t.Errorf("a session made with the old password survived the change (err = %v); want none", err)
	}
}

// waitBlockedOrDone returns once the backend pid waits for a lock, or done
// has an answer (which it puts back).
func waitBlockedOrDone(t *testing.T, pool *pgxpool.Pool, pid int32, done chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			done <- err
			return
		default:
		}
		var waiting *string
		if err := pool.QueryRow(ctx, "SELECT wait_event_type FROM pg_stat_activity WHERE pid = $1", pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting != nil && *waiting == "Lock" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the racing login neither blocked nor finished")
}

// A login re-hashes the same password (new hash settings) between this
// change's check and its write: the hash changed, the password didn't. The
// change re-checks the current password against the new hash, and it
// matches, so it goes through (decided 2026-11-28, after review), instead
// of answering a false wrong_current_password.
func TestPasswordChangeAfterAReHash(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("rehashed")
	fan := st.signup(t, email)
	svc, hook := hookedService(t, st)
	hook.beforeBegin = func(n int) {
		if n == 1 {
			rehashTo(t, st, fan.User.ID, goodPassword)
		}
	}
	if _, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword)); err != nil {
		t.Fatalf("UpdateMe after a re-hash: %v, want the change made", err)
	}
	// The re-check is exempt from the current-password lockout (decided
	// 2026-11-30): the right password leaves no attempt behind.
	if n := checksSoFar(t, svc, fan.User.ID); n != 0 {
		t.Errorf("%d password checks after the retry, want 0 (the re-check isn't counted)", n)
	}
	if _, err := st.svc.Login(ctx, LoginInput{Email: email, Password: newGoodPassword, Client: "203.0.113.7"}); err != nil {
		t.Errorf("the new password: %v, want logged in", err)
	}
}

// Another device changes the password between this change's check and its
// write: the re-check doesn't match, so wrong_current_password is true now.
// Nothing is written and no session ends.
func TestPasswordChangeRacingAnotherChange(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("two-changes"))
	svc, hook := hookedService(t, st)
	hook.beforeBegin = func(n int) {
		if n == 1 {
			rehashTo(t, st, fan.User.ID, "another device's new passphrase")
		}
	}
	if _, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword)); errCode(err) != "wrong_current_password" {
		t.Errorf("err = %v, want wrong_current_password", err)
	}
	if _, err := st.sessions.Lookup(ctx, fan.Token); err != nil {
		t.Errorf("the session: %v, want kept (this change was refused)", err)
	}
}

// Re-hashed again during the retry: 409 password_change_conflict, nothing
// written; the fan tries again.
func TestPasswordChangeReHashedTwice(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("rehashed-twice"))
	svc, hook := hookedService(t, st)
	hook.beforeBegin = func(int) { rehashTo(t, st, fan.User.ID, goodPassword) }
	_, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword))
	if errCode(err) != "password_change_conflict" || apperr.KindOf(err) != apperr.KindConflict {
		t.Errorf("err = %v, want 409 password_change_conflict", err)
	}
	if hook.begun != 2 {
		t.Errorf("%d transactions, want 2 (one retry)", hook.begun)
	}
	if n := changesSoFar(t, svc, fan.User.ID); n != 1 {
		t.Errorf("%d tries counted after a conflict, want 1 (it hashed)", n)
	}
}

// Another tab changes the names after this change's validation read and
// before its transaction: the response shows the names that are stored,
// not the ones read before the hashing (found in review, 2026-11-29).
func TestPasswordChangeReturnsTheStoredNames(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("names-meanwhile"))
	svc, hook := hookedService(t, st)
	hook.beforeBegin = func(n int) {
		if n == 1 {
			if _, err := st.repo.updateNames(ctx, fan.User.ID, ptr("Other"), ptr("Tab")); err != nil {
				t.Fatal(err)
			}
		}
	}
	result, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword))
	if err != nil {
		t.Fatal(err)
	}
	if result.User.FirstName != "Other" || result.User.LastName != "Tab" {
		t.Errorf("names %q %q, want the stored Other Tab", result.User.FirstName, result.User.LastName)
	}
}

// An account gone during the change (accounts can't be deleted yet) is 401
// on the retry, not a 500 (found in review, 2026-11-29).
func TestPasswordChangeForAnAccountDeletedMeanwhile(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("deleted-meanwhile"))
	svc, hook := hookedService(t, st)
	hook.beforeBegin = func(n int) {
		if n == 1 {
			if _, err := st.tx.Exec(ctx, "DELETE FROM users WHERE user_id = $1", fan.User.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword)); apperr.KindOf(err) != apperr.KindUnauthorized {
		t.Errorf("err = %v, want 401", err)
	}
}

// rehashTo stores a fresh hash of password for userID: a login re-hashing
// the same password, or, for another password, a change on another device.
func rehashTo(t *testing.T, st serviceTest, userID int64, password string) {
	t.Helper()
	hash, err := st.hasher.Hash(password)
	if err == nil {
		_, err = st.queries.UpdateUserPasswordHash(ctx, db.UpdateUserPasswordHashParams{UserID: userID, PasswordHash: hash})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Each user's password change attempts are limited, at the default 20 an
// hour (decided 2026-11-30): past the limit, 429 rate_limited before any
// hashing, and a success doesn't reset it. Name changes aren't counted.
func TestPasswordChangeLimit(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("limited"))
	svc := st.svc
	limit := testChangeLimit().Rule.Limit
	current, next := goodPassword, newGoodPassword
	for i := 1; i <= limit; i++ { // A → B → A → …: every one succeeds
		if _, err := svc.UpdateMe(ctx, fan.User.ID, UpdateMeInput{NewPassword: ptr(next), CurrentPassword: ptr(current)}); err != nil {
			t.Fatalf("change %d: %v", i, err)
		}
		current, next = next, current
	}
	compared := st.hasher.compared.Load()
	_, err := svc.UpdateMe(ctx, fan.User.ID, UpdateMeInput{NewPassword: ptr(next), CurrentPassword: ptr(current)})
	if e, _ := apperr.As(err); errCode(err) != "rate_limited" || e.RetryAfter <= 0 || !strings.Contains(e.Message, "attempts") {
		t.Fatalf("change %d: %v, want 429 rate_limited (too many attempts) with Retry-After", limit+1, err)
	}
	if n := st.hasher.compared.Load() - compared; n != 0 {
		t.Errorf("%d passwords compared past the limit, want 0", n)
	}
	if _, err := svc.UpdateMe(ctx, fan.User.ID, UpdateMeInput{FirstName: ptr("Still")}); err != nil {
		t.Errorf("a name change past the password limit: %v, want allowed", err)
	}
}

// cancelAfterAttempt is a Lockout that cancels the request right after
// counting: the fan leaving once the try is counted, before anything ran.
type cancelAfterAttempt struct {
	ratelimit.Lockout
	cancel context.CancelFunc
}

func (c cancelAfterAttempt) Attempt(ctx context.Context, rule ratelimit.LockoutRule, key string) (ratelimit.Attempt, error) {
	a, err := c.Lockout.Attempt(ctx, rule, key)
	c.cancel()
	return a, err
}

// busyAfterReset is a Lockout whose Reset, the current-password lockout's
// reset after a right password, takes every hashing slot: the new hash then
// finds the hasher busy, after the current password was compared.
type busyAfterReset struct {
	ratelimit.Lockout
	fill func()
}

func (b busyAfterReset) Reset(ctx context.Context, rule ratelimit.LockoutRule, key string) error {
	b.fill()
	return b.Lockout.Reset(ctx, rule, key)
}

// Which attempts the change-attempt limit gives back: only those where no
// argon2 ran (decided 2026-11-29, after review; kept 2026-11-30), each case
// on its own, at the default limits. Once the current password has been
// compared, the attempt counts, whatever fails next: refunding those would
// let an attacker overloading the hashing make his own attempts nearly free.
func TestPasswordChangeLimitRefundsOnlyWhenNothingWasHashed(t *testing.T) {
	type setup struct {
		svc  *Service
		ctx  context.Context
		in   UpdateMeInput
		done func()
	}
	for name, tt := range map[string]struct {
		build   func(t *testing.T, st serviceTest, fan LoggedIn) setup
		code    string // "" for a 500
		counted int
	}{
		"hashing busy at the first hash: refunded": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			return setup{st.svc, ctx, changeInput(newGoodPassword), fillHasher(t, st.hasher)}
		}, "server_busy", 0},
		"the check already locked: refunded": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			svc := st.svc
			for range testPolicy.Failures {
				if _, err := svc.checks.Attempt(ctx, svc.passwordCheckRule, strconv.FormatInt(fan.User.ID, 10)); err != nil {
					t.Fatal(err)
				}
			}
			return setup{svc, ctx, changeInput(newGoodPassword), nil}
		}, "password_check_locked", 0},
		"a database error before the check: refunded": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			hook := &hookConn{Conn: st.tx, failQuery: "GetUserPasswordHash"}
			return setup{serviceWith(t, st, hook, ratelimit.NewMemoryCeiling(100), ratelimit.NewMemoryCeiling(100)), ctx, changeInput(newGoodPassword), nil}
		}, "", 0},
		"the checks' store failing: refunded": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			return setup{serviceWith(t, st, st.tx, ratelimit.NewMemoryCeiling(100), failingAttempts{ratelimit.NewMemoryCeiling(100)}), ctx, changeInput(newGoodPassword), nil}
		}, "", 0},
		"cancelled once counted: refunded": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			c, cancel := context.WithCancel(ctx)
			changes := cancelAfterAttempt{ratelimit.NewMemoryCeiling(100), cancel}
			return setup{serviceWith(t, st, st.tx, changes, ratelimit.NewMemoryCeiling(100)), c, changeInput(newGoodPassword), cancel}
		}, "", 0},
		"a wrong current password: counted": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			wrong := UpdateMeInput{NewPassword: ptr(newGoodPassword), CurrentPassword: ptr("not the current password at all")}
			return setup{st.svc, ctx, wrong, nil}
		}, "wrong_current_password", 1},
		"hashing busy at the new hash: counted": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			var release func()
			checks := busyAfterReset{ratelimit.NewMemoryCeiling(100), func() { release = fillHasher(t, st.hasher) }}
			return setup{serviceWith(t, st, st.tx, ratelimit.NewMemoryCeiling(100), checks), ctx, changeInput(newGoodPassword), func() {
				if release != nil {
					release()
				}
			}}
		}, "server_busy", 1},
		"a database error after the check: counted": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			hook := &hookConn{Conn: st.tx, failBegin: true}
			return setup{serviceWith(t, st, hook, ratelimit.NewMemoryCeiling(100), ratelimit.NewMemoryCeiling(100)), ctx, changeInput(newGoodPassword), nil}
		}, "", 1},
		"hashing busy at the re-check: counted": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			// A re-hash makes the first write miss; the retry's re-check
			// then finds the hasher full. Two hashes already ran.
			hook := &hookConn{Conn: st.tx}
			hook.beforeBegin = func(n int) {
				if n == 1 {
					rehashTo(t, st, fan.User.ID, goodPassword)
					fillHasher(t, st.hasher) // freed by t.Cleanup
				}
			}
			return setup{serviceWith(t, st, hook, ratelimit.NewMemoryCeiling(100), ratelimit.NewMemoryCeiling(100)), ctx, changeInput(newGoodPassword), nil}
		}, "server_busy", 1},
		"a conflict: counted": {func(t *testing.T, st serviceTest, fan LoggedIn) setup {
			hook := &hookConn{Conn: st.tx}
			hook.beforeBegin = func(int) { rehashTo(t, st, fan.User.ID, goodPassword) }
			return setup{serviceWith(t, st, hook, ratelimit.NewMemoryCeiling(100), ratelimit.NewMemoryCeiling(100)), ctx, changeInput(newGoodPassword), nil}
		}, "password_change_conflict", 1},
	} {
		t.Run(name, func(t *testing.T) {
			st := newServiceTest(t)
			fan := st.signup(t, uniqueEmail("refund"))
			s := tt.build(t, st, fan)
			_, err := s.svc.UpdateMe(s.ctx, fan.User.ID, s.in)
			if s.done != nil {
				s.done()
			}
			if err == nil || errCode(err) != tt.code {
				t.Fatalf("err = %v, want code %q", err, tt.code)
			}
			if n := changesSoFar(t, s.svc, fan.User.ID); n != tt.counted {
				t.Errorf("%d tries counted, want %d", n, tt.counted)
			}
		})
	}
}

// The changes' store failing (it has its own memory fallback, so only a
// bug gets here): a 500 before any hashing, like login's lockout (decided
// 2026-11-29, after review): every lockout fails closed.
func TestPasswordChangeLimitFailsClosed(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("limit-down"))
	svc := serviceWith(t, st, st.tx, failingAttempts{ratelimit.NewMemoryCeiling(100)}, ratelimit.NewMemoryCeiling(100))
	compared := st.hasher.compared.Load()
	if _, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword)); err == nil || apperr.KindOf(err) != apperr.KindInternal {
		t.Errorf("err = %v, want a 500", err)
	}
	if n := st.hasher.compared.Load() - compared; n != 0 {
		t.Errorf("%d passwords compared, want 0", n)
	}
}

// After a theft, logout-all ends the thief's cookie at once and resets
// nothing (decided 2026-11-30): the current-password lockout the thief
// filled keeps the fan waiting at most its 15 minutes, and the
// change-attempt count is never reset. At the default limits.
func TestLogoutAllResetsNothing(t *testing.T) {
	st := newServiceTest(t)
	email := uniqueEmail("thief")
	stolen := st.signup(t, email)
	svc := st.svc

	wrong := UpdateMeInput{NewPassword: ptr(newGoodPassword), CurrentPassword: ptr("not the current password at all")}
	for range testPolicy.Failures {
		_, _ = svc.UpdateMe(ctx, stolen.User.ID, wrong)
	}
	if err := svc.LogoutAll(ctx, stolen.User.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.sessions.Lookup(ctx, stolen.Token); !errors.Is(err, ErrNoSession) {
		t.Errorf("the stolen cookie after logout-all: %v, want ended", err)
	}
	if n := checksSoFar(t, svc, stolen.User.ID); n != testPolicy.Failures {
		t.Errorf("%d password checks after logout-all, want %d (not reset)", n, testPolicy.Failures)
	}
	if n := changesSoFar(t, svc, stolen.User.ID); n != testPolicy.Failures {
		t.Errorf("%d change attempts after logout-all, want %d (never reset)", n, testPolicy.Failures)
	}

	fan, err := svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword))
	if e, _ := apperr.As(err); errCode(err) != "password_check_locked" || e.RetryAfter > testPolicy.Duration {
		t.Errorf("the fan's change right after: %v, want password_check_locked for at most %s", err, testPolicy.Duration)
	}
}

// The cache refusing the "deleted" markers after a password change (Redis
// down at that moment) doesn't fail the change: it is committed, the fan
// gets the new cookie, and the failure is logged. The accepted risk: a copy
// of an old session already in the cache works until its entry expires,
// within the cache's 5 minutes; Postgres no longer has it.
func TestPasswordChangeWhenMarkingDeletedFails(t *testing.T) {
	st := newServiceTest(t)
	cache := newFakeSessionCache(&[]string{})
	sessions, err := NewSessions(st.repo, cache, testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(st.repo, sessions, st.hasher, ratelimit.NewMemoryLockout(100), ratelimit.NewMemoryCeiling(100),
		testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	fan, err := svc.Signup(ctx, SignupInput{Email: uniqueEmail("mark-fails"), Password: goodPassword, FirstName: "Test", LastName: "Fan"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Lookup(ctx, fan.Token); err != nil { // now cached
		t.Fatal(err)
	}

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	cache.setErr = errors.New("redis down")
	result, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword))
	cache.setErr = nil
	if err != nil || result.Token == "" {
		t.Fatalf("UpdateMe = %v, token %q; want the change made with a new session", err, result.Token)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "session cache update after a delete failed") {
		t.Errorf("logs %q, want the failed marker write logged as a warning", logs.String())
	}
	var stored int
	if err := st.tx.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE token_hash = $1`, hashToken(fan.Token)).Scan(&stored); err != nil || stored != 0 {
		t.Errorf("the old session in Postgres: %d rows, %v; want deleted", stored, err)
	}
	if _, err := sessions.Lookup(ctx, fan.Token); err != nil {
		t.Errorf("the old session's cached copy: %v; want it still served (the accepted risk, at most 5 minutes)", err)
	}
	if _, err := sessions.Lookup(ctx, result.Token); err != nil {
		t.Errorf("the new session: %v, want it working", err)
	}
}

// A commit whose result is unknown may have committed: the sessions the
// transaction deleted are marked deleted in the cache all the same
// (decided 2026-11-30), so a cached copy of a stolen cookie can't live on
// for 5 minutes.
func TestPasswordChangeMarksSessionsWhenTheCommitIsUnknown(t *testing.T) {
	st := newServiceTest(t)
	cache := newFakeSessionCache(&[]string{})
	sessions, err := NewSessions(st.repo, cache, testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	hook := &hookConn{Conn: st.tx}
	svc, err := NewService(NewRepository(hook), sessions, st.hasher, ratelimit.NewMemoryLockout(100), ratelimit.NewMemoryCeiling(100),
		testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	fan, err := svc.Signup(ctx, SignupInput{Email: uniqueEmail("unknown-commit"), Password: goodPassword, FirstName: "Test", LastName: "Fan"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Lookup(ctx, fan.Token); err != nil { // now cached
		t.Fatal(err)
	}
	hook.failCommit = true
	if _, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword)); err == nil {
		t.Fatal("UpdateMe = nil, want the commit's error")
	}
	assertMarker(t, cache, sessionCacheKey(hashToken(fan.Token)))
}

// Requests that fail validation never reach the limit (found in review,
// 2026-11-29: counting before validation passed every test): after every
// kind of invalid request, nothing is counted.
func TestPasswordChangeLimitIgnoresInvalidRequests(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("limit-invalid"))
	svc := st.svc
	for name, in := range map[string]UpdateMeInput{
		"the same password":     changeInput(goodPassword),
		"a short new password":  changeInput("short"),
		"no current password":   {NewPassword: ptr(newGoodPassword)},
		"an overlong current":   {NewPassword: ptr(newGoodPassword), CurrentPassword: ptr(strings.Repeat("x", 5000))},
		"a bad name with it":    {FirstName: ptr("   "), NewPassword: ptr(newGoodPassword), CurrentPassword: ptr(goodPassword)},
		"an email with it":      {Email: ptr("new@example.com"), NewPassword: ptr(newGoodPassword), CurrentPassword: ptr(goodPassword)},
		"current password only": {CurrentPassword: ptr(goodPassword)},
	} {
		if _, err := svc.UpdateMe(ctx, fan.User.ID, in); apperr.KindOf(err) != apperr.KindInvalid {
			t.Fatalf("%s: %v, want 400", name, err)
		}
	}
	if n := changesSoFar(t, svc, fan.User.ID); n != 0 {
		t.Errorf("%d tries counted after invalid requests, want 0", n)
	}
	if _, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword)); err != nil {
		t.Errorf("the valid change: %v, want made", err)
	}
}

// PATCH /me is validated in the service, all at once, each problem under
// its own field (found in review, 2026-11-28).
func TestUpdateMeReportsEveryProblemAtOnce(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("all-problems"))
	_, err := st.svc.UpdateMe(ctx, fan.User.ID, UpdateMeInput{
		FirstName: ptr("   "), NewPassword: ptr("short"), CurrentPassword: ptr(goodPassword),
	})
	e, ok := apperr.As(err)
	if !ok || e.Code != "validation_failed" || e.Fields["first_name"] == "" || e.Fields["new_password"] == "" {
		t.Errorf("err = %v, want first_name and new_password together", err)
	}
	_, err = st.svc.UpdateMe(ctx, fan.User.ID, UpdateMeInput{
		NewPassword: ptr(newGoodPassword), CurrentPassword: ptr(strings.Repeat("x", 5000)),
	})
	if e, _ := apperr.As(err); e == nil || e.Fields["current_password"] == "" || e.Fields["new_password"] != "" {
		t.Errorf("an overlong current password: %v, want it under current_password only", err)
	}
	if _, err := st.svc.UpdateMe(ctx, fan.User.ID, UpdateMeInput{Email: ptr("new@example.com")}); errCode(err) != "email_change_unavailable" {
		t.Errorf("an email: %v, want email_change_unavailable", err)
	}
}

// With the cache Redis, the ended sessions' cache entries become "deleted"
// markers after the commit: a session read into the cache just before the
// change stops working at once, not within the cache's 5 minutes.
func TestPasswordChangeEndsCachedSessions(t *testing.T) {
	st := newServiceTest(t)
	cache := newFakeSessionCache(&[]string{})
	sessions, err := NewSessions(st.repo, cache, testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(st.repo, sessions, st.hasher, st.svc.lockout, st.svc.ceiling, testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	email := uniqueEmail("cached")
	fan, err := svc.Signup(ctx, SignupInput{Email: email, Password: goodPassword, FirstName: "Test", LastName: "Fan"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Lookup(ctx, fan.Token); err != nil { // now cached
		t.Fatal(err)
	}
	if _, err := svc.UpdateMe(ctx, fan.User.ID, changeInput(newGoodPassword)); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Lookup(ctx, fan.Token); !errors.Is(err, ErrNoSession) {
		t.Errorf("the cached session after the change: %v, want ended at once", err)
	}
	assertMarker(t, cache, sessionCacheKey(hashToken(fan.Token)))
}

// callAs sends method with a JSON body to one of the handler's endpoints,
// as userID (0: no user in the context).
func callAs(h http.HandlerFunc, method, body string, userID int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if userID != 0 {
		req = req.WithContext(reqctx.WithUserID(req.Context(), userID))
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// GET /me: 200 and the user, 401 without one in the context.
func TestMeEndpoint(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	fan := st.signup(t, uniqueEmail("http-me"))

	if rec := callAs(h.Me, http.MethodGet, "", 0); rec.Code != http.StatusUnauthorized {
		t.Errorf("no user: status %d, want 401", rec.Code)
	}
	rec := callAs(h.Me, http.MethodGet, "", fan.User.ID)
	var body userResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.User != fan.User {
		t.Errorf("status %d, body %s; want 200 and the fan", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "argon2") || strings.Contains(rec.Body.String(), "password") {
		t.Errorf("body %s mentions the password", rec.Body)
	}
}

// PATCH /me answers 400 to a bad request: no email change, at least one
// field, valid names, current_password exactly with new_password (all
// checked in the service), and no unknown fields (the handler's decoding).
func TestUpdateMeEndpointRefusesBadInput(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	fan := st.signup(t, uniqueEmail("http-bad"))
	for name, tt := range map[string]struct{ body, code, field string }{
		"nothing":             {`{}`, "nothing_to_change", ""},
		"an email":            {`{"email":"new@example.com"}`, "email_change_unavailable", ""},
		"an email and a name": {`{"email":"new@example.com","first_name":"Ada"}`, "email_change_unavailable", ""},
		"a blank name":        {`{"first_name":"   "}`, "validation_failed", "first_name"},
		"no current password": {`{"new_password":"` + newGoodPassword + `"}`, "validation_failed", "current_password"},
		"no new password":     {`{"current_password":"` + goodPassword + `"}`, "validation_failed", "current_password"},
		"an empty new one":    {`{"new_password":"","current_password":"x"}`, "validation_failed", "new_password"},
		"an unknown field":    {`{"nickname":"x"}`, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			rec := callAs(h.UpdateMe, http.MethodPatch, tt.body, fan.User.ID)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, body %s; want 400", rec.Code, rec.Body)
			}
			if tt.code != "" && !strings.Contains(rec.Body.String(), `"`+tt.code+`"`) {
				t.Errorf("body %s, want code %s", rec.Body, tt.code)
			}
			if tt.field != "" && !strings.Contains(rec.Body.String(), `"`+tt.field+`":`) {
				t.Errorf("body %s, want a problem for %s", rec.Body, tt.field)
			}
		})
	}
	if _, err := st.sessions.Lookup(ctx, fan.Token); err != nil {
		t.Errorf("the session after refused requests: %v, want kept", err)
	}
}

// PATCH /me: a name change answers 200 without a cookie; a password change
// answers 200 with a new session cookie, every attribute as at login.
func TestUpdateMeEndpoint(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	fan := st.signup(t, uniqueEmail("http-update"))

	rec := callAs(h.UpdateMe, http.MethodPatch, `{"last_name":"Lovelace"}`, fan.User.ID)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"last_name":"Lovelace"`) || len(rec.Result().Cookies()) != 0 {
		t.Errorf("a name change: status %d, body %s, cookies %v; want 200, the name, no cookie", rec.Code, rec.Body, rec.Result().Cookies())
	}

	rec = callAs(h.UpdateMe, http.MethodPatch, `{"new_password":"`+newGoodPassword+`","current_password":"`+goodPassword+`"}`, fan.User.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("a password change: status %d, body %s; want 200", rec.Code, rec.Body)
	}
	c := sessionCookieOf(t, rec)
	if c.Value == "" || c.Value == fan.Token || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		t.Errorf("cookie %+v, want a new session with the login cookie's attributes", c)
	}
	if _, err := st.sessions.Lookup(ctx, c.Value); err != nil {
		t.Errorf("the new cookie's session: %v", err)
	}

	rec = callAs(h.UpdateMe, http.MethodPatch, `{"new_password":"yet another passphrase here","current_password":"wrong wrong wrong"}`, fan.User.ID)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"wrong_current_password"`) {
		t.Errorf("a wrong current password: status %d, body %s; want 403", rec.Code, rec.Body)
	}
}
