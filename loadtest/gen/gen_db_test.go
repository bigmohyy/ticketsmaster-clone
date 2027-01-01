package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/joho/godotenv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/stack"
	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/stacktest"
)

// TestGenerate runs the generator on a database of its own (stacktest):
// refused before the schema exists, refused without the load-test mark,
// then a small generation whose files, sessions and rows are checked, then
// refused a second time.
func TestGenerate(t *testing.T) {
	db := stacktest.New(t)
	plainURL, markedURL := db.URL, db.MarkedURL
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	env, err := godotenv.Read("../loadtest.env")
	if err != nil {
		t.Fatal(err)
	}
	sz := sizes{sections: 5, rows: 3, seatsPerRow: 4, rushTickets: 7, fans: 25}
	settingsFor := func(dbURL, out string) settings {
		return settings{env: env, dbURL: dbURL, outDir: out, password: defaultPassword, sizes: sz}
	}
	out := filepath.Join(t.TempDir(), "out")

	// Before the migrations: refused, nothing written.
	if err := run(ctx, settingsFor(markedURL, out), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "no schema") {
		t.Fatalf("run before the migrations = %v, want the no-schema refusal", err)
	}
	db.Migrate(t)

	// Without the mark (as the dev database): refused.
	if err := run(ctx, settingsFor(plainURL, out), &bytes.Buffer{}); !errors.Is(err, stack.ErrNotLoadTest) {
		t.Fatalf("run without the mark = %v, want stack.ErrNotLoadTest", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a refused run created the output folder")
	}

	var log bytes.Buffer
	if err := run(ctx, settingsFor(markedURL, out), &log); err != nil {
		t.Fatalf("run = %v\n%s", err, log.String())
	}
	t.Log("\n" + log.String())

	var m manifest
	b, err := os.ReadFile(filepath.Join(out, manifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.BigEvent.Tickets != sz.seats() || m.RushEvent.Tickets != sz.rushTickets || m.Fans != sz.fans || len(m.SectionIDs) != sz.sections {
		t.Errorf("manifest counts: big %d, rush %d, fans %d, sections %d; want %d, %d, %d, %d",
			m.BigEvent.Tickets, m.RushEvent.Tickets, m.Fans, len(m.SectionIDs), sz.seats(), sz.rushTickets, sz.fans, sz.sections)
	}
	sum := 0
	for _, r := range m.BigEvent.Releases {
		sum += r.Tickets
	}
	if len(m.BigEvent.Releases) != len(planTiers(sz.sections)) || sum != sz.seats() {
		t.Errorf("big event releases %+v: want %d tiers adding up to %d tickets", m.BigEvent.Releases, len(planTiers(sz.sections)), sz.seats())
	}
	// 7 rush tickets in sections of 12 seats: all in section 1.
	if r := m.RushEvent.Releases; len(r) != 1 || r[0].FirstSection != 1 || r[0].LastSection != 1 || !m.RushEvent.HighDemand {
		t.Errorf("rush event %+v", m.RushEvent)
	}

	// Every cookie is a session the API would accept: looked up with the
	// API's own code and the stack's secret, it names its fan.
	f, err := os.Open(filepath.Join(out, fansFile))
	if err != nil {
		t.Fatal(err)
	}
	records, err := csv.NewReader(f).ReadAll()
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != sz.fans+1 {
		t.Fatalf("fans.csv has %d lines, want %d", len(records), sz.fans+1)
	}
	cfg, err := config.Load(func(k string) string {
		if k == "DATABASE_URL" {
			return plainURL
		}
		return env[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := database.NewPool(ctx, plainURL, database.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	sessions, err := auth.NewSessions(auth.NewRepository(pool), nil,
		auth.SessionReadLimit{Limiter: ratelimit.NewMemory(100), Rule: ratelimit.Rule{Name: "test", Limit: 1000, Per: time.Second}},
		auth.SessionLifetime{Idle: cfg.Auth.SessionIdle, Absolute: cfg.Auth.SessionAbsolute}, cfg.Auth.SessionTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i, rec := range records[1:] {
		if rec[1] != fanEmail(i+1) || seen[rec[2]] {
			t.Fatalf("fan %d: %v (want email %s and a cookie of its own)", i+1, rec, fanEmail(i+1))
		}
		seen[rec[2]] = true
		s, err := sessions.Lookup(ctx, rec[2])
		if err != nil {
			t.Fatalf("fan %d's cookie: %v", i+1, err)
		}
		if got := rec[0]; got != strconv.FormatInt(s.UserID, 10) {
			t.Fatalf("fan %d's cookie belongs to user %d, the file says %s", i+1, s.UserID, got)
		}
	}

	// The shared password is the one stored, so the login scenario can log in.
	var hash string
	if err := pool.QueryRow(ctx, "SELECT password_hash FROM users WHERE email = $1", fanEmail(1)).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := auth.NewPasswordHasher(1).Check(defaultPassword, hash); err != nil || !ok {
		t.Errorf("the fans' password doesn't match their hash: %v, %v", ok, err)
	}

	// A second run on the same database: refused, and the files stay.
	if err := run(ctx, settingsFor(markedURL, out), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "already has") {
		t.Fatalf("second run = %v, want the already-has-data refusal", err)
	}
	if _, err := os.Stat(filepath.Join(out, manifestFile)); err != nil {
		t.Errorf("a refused run removed the manifest: %v", err)
	}
}
