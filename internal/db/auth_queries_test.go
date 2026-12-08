package db_test

// Hand-written, like queries_test.go: the users and sessions queries and
// the sessions table's constraints, against the real schema. Each test runs
// in a transaction that is rolled back, so nothing is left behind.

import (
	"context"
	"crypto/sha256"
	"errors"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// testPool connects to the test database, or skips the test. The pool is
// closed when the test ends.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	pool, err := database.NewPool(context.Background(), url, database.DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// testTxQueries returns sqlc's Queries inside a transaction that is rolled
// back when the test ends.
func testTxQueries(t *testing.T) *db.Queries {
	t.Helper()
	ctx := context.Background()
	tx, err := testPool(t).Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return db.New(tx)
}

// testEmail is an address no real account uses (.invalid is reserved).
func testEmail(name string) string {
	return name + "-" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36) + "@test.invalid"
}

func createTestUser(t *testing.T, q *db.Queries, name string) db.CreateUserRow {
	t.Helper()
	u, err := q.CreateUser(context.Background(), db.CreateUserParams{
		Email:        testEmail(name),
		PasswordHash: testPasswordHash,
		FirstName:    "Test",
		LastName:     name,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	return u
}

// testPasswordHash is every test user's stored hash; sessions are created
// as if a login had just verified it.
const testPasswordHash = "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA"

// tokenHash stands in for the SHA-256 of a session token.
func tokenHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// base is the test sessions' "now": long before any real session, so
// DeleteExpiredSessions in these tests can't see one.
var base = time.Date(2000, 1, 1, 12, 0, 0, 0, time.UTC)

// createTestSession creates a session made at base, expiring after idle,
// with a hard limit after absolute.
func createTestSession(t *testing.T, q *db.Queries, userID int64, token string, idle, absolute time.Duration) {
	t.Helper()
	n, err := q.CreateSession(context.Background(), db.CreateSessionParams{
		TokenHash:         tokenHash(token),
		UserID:            userID,
		VerifiedHash:      testPasswordHash,
		CreatedAt:         base,
		ExpiresAt:         base.Add(idle),
		AbsoluteExpiresAt: base.Add(absolute),
	})
	if err != nil || n != 1 {
		t.Fatalf("CreateSession = %d rows, %v; want 1", n, err)
	}
}

// pgCode returns the Postgres error code and constraint of err, if any.
func pgCode(err error) (code, constraint string) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code, pgErr.ConstraintName
	}
	return "", ""
}

func TestCreateUserAndReadItBack(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	created := createTestUser(t, q, "reader")

	got, err := q.GetUser(ctx, created.UserID)
	if err != nil || got.Email != created.Email || got.LastName != "reader" {
		t.Errorf("GetUser = %+v, %v; want the created user", got, err)
	}
	byEmail, err := q.GetUserByEmail(ctx, created.Email)
	if err != nil || byEmail.UserID != created.UserID || byEmail.PasswordHash == "" {
		t.Errorf("GetUserByEmail = %+v, %v; want the user with the password hash", byEmail, err)
	}
	if _, err := q.GetUserByEmail(ctx, testEmail("nobody")); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("unknown email: err = %v, want pgx.ErrNoRows", err)
	}
}

// Signup's 409 email_taken depends on this exact error: a unique violation
// (23505) on users_email_key.
func TestCreateUserRefusesATakenEmail(t *testing.T) {
	q := testTxQueries(t)
	first := createTestUser(t, q, "taken")

	_, err := q.CreateUser(context.Background(), db.CreateUserParams{
		Email: first.Email, PasswordHash: "x", FirstName: "Second", LastName: "Fan",
	})
	if code, constraint := pgCode(err); code != "23505" || constraint != "users_email_key" {
		t.Errorf("err = %v (code %q, constraint %q), want 23505 on users_email_key", err, code, constraint)
	}
}

// Emails are stored lowercased, so one address can't have two accounts that
// differ only in case. The service lowercases first; the schema refuses
// anything it missed (a check violation, 23514, on users_email_check).
func TestCreateUserRefusesAnUppercaseEmail(t *testing.T) {
	q := testTxQueries(t)

	_, err := q.CreateUser(context.Background(), db.CreateUserParams{
		Email: "Fan-" + testEmail("upper"), PasswordHash: "x", FirstName: "Upper", LastName: "Case",
	})
	if code, constraint := pgCode(err); code != "23514" || constraint != "users_email_check" {
		t.Errorf("err = %v (code %q, constraint %q), want 23514 on users_email_check", err, code, constraint)
	}
}

