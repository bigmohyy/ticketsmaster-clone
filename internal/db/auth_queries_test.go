package db_test

// Hand-written, like queries_test.go: the users and sessions queries and
// the sessions table's constraints, against the real schema. Each test runs
// in a transaction that is rolled back, so nothing is left behind.

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// testTxQueries returns sqlc's Queries inside a transaction that is rolled
// back when the test ends.
func testTxQueries(t *testing.T) *db.Queries {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	ctx := context.Background()
	pool, err := database.NewPool(ctx, url, database.DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return db.New(tx)
}

// testEmail is an address no real account uses (.invalid is reserved).
func testEmail(name string) string {
	return name + "-" + strconv.FormatInt(time.Now().UnixNano(), 10) + "@test.invalid"
}

func createTestUser(t *testing.T, q *db.Queries, name string) db.CreateUserRow {
	t.Helper()
	u, err := q.CreateUser(context.Background(), db.CreateUserParams{
		Email:        testEmail(name),
		PasswordHash: "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA",
		FirstName:    "Test",
		LastName:     name,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	return u
}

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
	err := q.CreateSession(context.Background(), db.CreateSessionParams{
		TokenHash:         tokenHash(token),
		UserID:            userID,
		CreatedAt:         base,
		ExpiresAt:         base.Add(idle),
		AbsoluteExpiresAt: base.Add(absolute),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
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

	newEmail := testEmail("moved")
	if got, err = q.UpdateUserProfile(ctx, db.UpdateUserProfileParams{UserID: u.UserID, Email: &newEmail}); err != nil || got.Email != newEmail {
		t.Errorf("email change = %+v, %v", got, err)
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

// A session is valid strictly before expires_at: at that exact moment it
// is gone, like an unknown token.
func TestGetSessionOnlyWhileValid(t *testing.T) {
	q := testTxQueries(t)
	ctx := context.Background()
	u := createTestUser(t, q, "session")
	createTestSession(t, q, u.UserID, "tok", time.Hour, 24*time.Hour)

	got, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash("tok"), Now: base.Add(time.Hour - time.Microsecond)})
	if err != nil || got.UserID != u.UserID || !got.ExpiresAt.Equal(base.Add(time.Hour)) {
		t.Errorf("just before expiry: %+v, %v; want the session", got, err)
	}
	for name, params := range map[string]db.GetSessionParams{
		"at expires_at": {TokenHash: tokenHash("tok"), Now: base.Add(time.Hour)},
		"unknown token": {TokenHash: tokenHash("other"), Now: base},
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
	if _, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash("z"), Now: base}); err != nil {
		t.Errorf("the other user's session: %v; want it untouched", err)
	}
}

// The cleanup job deletes in batches until a batch comes back short, and
// never touches a valid session.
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
	if _, err := q.GetSession(ctx, db.GetSessionParams{TokenHash: tokenHash("live"), Now: now}); err != nil {
		t.Errorf("the valid session: %v; want it untouched", err)
	}
}

// The table refuses impossible sessions, whatever the code does. Each case
// gets its own transaction: a failed statement ends the one it ran in.
func TestSessionsTableConstraints(t *testing.T) {
	tests := []struct {
		name           string
		hash           []byte
		created        time.Time
		expires, limit time.Time
		wantConstraint string
	}{
		{"a hash that isn't SHA-256", []byte("short"), base, base.Add(time.Hour), base.Add(2 * time.Hour), "sessions_token_hash_is_sha256"},
		{"expiring before it was made", tokenHash("x"), base, base.Add(-time.Hour), base.Add(time.Hour), "sessions_expires_after_creation"},
		{"expiring after its absolute limit", tokenHash("x"), base, base.Add(3 * time.Hour), base.Add(2 * time.Hour), "sessions_expires_within_limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := testTxQueries(t)
			u := createTestUser(t, q, "constraint")
			err := q.CreateSession(context.Background(), db.CreateSessionParams{
				TokenHash: tt.hash, UserID: u.UserID, CreatedAt: tt.created, ExpiresAt: tt.expires, AbsoluteExpiresAt: tt.limit,
			})
			if code, constraint := pgCode(err); code != "23514" || constraint != tt.wantConstraint {
				t.Errorf("err = %v (code %q, constraint %q), want a check violation on %s", err, code, constraint, tt.wantConstraint)
			}
		})
	}
}
