package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// Repository is the auth package's data access (one per package): the
// users and sessions tables. It works on the pool or inside a transaction
// (signup creates the account and its session in one; the password change,
// step 7, deletes the other sessions in its own). Its session methods are
// in session.go.
type Repository struct {
	q    *db.Queries
	conn Conn
}

// Conn is what a Repository runs on: the pool, or a transaction. Both run
// queries and can begin a transaction (inside a transaction, a savepoint).
type Conn interface {
	db.DBTX
	database.Beginner
}

// NewRepository returns a repository using conn, a pool or a transaction.
func NewRepository(conn Conn) *Repository {
	return &Repository{q: db.New(conn), conn: conn}
}

// inTx runs fn with a repository inside one transaction: committed if fn
// returns nil, rolled back otherwise.
func (r *Repository) inTx(ctx context.Context, fn func(tx *Repository) error) error {
	return database.WithTx(ctx, r.conn, func(tx pgx.Tx) error {
		return fn(NewRepository(tx))
	})
}

// User is a fan's account as the API shows it: never the password hash.
type User struct {
	ID        int64     `json:"user_id"`
	Email     string    `json:"email"`
	FirstName string    `json:"first_name"`
	LastName  string    `json:"last_name"`
	CreatedAt time.Time `json:"created_at"`
}

// userWithHash is a user and their password hash, only for login.
type userWithHash struct {
	User
	PasswordHash string
}

var (
	// errEmailTaken: another account has this email (signup: 409).
	errEmailTaken = errors.New("auth: email already has an account")
	// errNoUser: no account has this email.
	errNoUser = errors.New("auth: no such user")
)

// uniqueViolation is Postgres's error code for a duplicate key.
const uniqueViolation = "23505"

// createUser stores a new fan. A taken email is errEmailTaken: the unique
// violation on users_email_key, the database's own guarantee, so two
// signups racing for one email can't both succeed.
func (r *Repository) createUser(ctx context.Context, email, passwordHash, firstName, lastName string) (User, error) {
	row, err := r.q.CreateUser(ctx, db.CreateUserParams{
		Email: email, PasswordHash: passwordHash, FirstName: firstName, LastName: lastName,
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == "users_email_key" {
			return User{}, errEmailTaken
		}
		return User{}, fmt.Errorf("create user: %w", err)
	}
	return User{ID: row.UserID, Email: row.Email, FirstName: row.FirstName, LastName: row.LastName,
		CreatedAt: row.CreatedAt.UTC()}, nil
}

// userByEmail returns the account with email and its password hash, or
// errNoUser.
func (r *Repository) userByEmail(ctx context.Context, email string) (userWithHash, error) {
	row, err := r.q.GetUserByEmail(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		return userWithHash{}, errNoUser
	}
	if err != nil {
		return userWithHash{}, fmt.Errorf("get user by email: %w", err)
	}
	return userWithHash{
		User: User{ID: row.UserID, Email: row.Email, FirstName: row.FirstName, LastName: row.LastName,
			CreatedAt: row.CreatedAt.UTC()},
		PasswordHash: row.PasswordHash,
	}, nil
}

// rehashPassword replaces oldHash with newHash, only while oldHash is
// still stored (see RehashUserPassword in db/queries/auth.sql), and
// reports whether it did.
func (r *Repository) rehashPassword(ctx context.Context, userID int64, oldHash, newHash string) (bool, error) {
	n, err := r.q.RehashUserPassword(ctx, db.RehashUserPasswordParams{UserID: userID, OldHash: oldHash, NewHash: newHash})
	if err != nil {
		return false, fmt.Errorf("rehash password: %w", err)
	}
	return n == 1, nil
}

// errNoAccount: no account has this user ID (GET /me for a session whose
// user is gone; the foreign key makes that a bug).
var errNoAccount = errors.New("auth: no account with this user ID")

// userByID returns the account with userID, never its password hash, or
// errNoAccount.
func (r *Repository) userByID(ctx context.Context, userID int64) (User, error) {
	row, err := r.q.GetUser(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, errNoAccount
	}
	if err != nil {
		return User{}, fmt.Errorf("get user: %w", err)
	}
	return User{ID: row.UserID, Email: row.Email, FirstName: row.FirstName, LastName: row.LastName,
		CreatedAt: row.CreatedAt.UTC()}, nil
}

// passwordHash returns userID's stored password hash, or errNoAccount.
func (r *Repository) passwordHash(ctx context.Context, userID int64) (string, error) {
	hash, err := r.q.GetUserPasswordHash(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNoAccount
	}
	if err != nil {
		return "", fmt.Errorf("get password hash: %w", err)
	}
	return hash, nil
}

// updateNames changes the names that are given (not nil) and keeps the
// others. The email is never changed here: changing it waits for email
// verification (decided 2026-11-28).
func (r *Repository) updateNames(ctx context.Context, userID int64, firstName, lastName *string) (User, error) {
	row, err := r.q.UpdateUserProfile(ctx, db.UpdateUserProfileParams{UserID: userID, FirstName: firstName, LastName: lastName})
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, errNoAccount
	}
	if err != nil {
		return User{}, fmt.Errorf("update profile: %w", err)
	}
	return User{ID: row.UserID, Email: row.Email, FirstName: row.FirstName, LastName: row.LastName,
		CreatedAt: row.CreatedAt.UTC()}, nil
}

// changePassword replaces oldHash with newHash, only while oldHash is still
// stored (ChangeUserPassword), and reports whether it did. It must run
// first in the password change's transaction (see the query).
func (r *Repository) changePassword(ctx context.Context, userID int64, oldHash, newHash string) (bool, error) {
	n, err := r.q.ChangeUserPassword(ctx, db.ChangeUserPasswordParams{UserID: userID, OldHash: oldHash, NewHash: newHash})
	if err != nil {
		return false, fmt.Errorf("change password: %w", err)
	}
	return n == 1, nil
}