// UpdateUserProfile changes only the names given, and never the email: it
// has no email parameter until email verification exists (decided
// 2026-11-28).
func TestUpdateUserProfileChangesOnlyTheGivenFields(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	u := createTestUser(t, q, "profile")

	newFirst := "Renamed"
	got, err := q.UpdateUserProfile(ctx, db.UpdateUserProfileParams{UserID: u.UserID, FirstName: &newFirst})
	if err != nil {
		t.Fatalf("UpdateUserProfile: %v", err)
	}
	if got.FirstName != "Renamed" || got.LastName != u.LastName || got.Email != u.Email {
		t.Errorf("after changing first_name only: %+v", got)
	}

	newLast := "Moved"
	if got, err = q.UpdateUserProfile(ctx, db.UpdateUserProfileParams{UserID: u.UserID, LastName: &newLast}); err != nil ||
		got.FirstName != "Renamed" || got.LastName != "Moved" || got.Email != u.Email {
		t.Errorf("after changing last_name only: %+v, %v", got, err)
	}
}

func TestUpdateUserPasswordHash(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	u := createTestUser(t, q, "rehash")

	n, err := q.UpdateUserPasswordHash(ctx, db.UpdateUserPasswordHashParams{UserID: u.UserID, PasswordHash: "new-hash"})
	if err != nil || n != 1 {
		t.Fatalf("UpdateUserPasswordHash = %d, %v; want 1 row", n, err)
	}
	if got, err := q.GetUserPasswordHash(ctx, u.UserID); err != nil || got != "new-hash" {
		t.Errorf("GetUserPasswordHash = %q, %v; want the new hash", got, err)
	}
}

// A login re-hashes the password it just verified. If the password changed
// in between, the re-hash must not write, or it would put the old password
// back.
func TestRehashUserPasswordOnlyWhileTheHashIsUnchanged(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	u := createTestUser(t, q, "rehash-race")
	verified, err := q.GetUserPasswordHash(ctx, u.UserID) // what the login checked
	if err != nil {
		t.Fatal(err)
	}

	// The fan changes the password before the login re-hashes.
	if _, err := q.UpdateUserPasswordHash(ctx, db.UpdateUserPasswordHashParams{UserID: u.UserID, PasswordHash: "changed"}); err != nil {
		t.Fatal(err)
	}
	n, err := q.RehashUserPassword(ctx, db.RehashUserPasswordParams{UserID: u.UserID, OldHash: verified, NewHash: "old-password-rehashed"})
	if err != nil || n != 0 {
		t.Errorf("re-hash after a change = %d rows, %v; want 0", n, err)
	}
	if got, _ := q.GetUserPasswordHash(ctx, u.UserID); got != "changed" {
		t.Errorf("stored hash = %q, want the changed password's", got)
	}

	// Without a change in between, the re-hash applies.
	n, err = q.RehashUserPassword(ctx, db.RehashUserPasswordParams{UserID: u.UserID, OldHash: "changed", NewHash: "changed-rehashed"})
	if err != nil || n != 1 {
		t.Errorf("re-hash of the current hash = %d rows, %v; want 1", n, err)
	}
}

// A nil keep is a caller's bug. It must end every session (the safe
// direction), never silently none.
func TestDeleteOtherUserSessionsWithoutKeepEndsThemAll(t *testing.T) {
	q := testTxQueries(t)
	u := createTestUser(t, q, "nil-keep")
	createTestSession(t, q, u.UserID, "a", time.Hour, 2*time.Hour)
	createTestSession(t, q, u.UserID, "b", time.Hour, 2*time.Hour)

	deleted, err := q.DeleteOtherUserSessions(context.Background(), db.DeleteOtherUserSessionsParams{UserID: u.UserID, Keep: nil})
	if err != nil || len(deleted) != 2 {
		t.Errorf("DeleteOtherUserSessions(keep nil) deleted %d, %v; want both", len(deleted), err)
	}
}

