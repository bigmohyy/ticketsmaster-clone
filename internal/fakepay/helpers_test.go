package fakepay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// testSecret is a webhook secret as configured: base64 of 32 bytes.
var testSecret = base64.StdEncoding.EncodeToString([]byte("fakepay test secret, 32 bytes!!!"))

// testTx returns a transaction rolled back when the test ends; skipped
// without DATABASE_URL, failed when fakepay's migrations aren't applied.
// Postgres's now() is the transaction's start throughout: tests move
// due times and expiries themselves. Tests touch only rows they create (an
// endpoint of their own), never lock a running fakepay's rows.
func testTx(t *testing.T) pgx.Tx {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	ctx := context.Background()
	pool, err := database.NewPool(ctx, url, database.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var ready bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'fakepay' AND table_name = 'outbox' AND column_name = 'deliver_until')`).Scan(&ready); err != nil || !ready {
		t.Fatalf("fakepay's migrations aren't all applied (%v): goose -dir db/fakepay/migrations -table fakepay_goose_db_version up"+
			" (a database at 20261214120000 from before its review: down, then up)", err)
	}
	return tx
}

// testEndpoint makes an endpoint of the test's own, sending to url. The
// service and the deliverer work on their endpoint's rows only, so a
// fakepay running on this machine and the test never touch each other's.
func testEndpoint(t *testing.T, tx pgx.Tx, url string) int64 {
	t.Helper()
	var id int64
	if err := tx.QueryRow(context.Background(), `INSERT INTO fakepay.endpoints (url, secret) VALUES ($1, $2) RETURNING id`, url, testSecret).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func exec(t *testing.T, tx pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// newTestService returns a service on the test's own endpoint.
func newTestService(t *testing.T, tx pgx.Tx, url string) *Service {
	t.Helper()
	return NewService(tx, testEndpoint(t, tx, url), "http://fakepay.test", testPolicy.RetryWindow)
}

// openSession creates a session expiring in an hour.
func openSession(t *testing.T, s *Service, reference string, cents int64) Session {
	t.Helper()
	session, created, err := s.CreateSession(context.Background(), CreateSessionInput{
		Reference: reference, AmountCents: cents, Currency: "USD", ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil || !created {
		t.Fatalf("CreateSession: %+v, created %v, %v", session, created, err)
	}
	return session
}

// outboxRow is an event as queued.
type outboxRow struct {
	ID, Type, Status       string
	Payload                map[string]any
	Attempts, Copies, Sent int
	FailFirst              int
	Held                   bool          // held_until set
	HeldFor                time.Duration // held_until - now()
	DueIn                  time.Duration // next_attempt_at - now()
	WindowLeft             time.Duration // deliver_until - now()
	Claimed                bool          // claimed_at set
}

// events returns the session's queued events, oldest first.
func events(t *testing.T, tx pgx.Tx, sessionID string) []outboxRow {
	t.Helper()
	rows, err := tx.Query(context.Background(), `SELECT id, event_type, status, payload::text, attempts, copies, sent_copies,
		fail_first, held_until IS NOT NULL, coalesce(extract(epoch FROM held_until - now()) * 1000, 0),
		extract(epoch FROM next_attempt_at - now()) * 1000, extract(epoch FROM deliver_until - now()) * 1000, claimed_at IS NOT NULL
		FROM fakepay.outbox WHERE session_id = $1 ORDER BY created_at, id`, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		var payload string
		var heldMs, dueMs, windowMs float64
		var attempts, copies, sent, failFirst int32
		if err := rows.Scan(&r.ID, &r.Type, &r.Status, &payload, &attempts, &copies, &sent, &failFirst,
			&r.Held, &heldMs, &dueMs, &windowMs, &r.Claimed); err != nil {
			t.Fatal(err)
		}
		r.Attempts, r.Copies, r.Sent, r.FailFirst = int(attempts), int(copies), int(sent), int(failFirst)
		ms := func(v float64) time.Duration {
			return time.Duration(v * float64(time.Millisecond)).Round(time.Millisecond)
		}
		r.HeldFor, r.DueIn, r.WindowLeft = ms(heldMs), ms(dueMs), ms(windowMs)
		if err := json.Unmarshal([]byte(payload), &r.Payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// makeDue makes every pending event of the test's endpoint due now (now()
// doesn't move inside the test's transaction).
func makeDue(t *testing.T, tx pgx.Tx, endpointID int64) {
	t.Helper()
	exec(t, tx, `UPDATE fakepay.outbox SET next_attempt_at = now() WHERE status = 'pending' AND endpoint_id = $1`, endpointID)
}

// keys returns a JSON object's keys, sorted, joined by commas.
func keys(m map[string]any) string {
	return strings.Join(slices.Sorted(maps.Keys(m)), ",")
}
