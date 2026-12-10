package db_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
)

// insertWindow inserts a window open from now for a day, in a savepoint of
// tx, so a refusal doesn't end the test's transaction; a nil code is a
// public window.
func insertWindow(t *testing.T, tx pgx.Tx, releaseID, eventID int64, code *string) error {
	t.Helper()
	ctx := context.Background()
	sp, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = sp.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
		VALUES ($1, $2, now(), now() + interval '1 day', $3)`, releaseID, eventID, code)
	if err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	if err := sp.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return nil
}

// wantRefused fails unless err is the Postgres error code from constraint.
func wantRefused(t *testing.T, what string, err error, wantCode, wantConstraint string) {
	t.Helper()
	if code, constraint := pgCode(err); code != wantCode || constraint != wantConstraint {
		t.Errorf("%s: %v (%s, %s); want refused with %s by %s", what, err, code, constraint, wantCode, wantConstraint)
	}
}

// newRelease adds a release to the event and returns its ID.
func newRelease(t *testing.T, tx pgx.Tx, eventID int64, name string) int64 {
	t.Helper()
	var id int64
	if err := tx.QueryRow(context.Background(), `INSERT INTO releases (event_id, release_name, price) VALUES ($1, $2, 10.00) RETURNING release_id`, eventID, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A presale code belongs to one release of its event (decided 2026-12-10;
// docs/api-design.md "Step 4 design" 4.6): the database refuses a second
// release of the event with the same code, with
// release_windows_presale_code_one_release (23P01, the organizer side's
// clear error in step 6). The same release may reuse its code in several
// windows; another event may use it; public windows (no code) are never
// compared. A window's event_id must be its release's (the composite
// foreign key).
func TestPresaleCodeBelongsToOneRelease(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 1)
	other := createHoldFixture(t, tx, 1)
	vip, fanClub := newRelease(t, tx, f.eventID, "VIP"), newRelease(t, tx, f.eventID, "Fan club")
	code := func(c string) *string { return &c }
	mustInsert := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v; want it allowed", what, err)
		}
	}

	mustInsert("VIP's code", insertWindow(t, tx, vip, f.eventID, code("METALLICA26")))
	mustInsert("the same code in another window of VIP", insertWindow(t, tx, vip, f.eventID, code("METALLICA26")))
	wantRefused(t, "the fan club with VIP's code", insertWindow(t, tx, fanClub, f.eventID, code("METALLICA26")), "23P01", "release_windows_presale_code_one_release")
	mustInsert("the fan club with a code of its own", insertWindow(t, tx, fanClub, f.eventID, code("FANCLUB26")))
	mustInsert("public windows of both", errors.Join(insertWindow(t, tx, vip, f.eventID, nil), insertWindow(t, tx, fanClub, f.eventID, nil)))
	mustInsert("another event's release with VIP's code", insertWindow(t, tx, other.releaseID, other.eventID, code("METALLICA26")))
	wantRefused(t, "a window naming another event than its release's", insertWindow(t, tx, vip, other.eventID, code("ELSEWHERE")), "23503", "release_windows_release_event_fkey")

	// The same check on an update: moving a code onto a second release.
	sp, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = sp.Exec(ctx, `UPDATE release_windows SET presale_code = 'METALLICA26' WHERE release_id = $1 AND presale_code = 'FANCLUB26'`, fanClub)
	_ = sp.Rollback(ctx)
	wantRefused(t, "an update giving the fan club VIP's code", err, "23P01", "release_windows_presale_code_one_release")

	// The column matches the release in every window (the seed's too).
	var mismatched int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM release_windows w JOIN releases r USING (release_id) WHERE w.event_id <> r.event_id`).Scan(&mismatched); err != nil || mismatched != 0 {
		t.Errorf("windows whose event_id isn't their release's: %d, %v", mismatched, err)
	}
}

// Presale codes are stored in one strict form (decided 2026-12-11, option
// (a)): upper-case ASCII letters, digits and dashes, 1 to 100 characters
// (release_windows_presale_code_format, 23514). Whitespace of any kind
// (a tab, a leading space, a non-breaking space), lower case and a blank
// code are refused; a public window (NULL) is not a code.
func TestPresaleCodeFormat(t *testing.T) {
	tx := testTx(t)
	f := createHoldFixture(t, tx, 1)
	release := newRelease(t, tx, f.eventID, "Presale")
	long := make([]byte, 101)
	for i := range long {
		long[i] = 'A'
	}
	for _, c := range []string{"VIP\t", " VIP", "vip", "", "VIP ", " VIP", "VIP 26", "VIP_26", "VİP", string(long)} {
		wantRefused(t, "code "+strconv.Quote(c), insertWindow(t, tx, release, f.eventID, &c), "23514", "release_windows_presale_code_format")
	}
	for _, c := range []string{"VIP", "METALLICA-26", "A", string(long[:100])} {
		if err := insertWindow(t, tx, release, f.eventID, &c); err != nil {
			t.Errorf("code %q: %v; want it allowed", c, err)
		}
	}
	if err := insertWindow(t, tx, release, f.eventID, nil); err != nil {
		t.Errorf("a public window: %v; want it allowed", err)
	}
}