// A session is valid strictly before expires_at: at that exact moment it
// is gone, like an unknown token. Asked for another user (the token names
// a user the row doesn't belong to), it is not found either.
func TestGetSessionOnlyWhileValid(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	u := createTestUser(t, q, "session")
	other := createTestUser(t, q, "session-other")
	createTestSession(t, q, u.UserID, "tok", time.Hour, 24*time.Hour)

	got, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash("tok"), UserID: u.UserID, Now: base.Add(time.Hour - time.Microsecond)})
	if err != nil || got.UserID != u.UserID || !got.ExpiresAt.Equal(base.Add(time.Hour)) {
		t.Errorf("just before expiry: %+v, %v; want the session", got, err)
	}
	for name, params := range map[string]db.GetSessionParams{
		"at expires_at":  {TokenHash: tokenHash("tok"), UserID: u.UserID, Now: base.Add(time.Hour)},
		"unknown token":  {TokenHash: tokenHash("other"), UserID: u.UserID, Now: base},
		"another user's": {TokenHash: tokenHash("tok"), UserID: other.UserID, Now: base},
	} {
		if _, err := q.GetSession(ctx, params); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s: err = %v, want pgx.ErrNoRows", name, err)
		}
	}
}

// Sliding moves the expiry forward, but never past the absolute limit, and
// never brings an expired session back.
func TestSlideSession(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	u := createTestUser(t, q, "slide")
	createTestSession(t, q, u.UserID, "tok", time.Hour, 3*time.Hour)

	got, err := q.SlideSession(ctx, db.SlideSessionParams{
		TokenHash: tokenHash("tok"), Now: base.Add(30 * time.Minute), ExpiresAt: base.Add(90 * time.Minute),
	})
	if err != nil || !got.Equal(base.Add(90*time.Minute)) {
		t.Errorf("slide within the limit = %s, %v; want %s", got, err, base.Add(90*time.Minute))
	}

	got, err = q.SlideSession(ctx, db.SlideSessionParams{
		TokenHash: tokenHash("tok"), Now: base.Add(time.Hour), ExpiresAt: base.Add(10 * time.Hour),
	})
	if err != nil || !got.Equal(base.Add(3*time.Hour)) {
		t.Errorf("slide past the absolute limit = %s, %v; want capped at %s", got, err, base.Add(3*time.Hour))
	}

	_, err = q.SlideSession(ctx, db.SlideSessionParams{
		TokenHash: tokenHash("tok"), Now: base.Add(3 * time.Hour), ExpiresAt: base.Add(4 * time.Hour),
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("sliding an expired session: err = %v, want pgx.ErrNoRows", err)
	}
}

func TestDeleteSessions(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	fan := createTestUser(t, q, "fan")
	other := createTestUser(t, q, "other")
	for _, tok := range []string{"a", "b", "c"} {
		createTestSession(t, q, fan.UserID, tok, time.Hour, 2*time.Hour)
	}
	createTestSession(t, q, other.UserID, "z", time.Hour, 2*time.Hour)

	// Logout on one device.
	if n, err := q.DeleteSession(ctx, tokenHash("a")); err != nil || n != 1 {
		t.Errorf("DeleteSession = %d, %v; want 1", n, err)
	}

	// A password change from session b ends the others (c).
	deleted, err := q.DeleteOtherUserSessions(ctx, db.DeleteOtherUserSessionsParams{UserID: fan.UserID, Keep: tokenHash("b")})
	if err != nil || len(deleted) != 1 || !slices.Equal(deleted[0], tokenHash("c")) {
		t.Errorf("DeleteOtherUserSessions = %x, %v; want only c's hash", deleted, err)
	}

	// Log out everywhere: b is the last one; the other user keeps theirs.
	deleted, err = q.DeleteUserSessions(ctx, fan.UserID)
	if err != nil || len(deleted) != 1 || !slices.Equal(deleted[0], tokenHash("b")) {
		t.Errorf("DeleteUserSessions = %x, %v; want only b's hash", deleted, err)
	}
	if _, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash("z"), UserID: other.UserID, Now: base}); err != nil {
		t.Errorf("the other user's session: %v; want it untouched", err)
	}
}

// DeleteExpiredSessions deletes at most batch_size expired sessions a
// call, and never touches a valid one. (The cleanup job calls it until a
// call deletes nothing: a short batch can just mean locked rows were
// skipped, see the next test.)
func TestDeleteExpiredSessionsInBatches(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	u := createTestUser(t, q, "cleanup")
	for _, tok := range []string{"old1", "old2", "old3"} {
		createTestSession(t, q, u.UserID, tok, time.Minute, time.Hour)
	}
	createTestSession(t, q, u.UserID, "live", time.Hour, 2*time.Hour)

	now := base.Add(30 * time.Minute) // the three 1-minute sessions have expired
	for i, want := range []int64{2, 1, 0} {
		n, err := q.DeleteExpiredSessions(ctx, db.DeleteExpiredSessionsParams{Now: now, BatchSize: 2})
		if err != nil || n != want {
			t.Errorf("batch %d: deleted %d, %v; want %d", i+1, n, err, want)
		}
	}
	if _, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash("live"), UserID: u.UserID, Now: now}); err != nil {
		t.Errorf("the valid session: %v; want it untouched", err)
	}
}

