package e2e

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" database/sql driver goose needs
	"github.com/pressly/goose/v3"
)

// The databases the harness creates on the Postgres of DATABASE_URL
// (docs/api-design.md 7.2, E4). DATABASE_URL's own database is only
// connected to, never written: every test gets a database of its own.
const (
	// templatePrefix names the migrated and seeded database each test's
	// database is copied from. The rest of the name is a hash of the
	// migrations, the seed and the current hour (the seed's dates are
	// relative to when it runs), so a changed migration or an hour later
	// builds a new one, and one built earlier is reused across test runs.
	templatePrefix = "e2e_template_"
	// testDBPrefix names a test's own database: the prefix, the Unix time it
	// was made, and a random suffix. A run killed before its cleanup leaves
	// one behind; the next template build drops those over an hour old.
	testDBPrefix = "e2e_test_"
	// staleTestDB is the age past which a test database is a leftover.
	staleTestDB = time.Hour

	// ddlLock is the advisory lock (any number no other code uses) held
	// while building a template or copying one: Postgres refuses to copy a
	// database while anything else is connected to it, so two test
	// processes must take turns.
	ddlLock = 7_202_001
)

// The migration directories and the seed, relative to the repository root.
const (
	ourMigrations     = "db/migrations"
	fakepayMigrations = "db/fakepay/migrations"
	fakepayGooseTable = "fakepay_goose_db_version"
	seedFile          = "db/seed/dev.sql"
)

// testDatabase is one test's database.
type testDatabase struct {
	name string
	url  string
}

// createTestDatabase copies the current template (building it first if it
// doesn't exist) into a new database, and returns it.
func createTestDatabase(ctx context.Context, adminURL string) (testDatabase, error) {
	root, err := repoRoot()
	if err != nil {
		return testDatabase{}, err
	}
	template, err := templateName(root, time.Now())
	if err != nil {
		return testDatabase{}, err
	}

	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return testDatabase{}, fmt.Errorf("connect to DATABASE_URL: %w", err)
	}
	defer func() { _ = admin.Close(context.Background()) }()

	// Session-level: released when admin closes, even after an error.
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock($1)", ddlLock); err != nil {
		return testDatabase{}, fmt.Errorf("take the e2e DDL lock: %w", err)
	}

	exists, err := databaseExists(ctx, admin, template)
	if err != nil {
		return testDatabase{}, err
	}
	if !exists {
		if err := buildTemplate(ctx, admin, adminURL, root, template); err != nil {
			return testDatabase{}, err
		}
	}

	name := fmt.Sprintf("%s%d_%s", testDBPrefix, time.Now().Unix(), randomHex(4))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+
		" TEMPLATE "+pgx.Identifier{template}.Sanitize()); err != nil {
		return testDatabase{}, fmt.Errorf("copy the template: %w", err)
	}
	u, err := withDatabase(adminURL, name)
	if err != nil {
		return testDatabase{}, err
	}
	return testDatabase{name: name, url: u}, nil
}

// dropTestDatabase drops db, ending any connection still open to it.
func dropTestDatabase(ctx context.Context, adminURL string, db testDatabase) error {
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return fmt.Errorf("connect to DATABASE_URL: %w", err)
	}
	defer func() { _ = admin.Close(context.Background()) }()
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{db.name}.Sanitize()+" WITH (FORCE)"); err != nil {
		return fmt.Errorf("drop the test database: %w", err)
	}
	return nil
}

// buildTemplate creates the template under a temporary name, migrates it
// (ours, then fakepay's), seeds it, and only then renames it, so a build
// that fails halfway never leaves a broken template under the real name.
// It also drops older templates and leftover test databases. The caller
// holds ddlLock.
func buildTemplate(ctx context.Context, admin *pgx.Conn, adminURL, root, template string) error {
	building := template + "_building"
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{building}.Sanitize()+" WITH (FORCE)"); err != nil {
		return fmt.Errorf("drop an unfinished template: %w", err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{building}.Sanitize()); err != nil {
		return fmt.Errorf("create the template: %w", err)
	}
	u, err := withDatabase(adminURL, building)
	if err != nil {
		return err
	}
	if err := migrate(ctx, u, filepath.Join(root, ourMigrations), ""); err != nil {
		return fmt.Errorf("our migrations: %w", err)
	}
	if err := migrate(ctx, u, filepath.Join(root, fakepayMigrations), fakepayGooseTable); err != nil {
		return fmt.Errorf("fakepay's migrations: %w", err)
	}
	if err := seed(ctx, u, filepath.Join(root, seedFile)); err != nil {
		return err
	}
	if _, err := admin.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{building}.Sanitize()+
		" RENAME TO "+pgx.Identifier{template}.Sanitize()); err != nil {
		return fmt.Errorf("publish the template: %w", err)
	}
	return dropLeftovers(ctx, admin, template, time.Now())
}

