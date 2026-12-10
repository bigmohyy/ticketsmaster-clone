package db_test

import (
	"context"
	"errors"
	"testing"
)

// A presale code belongs to one release of its event (decided 2026-12-10;
// docs/api-design.md "Step 4 design" 4.6): the database refuses a second
// release of the event with the same code, compared as the holds compare
// it (case and surrounding spaces ignored), with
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
	newRelease := func(eventID int64, name string) int64 {
		t.Helper()
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO releases (event_id, release_name, price) VALUES ($1, $2, 10.00) RETURNING release_id`, eventID, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	vip, fanClub := newRelease(f.eventID, "VIP"), newRelease(f.eventID, "Fan club")
	// window inserts a window in a savepoint, so a refusal doesn't end the
	// test's transaction; code "" is a public window.
	window := func(releaseID, eventID int64, code string) error {
		t.Helper()
		sp, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var presale *string
		if code != "" {
			presale = &code
		}
		_, err = sp.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
			VALUES ($1, $2, now(), now() + interval '1 day', $3)`, releaseID, eventID, presale)
		if err != nil {
			_ = sp.Rollback(ctx)
			return err
		}
		if err := sp.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	mustInsert := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v; want it allowed", what, err)
		}
	}
	mustRefuse := func(what string, err error, wantCode, wantConstraint string) {
		t.Helper()
		if code, constraint := pgCode(err); code != wantCode || constraint != wantConstraint {
			t.Errorf("%s: %v (%s, %s); want refused with %s by %s", what, err, code, constraint, wantCode, wantConstraint)
		}
	}

	mustInsert("VIP's code", window(vip, f.eventID, "METALLICA26"))
	mustInsert("the same code in another window of VIP", window(vip, f.eventID, "METALLICA26"))
	for _, code := range []string{"METALLICA26", "metallica26", "  Metallica26 "} {
		mustRefuse("the fan club with VIP's code "+code, window(fanClub, f.eventID, code), "23P01", "release_windows_presale_code_one_release")
	}
	mustInsert("the fan club with a code of its own", window(fanClub, f.eventID, "FANCLUB26"))
	mustInsert("public windows of both", errors.Join(window(vip, f.eventID, ""), window(fanClub, f.eventID, "")))
	mustInsert("another event's release with VIP's code", window(other.releaseID, other.eventID, "METALLICA26"))
	mustRefuse("a window naming another event than its release's", window(vip, other.eventID, "ELSEWHERE"), "23503", "release_windows_release_event_fkey")

	// The same check on an update: moving a code onto a second release.
	sp, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = sp.Exec(ctx, `UPDATE release_windows SET presale_code = 'METALLICA26' WHERE release_id = $1 AND presale_code = 'FANCLUB26'`, fanClub)
	_ = sp.Rollback(ctx)
	mustRefuse("an update giving the fan club VIP's code", err, "23P01", "release_windows_presale_code_one_release")

	// The column matches the release in every window (the seed's too).
	var mismatched int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM release_windows w JOIN releases r USING (release_id) WHERE w.event_id <> r.event_id`).Scan(&mismatched); err != nil || mismatched != 0 {
		t.Errorf("windows whose event_id isn't their release's: %d, %v", mismatched, err)
	}
}