// A session is only created with the password hash the login verified: if
// the password has changed since, nothing is created (the login answers
// 401).
func TestCreateSessionOnlyWithTheVerifiedHash(t *testing.T) {
	q := testTxQueries(t)
	u := createTestUser(t, q, "verified")

	n, err := q.CreateSession(context.Background(), db.CreateSessionParams{
		TokenHash: tokenHash("tok"), UserID: u.UserID, VerifiedHash: "a hash from before a password change",
		CreatedAt: base, ExpiresAt: base.Add(time.Hour), AbsoluteExpiresAt: base.Add(2 * time.Hour),
	})
	if err != nil || n != 0 {
		t.Errorf("CreateSession with an outdated hash = %d rows, %v; want 0", n, err)
	}
}

// The race the verified hash exists for: a login has checked the old
// password, then a password change updates the hash and ends the other
// sessions, both before committing; then the login creates its session.
// The login must wait for the change and create nothing. Without the lock,
// it would read the old (still committed) hash, insert, and commit after
// the change's delete had already run: the person who knew the old
// password would keep a session.
//
// Like the cleanup race test, it needs two connections and committed rows.
func TestCreateSessionWaitsForAPasswordChange(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	q := db.New(pool)
	u := createTestUser(t, q, "change-race")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM users WHERE user_id = $1", u.UserID) // sessions cascade
	})
	token := "change-race-" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36)

	// The password change, not committed yet.
	change, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer change.Rollback(ctx)
	inChange := db.New(change)
	if _, err := inChange.UpdateUserPasswordHash(ctx, db.UpdateUserPasswordHashParams{UserID: u.UserID, PasswordHash: "new password"}); err != nil {
		t.Fatal(err)
	}
	if _, err := inChange.DeleteOtherUserSessions(ctx, db.DeleteOtherUserSessionsParams{UserID: u.UserID, Keep: tokenHash("the changer's session")}); err != nil {
		t.Fatal(err)
	}

	// The login, which verified the old password, creates its session.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var pid int32
	if err := conn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	type result struct {
		rows int64
		err  error
	}
	created := make(chan result, 1)
	done := make(chan error, 1)
	go func() {
		n, err := db.New(conn).CreateSession(ctx, db.CreateSessionParams{
			TokenHash: tokenHash(token), UserID: u.UserID, VerifiedHash: testPasswordHash,
			CreatedAt: base, ExpiresAt: base.Add(time.Hour), AbsoluteExpiresAt: base.Add(2 * time.Hour),
		})
		created <- result{n, err}
		done <- err
	}()

	waitUntilBlockedOrDone(t, pool, pid, done)
	if err := change.Commit(ctx); err != nil {
		t.Fatalf("commit the password change: %v", err)
	}
	res := <-created
	if res.err != nil || res.rows != 0 {
		t.Errorf("CreateSession during a password change = %d rows, %v; want 0", res.rows, res.err)
	}
	if _, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash(token), UserID: u.UserID, Now: base}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the login's session exists after the password change (err = %v); want none", err)
	}
}

