package organizer

import (
	"slices"
	"strings"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// fieldProblem returns err's 400 problem on field, or "" (and fails the
// test when err isn't a 400).
func fieldProblem(t *testing.T, err error, field string) string {
	t.Helper()
	e, ok := apperr.As(err)
	if !ok || e.Kind != apperr.KindInvalid {
		t.Fatalf("err = %v, want a 400", err)
	}
	return e.Fields[field]
}

// The release side of the per-fan limit (6.2, 6.8 F1, L2): create and
// PATCH, absent, null, the range, the event's ticket_limit (4 here).
func TestReleasePerFanLimit(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Limits")

	r, err := w.releases.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: "VIP", PriceCents: 1000, PerFanLimit: new(2)}, auth.RoleManager)
	if err != nil || r.PerFanLimit == nil || *r.PerFanLimit != 2 {
		t.Fatalf("create with 2: %+v, %v", r.PerFanLimit, err)
	}
	none, err := w.releases.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: "Floor", PriceCents: 1000}, auth.RoleManager)
	if err != nil || none.PerFanLimit != nil {
		t.Fatalf("create without: %+v, %v", none.PerFanLimit, err)
	}
	for _, n := range []int{0, -1, 101} {
		_, err := w.releases.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: "Bad", PriceCents: 1000, PerFanLimit: new(n)}, auth.RoleManager)
		if p := fieldProblem(t, err, "per_fan_limit"); !strings.Contains(p, "1 to 100") {
			t.Errorf("create with %d: %q", n, p)
		}
	}
	_, err = w.releases.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: "Five", PriceCents: 1000, PerFanLimit: new(5)}, auth.RoleManager)
	if p := fieldProblem(t, err, "per_fan_limit"); p != "must be at most the event's ticket limit (4)" {
		t.Errorf("create above ticket_limit: %q", p)
	}

	// PATCH: absent unchanged, a value, above the event's → 400, null clears.
	if got, err := w.releases.Update(ctx, w.orgID, w.userID, r.ID, ReleasePatch{Name: strp("VIP 2")}, auth.RoleManager); err != nil || *got.PerFanLimit != 2 {
		t.Errorf("absent: %+v, %v", got.PerFanLimit, err)
	}
	if got, err := w.releases.Update(ctx, w.orgID, w.userID, r.ID, ReleasePatch{PerFanLimit: &PerFanLimitChange{To: new(4)}}, auth.RoleManager); err != nil || *got.PerFanLimit != 4 {
		t.Errorf("set 4: %+v, %v", got.PerFanLimit, err)
	}
	_, err = w.releases.Update(ctx, w.orgID, w.userID, r.ID, ReleasePatch{PerFanLimit: &PerFanLimitChange{To: new(5)}}, auth.RoleManager)
	if p := fieldProblem(t, err, "per_fan_limit"); p != "must be at most the event's ticket limit (4)" {
		t.Errorf("PATCH above ticket_limit: %q", p)
	}
	_, err = w.releases.Update(ctx, w.orgID, w.userID, r.ID, ReleasePatch{PerFanLimit: &PerFanLimitChange{To: new(0)}}, auth.RoleManager)
	if p := fieldProblem(t, err, "per_fan_limit"); !strings.Contains(p, "1 to 100") {
		t.Errorf("PATCH 0: %q", p)
	}
	w.eventCache.events = nil
	if got, err := w.releases.Update(ctx, w.orgID, w.userID, r.ID, ReleasePatch{PerFanLimit: &PerFanLimitChange{}}, auth.RoleManager); err != nil || got.PerFanLimit != nil {
		t.Errorf("null clears it: %+v, %v", got.PerFanLimit, err)
	}
	var stored *int
	if err := tx.QueryRow(ctx, `SELECT per_fan_limit FROM releases WHERE release_id = $1`, r.ID).Scan(&stored); err != nil || stored != nil {
		t.Errorf("stored %v (%v), want NULL", stored, err)
	}
	// Clearing it again is no change.
	if _, err := w.releases.Update(ctx, w.orgID, w.userID, r.ID, ReleasePatch{PerFanLimit: &PerFanLimitChange{}}, auth.RoleManager); err != nil {
		t.Errorf("clear again: %v", err)
	}
}

// F2: an event PATCH lowering ticket_limit below a release's per_fan_limit
// → 409 listing them; down to the highest limit is fine.
func TestTicketLimitBelowReleaseLimits(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Lowering")
	var ids []int64
	for i, n := range []int{3, 4} {
		r, err := w.releases.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: []string{"A", "B"}[i], PriceCents: 1000, PerFanLimit: new(n)}, auth.RoleManager)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
	}
	w.release(t, ev, "No limit")

	_, err := w.events.Update(ctx, w.orgID, w.userID, ev, EventPatch{TicketLimit: new(2)})
	if e, _ := apperr.As(err); e == nil || e.Code != "release_limits_above_ticket_limit" || !slices.Equal(anyInt64s(e.Details["release_ids"]), ids) {
		t.Fatalf("lower to 2: err = %v (%+v), want both releases", err, e)
	}
	_, err = w.events.Update(ctx, w.orgID, w.userID, ev, EventPatch{TicketLimit: new(3)})
	if e, _ := apperr.As(err); e == nil || !slices.Equal(anyInt64s(e.Details["release_ids"]), ids[1:]) {
		t.Fatalf("lower to 3: err = %v, want only B", err)
	}
	if got, err := w.events.Update(ctx, w.orgID, w.userID, ev, EventPatch{TicketLimit: new(4)}); err != nil || got.TicketLimit != 4 {
		t.Errorf("4 (the highest limit): %+v, %v", got.TicketLimit, err)
	}
	if got, err := w.events.Update(ctx, w.orgID, w.userID, ev, EventPatch{TicketLimit: new(10)}); err != nil || got.TicketLimit != 10 {
		t.Errorf("raising: %+v, %v", got.TicketLimit, err)
	}
}
