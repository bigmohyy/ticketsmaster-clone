// Package stacktest gives the load-test tools' tests a database of their
// own, on DATABASE_URL's server: created empty, migrated on request, marked
// as the stack's (through the connection's options), dropped at the end.
package stacktest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" driver, for goose
	"github.com/pressly/goose/v3"

	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/stack"
)

// Database is a throwaway database.
type Database struct {
	// URL connects without the load-test mark, as the dev database would.
	URL string
	// MarkedURL connects with it, as the stack's Postgres does.
	MarkedURL string
}

// New creates an empty database, or skips the test without DATABASE_URL.
func New(t *testing.T) Database {
	t.Helper()
	adminURL := os.Getenv("DATABASE_URL")
	if adminURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "loadtest_test_" + hex.EncodeToString(b)
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		_ = admin.Close(ctx)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
		_ = admin.Close(ctx)
	})
	u, err := url.Parse(adminURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	db := Database{URL: u.String()}
	q := u.Query()
	q.Set("options", "-c "+stack.PurposeSetting+"="+stack.PurposeValue)
	u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20") // pgx reads + literally
	db.MarkedURL = u.String()
	return db
}

// Migrated is New, with our migrations and fakepay's run.
func Migrated(t *testing.T) Database {
	t.Helper()
	db := New(t)
	db.Migrate(t)
	return db
}

// Migrate runs our migrations and fakepay's, as the stack's one-shot
// services do.
func (db Database) Migrate(t *testing.T) {
	t.Helper()
	root := repoRoot(t)
	migrate(t, db.URL, filepath.Join(root, "db", "migrations"), "")
	migrate(t, db.URL, filepath.Join(root, "db", "fakepay", "migrations"), "fakepay_goose_db_version")
}

func migrate(t *testing.T, dbURL, dir, table string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	opts := []goose.ProviderOption{goose.WithDisableGlobalRegistry(true)}
	if table != "" {
		opts = append(opts, goose.WithTableName(table))
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS(dir), opts...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrate %s: %v", dir, err)
	}
}

// repoRoot is the repository's root: three folders up from this file.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("no caller information")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}