// The cleanup must never delete a session that was extended while it ran.
// The race: SlideSession has updated the row (and holds its lock, not yet
// committed) when the cleanup reaches it, still expired in the cleanup's
// snapshot. SKIP LOCKED makes the cleanup skip that row and finish without
// waiting; the test requires that (found in review, 2026-12-01: it used to
// pass with SKIP LOCKED removed, since a cleanup that waited for the lock
// then saw the new expiry too). The expiry check on the DELETE itself
// stays as a safeguard. The fan would otherwise be logged out right after
// being kept in.
//
// Unlike the other tests, this one needs two connections and committed
// rows, so it cleans up after itself instead of rolling back.
func TestDeleteExpiredSessionsSparesASessionExtendedMeanwhile(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	q := db.New(pool)
	u := createTestUser(t, q, "slide-race")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM users WHERE user_id = $1", u.UserID) // sessions cascade
	})
	token := "slide-race-" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36)
	createTestSession(t, q, u.UserID, token, time.Minute, 2*time.Hour) // expires at base+1m

	// A request extends the session to base+1h, in a transaction that is
	// still open: the row stays locked.
	slide, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer slide.Rollback(ctx)
	if _, err := db.New(slide).SlideSession(ctx, db.SlideSessionParams{
		TokenHash: tokenHash(token), Now: base.Add(30 * time.Second), ExpiresAt: base.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SlideSession: %v", err)
	}

	// Meanwhile the cleanup runs at base+5m, when the old expiry has passed.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var pid int32
	if err := conn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := db.New(conn).DeleteExpiredSessions(ctx, db.DeleteExpiredSessionsParams{Now: base.Add(5 * time.Minute), BatchSize: 100})
		done <- err
	}()

	// The cleanup must finish while the slide still holds the row's lock:
	// it skips the row instead of waiting for it.
	waitUntilBlockedOrDone(t, pool, pid, done)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DeleteExpiredSessions: %v", err)
		}
	default:
		t.Error("the cleanup is waiting for the locked row; want it skipped (SKIP LOCKED)")
		if err := slide.Commit(ctx); err != nil { // let it finish
			t.Fatalf("commit the slide: %v", err)
		}
		<-done
	}
	if err := slide.Commit(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("commit the slide: %v", err)
	}

	if _, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash(token), UserID: u.UserID, Now: base.Add(5 * time.Minute)}); err != nil {
		t.Errorf("the extended session: %v; want it kept (it is valid until base+1h)", err)
	}
}

// waitUntilBlockedOrDone waits until the backend pid waits for a lock, or
// done has a result (which is put back for the caller).
func waitUntilBlockedOrDone(t *testing.T, pool *pgxpool.Pool, pid int32, done chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			done <- err
			return
		default:
		}
		var waiting bool
		err := pool.QueryRow(context.Background(),
			"SELECT coalesce(wait_event_type = 'Lock', false) FROM pg_stat_activity WHERE pid = $1", pid).Scan(&waiting)
		if err != nil {
			t.Fatalf("pg_stat_activity: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the cleanup neither waited for the lock nor finished within 5s")
}

// The table refuses impossible sessions, whatever the code does, and
// accepts the edge cases that are fine. Each case gets its own
// transaction: a failed statement ends the one it ran in.
func TestSessionsTableConstraints(t *testing.T) {
	tests := []struct {
		name           string
		hash           []byte
		created        time.Time
		expires, limit time.Time
		wantConstraint string // "" = accepted
	}{
		{"a hash that isn't SHA-256", []byte("short"), base, base.Add(time.Hour), base.Add(2 * time.Hour), "sessions_token_hash_is_sha256"},
		{"expiring before it was made", tokenHash("x"), base, base.Add(-time.Hour), base.Add(time.Hour), "sessions_expires_after_creation"},
		// The boundary: created_at < expires_at is strict.
		{"expiring the moment it was made", tokenHash("x"), base, base, base.Add(time.Hour), "sessions_expires_after_creation"},
		{"expiring after its absolute limit", tokenHash("x"), base, base.Add(3 * time.Hour), base.Add(2 * time.Hour), "sessions_expires_within_limit"},
		// The boundary: expires_at <= absolute_expires_at is not strict. A
		// session slid up to its limit has exactly this.
		{"expiring exactly at its absolute limit", tokenHash("x"), base, base.Add(2 * time.Hour), base.Add(2 * time.Hour), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := testTxQueries(t)
			u := createTestUser(t, q, "constraint")
			_, err := q.CreateSession(context.Background(), db.CreateSessionParams{
				TokenHash: tt.hash, UserID: u.UserID, VerifiedHash: testPasswordHash,
				CreatedAt: tt.created, ExpiresAt: tt.expires, AbsoluteExpiresAt: tt.limit,
			})
			if tt.wantConstraint == "" {
				if err != nil {
					t.Errorf("err = %v, want the session accepted", err)
				}
				return
			}
			if code, constraint := pgCode(err); code != "23514" || constraint != tt.wantConstraint {
				t.Errorf("err = %v (code %q, constraint %q), want a check violation on %s", err, code, constraint, tt.wantConstraint)
			}
		})
	}
}

