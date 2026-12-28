// Package database owns the connection to PostgreSQL: creating the
// connection pool and running functions inside transactions. It knows
// nothing about tickets, holds or any other business concept.
package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Options controls the size and behaviour of the connection pool.
//
// Every field is used exactly as given: there are no hidden defaults, so a
// zero means zero. Start from DefaultOptions and change only what you need:
//
//	opts := database.DefaultOptions()
//	opts.MaxConns = 20
//	opts.MinConns = 0
type Options struct {
	// MaxConns is the most connections the pool will open at once.
	// Requests beyond this wait for a connection to be returned.
	// Must be at least 1.
	MaxConns int32

	// MinConns is how many connections the pool keeps open even when idle,
	// so the first requests after a quiet period don't pay to connect.
	// 0 keeps no idle connections. Must be between 0 and MaxConns.
	MinConns int32

	// MaxConnLifetime closes connections after this age, so long-running
	// processes pick up database changes (failover, new credentials).
	// Must be greater than 0.
	MaxConnLifetime time.Duration

	// MaxConnIdleTime closes connections that have been unused this long.
	// Must be greater than 0.
	MaxConnIdleTime time.Duration

	// ConnectTimeout limits how long opening one connection may take,
	// so an unreachable database fails fast instead of hanging.
	// It applies to every connection the pool opens, for the pool's lifetime.
	// Must be greater than 0.
	ConnectTimeout time.Duration

	// PingTimeout limits the whole startup check in NewPool: opening a
	// connection (itself limited by ConnectTimeout) and then running a query.
	// Must be longer than ConnectTimeout, so a slow but successful connection
	// still leaves time for the query.
	PingTimeout time.Duration

	// AppName is shown in Postgres (pg_stat_activity), which makes it easy
	// to see which service owns a connection or a slow query.
	// If empty, any application_name in the connection URL is kept.
	AppName string

	// Tracer, if set, is told of every query, batch and COPY (step 3c:
	// tracing.DBTracer). nil traces nothing.
	Tracer pgx.QueryTracer
}

// DefaultOptions returns sensible settings for a small service.
func DefaultOptions() Options {
	return Options{
		MaxConns:        10,
		MinConns:        2,
		MaxConnLifetime: time.Hour,
		MaxConnIdleTime: 5 * time.Minute,
		ConnectTimeout:  5 * time.Second,
		PingTimeout:     10 * time.Second,
		AppName:         "ticketsmaster",
	}
}

// validate checks every field and reports all problems together, so they
// can be fixed in one go.
func (o Options) validate() error {
	var errs []error

	if o.MaxConns < 1 {
		errs = append(errs, fmt.Errorf("MaxConns must be at least 1, got %d", o.MaxConns))
	}
	if o.MinConns < 0 || o.MinConns > o.MaxConns {
		errs = append(errs, fmt.Errorf("MinConns must be between 0 and MaxConns (%d), got %d", o.MaxConns, o.MinConns))
	}
	if o.MaxConnLifetime <= 0 {
		errs = append(errs, fmt.Errorf("MaxConnLifetime must be greater than 0, got %s", o.MaxConnLifetime))
	}
	if o.MaxConnIdleTime <= 0 {
		errs = append(errs, fmt.Errorf("MaxConnIdleTime must be greater than 0, got %s", o.MaxConnIdleTime))
	}
	if o.ConnectTimeout <= 0 {
		errs = append(errs, fmt.Errorf("ConnectTimeout must be greater than 0, got %s", o.ConnectTimeout))
	}
	if o.PingTimeout <= o.ConnectTimeout {
		errs = append(errs, fmt.Errorf("PingTimeout (%s) must be longer than ConnectTimeout (%s)", o.PingTimeout, o.ConnectTimeout))
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid database options:\n%w", errors.Join(errs...))
	}
	return nil
}

// NewPool creates a connection pool and verifies the database is reachable.
// It fails at startup, rather than on the first request, if the options or
// URL are invalid, the credentials are wrong or the database is down.
// opts is used exactly as given; start from DefaultOptions.
// The caller owns the pool and must call Close on it when shutting down.
func NewPool(ctx context.Context, databaseURL string, opts Options) (*pgxpool.Pool, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}

	// pgx hides the password in parse errors, so wrapping them is safe to log.
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}

	cfg.MaxConns = opts.MaxConns
	cfg.MinConns = opts.MinConns
	cfg.MaxConnLifetime = opts.MaxConnLifetime
	cfg.MaxConnIdleTime = opts.MaxConnIdleTime
	cfg.ConnConfig.ConnectTimeout = opts.ConnectTimeout
	if opts.AppName != "" {
		cfg.ConnConfig.RuntimeParams["application_name"] = opts.AppName
	}
	cfg.ConnConfig.Tracer = opts.Tracer

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}

	// Creating the pool doesn't guarantee a working connection, so check now.
	pingCtx, cancel := context.WithTimeout(ctx, opts.PingTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return pool, nil
}

// Beginner starts a transaction: a *pgxpool.Pool, or a pgx.Tx (whose
// Begin starts a savepoint).
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// WithTx runs fn inside a transaction. If fn returns an error or panics,
// every change it made is rolled back; otherwise the transaction is committed.
//
// Everything fn does must go through tx, not the pool: work done through the
// pool runs outside the transaction and is not rolled back.
//
// conn is usually the pool. It may also be a transaction already open (a
// test's, rolled back at its end): fn then runs in a savepoint inside it,
// committed or rolled back the same way.
func WithTx(ctx context.Context, conn Beginner, fn func(tx pgx.Tx) error) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	// Rollback is a no-op once Commit has succeeded, so this only takes
	// effect when fn fails, Commit fails, or fn panics. It uses a context
	// that can't be cancelled, so a client disconnecting mid-request can't
	// stop the rollback from running. Its error is ignored on purpose: if a
	// rollback fails, pgx closes the connection, which discards the
	// transaction's changes anyway.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if err := fn(tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// optionsBeginner starts a transaction with options: *pgxpool.Pool does.
// A pgx.Tx doesn't (a savepoint can't change the isolation level).
type optionsBeginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// WithSnapshot runs fn in a read-only REPEATABLE READ transaction: every
// query in fn sees the database as it was at its first query, so several
// reads that belong together (a page built from five queries) can't mix
// moments. On the pool, fn can't write (Postgres refuses it). The
// transaction is committed when fn returns nil, rolled back otherwise.
//
// conn is usually the pool. When it is a transaction already open (a
// test's), fn runs in a savepoint of it, which is neither read-only nor
// REPEATABLE READ: it keeps that transaction's own settings, since
// Postgres sets them only when a transaction begins. So a test can't rely
// on WithSnapshot to refuse a write.
func WithSnapshot(ctx context.Context, conn Beginner, fn func(tx pgx.Tx) error) error {
	ob, ok := conn.(optionsBeginner)
	if !ok {
		return WithTx(ctx, conn, fn)
	}
	return WithTx(ctx, snapshotBeginner{ob}, fn)
}

// snapshotBeginner begins read-only REPEATABLE READ transactions.
type snapshotBeginner struct{ optionsBeginner }

// Begin begins a read-only REPEATABLE READ transaction.
func (b snapshotBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	return b.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
}
