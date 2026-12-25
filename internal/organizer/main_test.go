package organizer

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// leakDomain ends the email of every user this package's tests create
// (user()), so the leak check counts only this package's rows: other
// packages' tests run at the same time on the same database.
const leakDomain = "@organizer.test.invalid"

// TestMain runs the package's tests, then fails the run if they left users
// or holds behind in the database (5b review, item 2: a committed test's
// buyer was never deleted). Only rows of this package's users count, and
// only growth: rows an earlier run left (a test binary killed by its
// -timeout skips every cleanup) don't fail this one.
func TestMain(m *testing.M) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		os.Exit(m.Run())
	}
	before, err := countLeakable(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "leak check: count before the tests:", err)
		os.Exit(1)
	}
	code := m.Run()
	after, err := countLeakable(url)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "leak check: count after the tests:", err)
		code = 1
	case after.users > before.users || after.holds > before.holds:
		fmt.Fprintf(os.Stderr, "leak check: the tests left %d users and %d holds behind (users ending %s)\n",
			after.users-before.users, after.holds-before.holds, leakDomain)
		code = 1
	}
	os.Exit(code)
}

type leakCounts struct{ users, holds int }

func countLeakable(url string) (leakCounts, error) {
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		return leakCounts{}, err
	}
	defer conn.Close(context.Background())
	var c leakCounts
	err = conn.QueryRow(context.Background(), `
SELECT
  (SELECT count(*) FROM users WHERE email LIKE '%' || $1),
  (SELECT count(*) FROM holds h JOIN users u ON u.user_id = h.user_id WHERE u.email LIKE '%' || $1)`,
		leakDomain).Scan(&c.users, &c.holds)
	return c, err
}
