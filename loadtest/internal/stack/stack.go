// Package stack holds what the load-test tools share about the load-test
// stack (loadtest/compose.yaml): where its Postgres is, and the check that a
// database is that one before they touch it.
package stack

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// DefaultDatabaseURL is the stack's Postgres as seen from this machine.
const DefaultDatabaseURL = "postgres://loadtest:loadtest@127.0.0.1:5435/ticketing?sslmode=disable"

// The Postgres setting only the stack's database has (step 4b, G2 A): lt-db
// starts with -c ticketsmaster.purpose=loadtest.
const (
	PurposeSetting = "ticketsmaster.purpose"
	PurposeValue   = "loadtest"
)

// ErrNotLoadTest means the database isn't the load-test stack's.
var ErrNotLoadTest = errors.New("not the load-test database")

// Connect opens a pool on dbURL and refuses it unless CheckDatabase passes.
func Connect(ctx context.Context, dbURL, appName string) (*pgxpool.Pool, error) {
	opts := database.DefaultOptions()
	opts.AppName = appName
	opts.MinConns = 0
	pool, err := database.NewPool(ctx, dbURL, opts)
	if err != nil {
		return nil, fmt.Errorf("connect to the stack's Postgres: %w", err)
	}
	if err := CheckDatabase(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// CheckDatabase refuses any database but the stack's, and one whose
// migrations haven't run. It guards against mistakes, such as the dev
// database's URL: anyone who sets the setting on purpose gets through.
func CheckDatabase(ctx context.Context, pool *pgxpool.Pool) error {
	var purpose *string
	if err := pool.QueryRow(ctx, "SELECT current_setting($1, true)", PurposeSetting).Scan(&purpose); err != nil {
		return fmt.Errorf("read %s: %w", PurposeSetting, err)
	}
	if purpose == nil || *purpose != PurposeValue {
		got := "unset"
		if purpose != nil {
			got = fmt.Sprintf("%q", *purpose)
		}
		return fmt.Errorf("%w: %s is %s, want %q (only loadtest/compose.yaml's lt-db has it); refusing to go on",
			ErrNotLoadTest, PurposeSetting, got, PurposeValue)
	}
	var migrated bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('public.events') IS NOT NULL AND to_regclass('public.sessions') IS NOT NULL").Scan(&migrated); err != nil {
		return fmt.Errorf("look for the schema: %w", err)
	}
	if !migrated {
		return errors.New("the database has no schema: the stack's migrations haven't run")
	}
	return nil
}
