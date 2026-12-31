package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// fan is one generated fan with a session.
type fan struct {
	userID int64
	email  string
	cookie string // the session cookie's value
}

// fanEmail is fan n's email (1-based): fan-000001@loadtest.invalid.
func fanEmail(n int) string { return fmt.Sprintf("fan-%06d@loadtest.invalid", n) }

// sessionWorkers is how many sessions are created at once: below the pool's
// connections, so each worker has one.
const sessionWorkers = 8

// writeFans creates the fans with one shared password, hashed once with the
// API's own hasher, so the login scenario logs in for real; then a session
// for each with auth.Sessions.Create, the code a login runs (G3 A), signed
// with the stack's SESSION_TOKEN_SECRET.
func writeFans(ctx context.Context, pool *pgxpool.Pool, n int, password string, lifetime auth.SessionLifetime,
	tokenSecret []byte) ([]fan, auth.Session, error) {
	hash, err := auth.NewPasswordHasher(1).Hash(password)
	if err != nil {
		return nil, auth.Session{}, fmt.Errorf("hash the fans' password: %w", err)
	}

	fans := make([]fan, n)
	err = database.WithTx(ctx, pool, func(tx pgx.Tx) error {
		rows := make([][]any, n)
		for i := range rows {
			rows[i] = []any{fanEmail(i + 1), hash, "Load", fmt.Sprintf("Fan %06d", i+1)}
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"users"}, []string{"email", "password_hash", "first_name", "last_name"},
			pgx.CopyFromRows(rows)); err != nil {
			return fmt.Errorf("copy the fans: %w", err)
		}
		// The database had no users before (checkThrowaway), so these are
		// the fans, and email order is creation order.
		back, err := tx.Query(ctx, "SELECT user_id, email FROM users ORDER BY email")
		if err != nil {
			return fmt.Errorf("read the fans back: %w", err)
		}
		i := 0
		var id int64
		var email string
		_, err = pgx.ForEachRow(back, []any{&id, &email}, func() error {
			if i >= n || email != fanEmail(i+1) {
				return fmt.Errorf("fan %d of %d reads back as %s", i+1, n, email) // a bug, or another writer
			}
			fans[i] = fan{userID: id, email: email}
			i++
			return nil
		})
		if err != nil {
			return fmt.Errorf("read the fans back: %w", err)
		}
		if i != n {
			return fmt.Errorf("read back %d fans, want %d", i, n)
		}
		return nil
	})
	if err != nil {
		return nil, auth.Session{}, err
	}

	// No cache: Create doesn't read, and the cache holds only sessions a
	// lookup has read. The read cap is required but never consulted here.
	sessions, err := auth.NewSessions(auth.NewRepository(pool), nil,
		auth.SessionReadLimit{Limiter: ratelimit.NewMemory(1), Rule: ratelimit.Rule{Name: "unused", Limit: 1, Per: time.Second}},
		lifetime, tokenSecret, time.Now)
	if err != nil {
		return nil, auth.Session{}, err
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		sample   auth.Session
		next     = make(chan int)
	)
	for range sessionWorkers {
		wg.Go(func() {
			for i := range next {
				token, s, err := sessions.Create(ctx, fans[i].userID, hash)
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = fmt.Errorf("create %s's session: %w", fans[i].email, err)
				}
				if i == 0 {
					sample = s
				}
				mu.Unlock()
				fans[i].cookie = token
			}
		})
	}
	for i := range fans {
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if failed || ctx.Err() != nil {
			break
		}
		next <- i
	}
	close(next)
	wg.Wait()
	if firstErr == nil {
		firstErr = ctx.Err()
	}
	return fans, sample, firstErr
}