// At exactly expires_at a session is invalid (GetSession no longer finds
// it), so the cleanup deletes it then, not a moment later.
func TestDeleteExpiredSessionsAtTheExactExpiry(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	u := createTestUser(t, q, "exact")
	createTestSession(t, q, u.UserID, "expires-now", time.Hour, 2*time.Hour)
	createTestSession(t, q, u.UserID, "a-moment-later", time.Hour+time.Microsecond, 2*time.Hour)

	n, err := q.DeleteExpiredSessions(ctx, db.DeleteExpiredSessionsParams{Now: base.Add(time.Hour), BatchSize: 100})
	if err != nil || n != 1 {
		t.Errorf("deleted %d, %v; want 1 (the session whose expires_at is now)", n, err)
	}
	if _, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash("a-moment-later"), UserID: u.UserID, Now: base.Add(time.Hour)}); err != nil {
		t.Errorf("the session valid one more microsecond: %v; want it kept", err)
	}
}

// ChangeUserPassword (PATCH /me) writes only over the hash the current
// password was checked against: after another change, 0 rows.
func TestChangeUserPasswordOnlyOverTheCheckedHash(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	u := createTestUser(t, q, "change-checked")

	n, err := q.ChangeUserPassword(ctx, db.ChangeUserPasswordParams{UserID: u.UserID, OldHash: "another hash", NewHash: "new"})
	if err != nil || n != 0 {
		t.Errorf("a change over a hash that isn't stored = %d rows, %v; want 0", n, err)
	}
	if got, _ := q.GetUserPasswordHash(ctx, u.UserID); got != testPasswordHash {
		t.Errorf("stored hash = %q, want it unchanged", got)
	}
	n, err = q.ChangeUserPassword(ctx, db.ChangeUserPasswordParams{UserID: u.UserID, OldHash: testPasswordHash, NewHash: "new"})
	if err != nil || n != 1 {
		t.Errorf("a change over the stored hash = %d rows, %v; want 1", n, err)
	}
	if got, _ := q.GetUserPasswordHash(ctx, u.UserID); got != "new" {
		t.Errorf("stored hash = %q, want the new one", got)
	}
}

// The password change's own order (step 7: ChangeUserPassword, then
// DeleteUserSessions, then the new session, in one transaction) against a
// login that verified the old password: the login waits for the change
// and creates nothing, so nobody who knew the old password keeps a
// session. The same race as TestCreateSessionWaitsForAPasswordChange.
func TestCreateSessionWaitsForChangeUserPassword(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	q := db.New(pool)
	u := createTestUser(t, q, "change-order")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM users WHERE user_id = $1", u.UserID) // sessions cascade
	})
	token := "change-order-" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36)

	change, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer change.Rollback(ctx)
	inChange := db.New(change)
	if n, err := inChange.ChangeUserPassword(ctx, db.ChangeUserPasswordParams{UserID: u.UserID, OldHash: testPasswordHash, NewHash: "new password"}); err != nil || n != 1 {
		t.Fatalf("ChangeUserPassword = %d, %v", n, err)
	}
	if _, err := inChange.DeleteUserSessions(ctx, u.UserID); err != nil {
		t.Fatal(err)
	}
	if n, err := inChange.CreateSession(ctx, db.CreateSessionParams{
		TokenHash: tokenHash(token + "-changer"), UserID: u.UserID, VerifiedHash: "new password",
		CreatedAt: base, ExpiresAt: base.Add(time.Hour), AbsoluteExpiresAt: base.Add(2 * time.Hour),
	}); err != nil || n != 1 {
		t.Fatalf("the changer's new session = %d, %v; want created in its own transaction", n, err)
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var pid int32
	if err := conn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	type result struct {
		rows int64
		err  error
	}
	created := make(chan result, 1)
	done := make(chan error, 1)
	go func() {
		n, err := db.New(conn).CreateSession(ctx, db.CreateSessionParams{
			TokenHash: tokenHash(token), UserID: u.UserID, VerifiedHash: testPasswordHash,
			CreatedAt: base, ExpiresAt: base.Add(time.Hour), AbsoluteExpiresAt: base.Add(2 * time.Hour),
		})
		created <- result{n, err}
		done <- err
	}()

	waitUntilBlockedOrDone(t, pool, pid, done)
	if err := change.Commit(ctx); err != nil {
		t.Fatalf("commit the password change: %v", err)
	}
	if res := <-created; res.err != nil || res.rows != 0 {
		t.Errorf("CreateSession with the old password during the change = %d rows, %v; want 0", res.rows, res.err)
	}
	if _, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash(token), UserID: u.UserID, Now: base}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the old-password session exists after the change (err = %v); want none", err)
	}
}