// migrate runs every migration in dir up, recording them in table (goose's
// default table when "").
func migrate(ctx context.Context, dbURL, dir, table string) error {
	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	opts := []goose.ProviderOption{goose.WithDisableGlobalRegistry(true)}
	if table != "" {
		opts = append(opts, goose.WithTableName(table))
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS(dir), opts...)
	if err != nil {
		return err
	}
	_, err = p.Up(ctx)
	return err
}

// seed runs the development seed, as `psql -v ON_ERROR_STOP=1` does: it is
// plain SQL, and sent without arguments pgx runs it as one simple-protocol
// script, stopping at the first error (the seed checks itself).
func seed(ctx context.Context, dbURL, file string) error {
	script, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("read the seed: %w", err)
	}
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, string(script)); err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	return nil
}

// dropLeftovers drops every template but current, and the test databases
// older than staleTestDB (their run was killed before its cleanup).
func dropLeftovers(ctx context.Context, admin *pgx.Conn, current string, now time.Time) error {
	rows, err := admin.Query(ctx, "SELECT datname FROM pg_database WHERE datname LIKE 'e2e\\_%'")
	if err != nil {
		return fmt.Errorf("list e2e databases: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("list e2e databases: %w", err)
	}
	for _, name := range names {
		if !isLeftover(name, current, now) {
			continue
		}
		if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
	}
	return nil
}

// isLeftover reports whether the e2e database name is an old template or a
// test database older than staleTestDB.
func isLeftover(name, currentTemplate string, now time.Time) bool {
	if strings.HasPrefix(name, templatePrefix) {
		// A "_building" one is stale too: only the holder of ddlLock builds,
		// and the caller renamed its own before calling.
		return name != currentTemplate
	}
	rest, ok := strings.CutPrefix(name, testDBPrefix)
	if !ok {
		return false
	}
	unix, _, ok := strings.Cut(rest, "_")
	if !ok {
		return false
	}
	sec, err := strconv.ParseInt(unix, 10, 64)
	if err != nil {
		return false
	}
	return now.Sub(time.Unix(sec, 0)) > staleTestDB
}

// templateName hashes everything that shapes the template's contents: every
// migration file (ours and fakepay's), the seed, and the current hour in UTC.
func templateName(root string, now time.Time) (string, error) {
	h := sha256.New()
	for _, dir := range []string{ourMigrations, fakepayMigrations} {
		files, err := fs.Glob(os.DirFS(filepath.Join(root, dir)), "*.sql")
		if err != nil {
			return "", err
		}
		sort.Strings(files)
		for _, f := range files {
			if err := hashFile(h, filepath.Join(root, dir, f), dir+"/"+f); err != nil {
				return "", err
			}
		}
	}
	if err := hashFile(h, filepath.Join(root, seedFile), seedFile); err != nil {
		return "", err
	}
	fmt.Fprintf(h, "hour %s\n", now.UTC().Format("2006-01-02T15"))
	return templatePrefix + hex.EncodeToString(h.Sum(nil))[:12], nil
}

// hashFile writes a file's name and contents to h. Line endings are
// normalized, so a Windows checkout (CRLF) and git's copy (LF) hash alike.
func hashFile(h interface{ Write([]byte) (int, error) }, path, label string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	fmt.Fprintf(h, "file %s\n", label)
	_, err = h.Write([]byte(strings.ReplaceAll(string(b), "\r\n", "\n")))
	return err
}

// databaseExists reports whether a database named name exists.
func databaseExists(ctx context.Context, admin *pgx.Conn, name string) (bool, error) {
	var exists bool
	err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("look for %s: %w", name, err)
	}
	return exists, nil
}

// withDatabase returns dbURL pointing at the database name instead.
func withDatabase(dbURL, name string) (string, error) {
	u, err := url.Parse(dbURL)
	if err != nil {
		// Not echoed: the URL holds the password.
		return "", errors.New("DATABASE_URL is not a URL (postgres://...)")
	}
	u.Path = "/" + name
	return u.String(), nil
}

// repoRoot walks up from the working directory (the test's package) to the
// directory holding go.mod.
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod above the working directory")
		}
		dir = parent
	}
}

// randomHex returns n random bytes as hex.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails (crypto/rand's documented contract)
	return hex.EncodeToString(b)
}
