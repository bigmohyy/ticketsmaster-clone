package database

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// These tests need no database.

func TestDefaultOptionsAreValid(t *testing.T) {
	if err := DefaultOptions().validate(); err != nil {
		t.Fatalf("DefaultOptions should be valid, got: %v", err)
	}
}

func TestValidateReportsEveryProblem(t *testing.T) {
	// Every field is zero. MinConns = 0 is valid on its own (0 idle
	// connections), so it is the one field this test doesn't expect.
	err := Options{}.validate()

	if err == nil {
		t.Fatal("expected an error for zero options, got nil")
	}
	for _, want := range []string{"MaxConns", "MaxConnLifetime", "MaxConnIdleTime", "ConnectTimeout", "PingTimeout"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %s, got: %v", want, err)
		}
	}
}

func TestValidateMinConnsWithinRange(t *testing.T) {
	opts := DefaultOptions()
	opts.MinConns = opts.MaxConns + 1

	err := opts.validate()
	if err == nil || !strings.Contains(err.Error(), "MinConns") {
		t.Fatalf("expected a MinConns error when MinConns > MaxConns, got: %v", err)
	}
}

func TestValidatePingMustOutlastConnect(t *testing.T) {
	opts := DefaultOptions()
	opts.PingTimeout = opts.ConnectTimeout

	if err := opts.validate(); err == nil {
		t.Fatal("expected an error when PingTimeout equals ConnectTimeout, got nil")
	}
}

// These tests need a running database. They are skipped unless DATABASE_URL
// is set, e.g. in PowerShell:
//
//	$env:DATABASE_URL="postgres://mohy:dev@localhost:5433/ticketing?sslmode=disable"
//	go test ./internal/platform/database/ -v

func testDatabaseURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	return url
}

// WithSnapshot on the pool runs a read-only REPEATABLE READ transaction.
func TestWithSnapshotIsReadOnlyRepeatableRead(t *testing.T) {
	ctx := context.Background()
	pool, err := NewPool(ctx, testDatabaseURL(t), DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	var level, readOnly string
	err = WithSnapshot(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SHOW transaction_isolation").Scan(&level); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SHOW transaction_read_only").Scan(&readOnly)
	})
	if err != nil || level != "repeatable read" || readOnly != "on" {
		t.Errorf("isolation %q, read only %q, err %v; want repeatable read, on", level, readOnly, err)
	}

	err = WithSnapshot(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "CREATE TEMP TABLE snapshot_write_test (x int)")
		return err
	})
	if err == nil {
		t.Error("a write inside WithSnapshot succeeded, want it refused")
	}
}

func TestNewPoolConnects(t *testing.T) {
	pool, err := NewPool(context.Background(), testDatabaseURL(t), DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()
}

func TestNewPoolFailsFastWhenUnreachable(t *testing.T) {
	opts := DefaultOptions()
	opts.ConnectTimeout = time.Second
	opts.PingTimeout = 2 * time.Second

	// Port 1 has nothing listening on it.
	start := time.Now()
	_, err := NewPool(context.Background(), "postgres://user:pass@localhost:1/db", opts)
	if err == nil {
		t.Fatal("expected an error for an unreachable database, got nil")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("should fail within the ping timeout, took %s", elapsed)
	}
}

func TestWithTxCommitsAndRollsBack(t *testing.T) {
	pool, err := NewPool(context.Background(), testDatabaseURL(t), DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	// A temporary table only exists for one connection, so this test uses a
	// real table name that won't collide with the schema, and drops it after.
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS withtx_test (n int)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	defer pool.Exec(ctx, `DROP TABLE withtx_test`)

	// A function that returns an error: its insert must be rolled back.
	errBoom := errors.New("boom")
	err = WithTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO withtx_test VALUES (1)`); err != nil {
			return err
		}
		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("WithTx should return fn's error, got: %v", err)
	}

	// A function that succeeds: its insert must be committed.
	err = WithTx(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO withtx_test VALUES (2)`)
		return err
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}

	var sum int
	if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM(n), 0) FROM withtx_test`).Scan(&sum); err != nil {
		t.Fatalf("query: %v", err)
	}
	if sum != 2 {
		t.Errorf("only the committed row (2) should exist, got sum %d", sum)
	}
}
