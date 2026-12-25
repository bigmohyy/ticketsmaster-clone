package organizer

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// matchWorld is an eventWorld with a draft event starting in a week (3
// hours long), three teams of its subcategory and one of another.
type matchWorld struct {
	*eventWorld
	event               Event
	teamA, teamB, teamC int64
	otherSubcat, teamX  int64
	otherOrg            int64
	start               time.Time // the event's start
}

func newMatchWorld(t *testing.T, conn Conn) *matchWorld {
	t.Helper()
	return setUpMatchWorld(t, conn, newEventWorld(t, conn))
}

func setUpMatchWorld(t *testing.T, conn Conn, ew *eventWorld) *matchWorld {
	t.Helper()
	w := &matchWorld{eventWorld: ew}
	e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Match day "+tag()))
	if err != nil {
		t.Fatal(err)
	}
	w.event, w.start = e, e.StartsAt
	team := func(name string, subcat int64) int64 {
		return insertID(t, conn, `INSERT INTO teams (team_name, subcategory_id, venue_id) VALUES ($1, $2, $3) RETURNING team_id`,
			name+" "+tag(), subcat, w.venueID)
	}
	w.teamA, w.teamB, w.teamC = team("Team A", w.subcategoryID), team("Team B", w.subcategoryID), team("Team C", w.subcategoryID)
	cat := insertID(t, conn, `INSERT INTO categories (category_name) VALUES ($1) RETURNING category_id`, "Cat "+tag())
	w.otherSubcat = insertID(t, conn, `INSERT INTO subcategories (category_id, subcategory_name) VALUES ($1, $2) RETURNING subcategory_id`, cat, "Sub "+tag())
	w.teamX = team("Team X", w.otherSubcat)
	w.otherOrg = org(t, conn)
	return w
}

// match is a valid new match of teams a and b, from the event's start
// plus from to plus to (minutes).
func (w *matchWorld) match(a, b int64, from, to int) MatchInput {
	return MatchInput{Team1ID: a, Team2ID: b,
		StartsAt: w.start.Add(time.Duration(from) * time.Minute), EndsAt: w.start.Add(time.Duration(to) * time.Minute)}
}

func matchIDs(ms []EventMatch) []int64 {
	out := make([]int64, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}

func TestAddMatch(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)

	later, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 90, 150))
	if err != nil {
		t.Fatal(err)
	}
	if later.ID == 0 || later.Team1.ID != w.teamA || later.Team2.ID != w.teamB || later.Team1.Name == "" ||
		!later.StartsAt.Equal(w.start.Add(90*time.Minute)) || !later.EndsAt.Equal(w.start.Add(150*time.Minute)) {
		t.Errorf("added match = %+v", later)
	}
	var createdBy, updatedBy int64
	if err := tx.QueryRow(ctx, `SELECT created_by, updated_by FROM event_matches WHERE match_id = $1`, later.ID).
		Scan(&createdBy, &updatedBy); err != nil || createdBy != w.userID || updatedBy != w.userID {
		t.Errorf("created_by, updated_by = %d, %d (%v), want %d", createdBy, updatedBy, err, w.userID)
	}
	// Times to microseconds; a second match starting earlier (G2: another
	// pair may overlap).
	earlier, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID,
		MatchInput{Team1ID: w.teamC, Team2ID: w.teamA, StartsAt: w.start.Add(1500 * time.Nanosecond), EndsAt: w.start.Add(90 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if !earlier.StartsAt.Equal(w.start.Add(time.Microsecond)) {
		t.Errorf("starts_at = %v, want truncated to microseconds", earlier.StartsAt)
	}
	// A match may end exactly at the event's end (3 hours in).
	last, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamB, w.teamC, 150, 180))
	if err != nil || !last.EndsAt.Equal(w.event.EndsAt) {
		t.Fatalf("ending at the event's end: %+v, %v", last, err)
	}
	// G7: the event carries its matches, by start.
	e, err := w.events.Get(ctx, w.orgID, w.event.ID)
	if err != nil || !slices.Equal(matchIDs(e.Matches), []int64{earlier.ID, later.ID, last.ID}) {
		t.Errorf("event matches = %v (%v), want [%d %d %d]", matchIDs(e.Matches), err, earlier.ID, later.ID, last.ID)
	}
	// The list query filters by organization too (another one's event
	// IDs give nothing), like ListEventsArtists.
	if rows, err := NewRepository(tx).q.ListEventsMatches(ctx, db.ListEventsMatchesParams{OrgID: w.otherOrg, EventIds: []int64{w.event.ID}}); err != nil || len(rows) != 0 {
		t.Errorf("another organization's event's matches: %v, %v", rows, err)
	}
	// An event without matches: [] (sent as [], not null).
	solo, err := w.events.Create(ctx, w.orgID, w.userID, w.input("No matches"))
	if err != nil || solo.Matches == nil || len(solo.Matches) != 0 {
		t.Errorf("no matches: %v, %v", solo.Matches, err)
	}
}

func TestAddMatchRefusals(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)
	tests := []struct {
		name  string
		in    MatchInput
		code  string // an error code, or "" for a field problem
		field string
	}{
		{"same team twice", w.match(w.teamA, w.teamA, 0, 60), "", "team2_id"},
		{"ends before it starts", w.match(w.teamA, w.teamB, 60, 60), "", "ends_at"},
		{"before the event", w.match(w.teamA, w.teamB, -1, 60), "", "starts_at"},
		{"after the event", w.match(w.teamA, w.teamB, 120, 181), "", "ends_at"},
		{"a team of another subcategory", w.match(w.teamA, w.teamX, 0, 60), "", "team2_id"},
		{"an unknown team", w.match(1<<62, w.teamB, 0, 60), "team_not_found", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, tt.in)
			if tt.code != "" {
				if code(err) != tt.code {
					t.Errorf("err = %v, want %s", err, tt.code)
				}
				return
			}
			if fieldsOf(t, err)[tt.field] == "" {
				t.Errorf("err = %v, want a problem on %s", err, tt.field)
			}
		})
	}
	if _, err := w.events.AddMatch(ctx, w.otherOrg, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60)); code(err) != "event_not_found" {
		t.Errorf("another organization's event: err = %v, want event_not_found", err)
	}
	if n := countRows(t, tx, `SELECT count(*) FROM event_matches WHERE event_id = $1`, w.event.ID); n != 0 {
		t.Errorf("%d matches stored by refused adds", n)
	}
}

// G4: matches change in a draft, a published event before its start and a
// postponed one; not once a published event has started, nor when
// cancelled.
func TestMatchesByStatus(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)
	for _, status := range []string{"published", "postponed"} {
		setStatus(t, tx, w.event.ID, status)
		m, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60))
		if err != nil {
			t.Fatalf("%s: add: %v", status, err)
		}
		if _, err := w.events.UpdateMatch(ctx, w.orgID, w.userID, m.ID, MatchPatch{Team2ID: new(w.teamC)}); err != nil {
			t.Errorf("%s: edit: %v", status, err)
		}
		if err := w.events.DeleteMatch(ctx, w.orgID, m.ID); err != nil {
			t.Errorf("%s: delete: %v", status, err)
		}
	}

	m, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60))
	if err != nil {
		t.Fatal(err)
	}
	// A published event that has started: every change refused; a PATCH
	// changing nothing still answers the match (no change, as E2).
	execSQL(t, tx, `UPDATE events SET event_status = 'published', starts_at = now() - interval '1 hour', ends_at = now() + interval '2 hours' WHERE event_id = $1`, w.event.ID)
	execSQL(t, tx, `UPDATE event_matches SET starts_at = now() - interval '30 minutes', ends_at = now() + interval '30 minutes' WHERE match_id = $1`, m.ID)
	if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, MatchInput{Team1ID: w.teamB, Team2ID: w.teamC,
		StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(90 * time.Minute)}); code(err) != "event_already_started" {
		t.Errorf("started: add: err = %v, want event_already_started", err)
	}
	if _, err := w.events.UpdateMatch(ctx, w.orgID, w.userID, m.ID, MatchPatch{Team2ID: new(w.teamC)}); code(err) != "event_already_started" {
		t.Errorf("started: edit: err = %v, want event_already_started", err)
	}
	if got, err := w.events.UpdateMatch(ctx, w.orgID, w.userID, m.ID, MatchPatch{Team2ID: new(w.teamB)}); err != nil || got.ID != m.ID {
		t.Errorf("started: a PATCH changing nothing: %+v, %v", got, err)
	}
	if err := w.events.DeleteMatch(ctx, w.orgID, m.ID); code(err) != "event_already_started" {
		t.Errorf("started: delete: err = %v, want event_already_started", err)
	}
	// A draft whose start passed may change matches, but a new one must
	// start in the future (by Postgres's clock).
	setStatus(t, tx, w.event.ID, "draft")
	if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, MatchInput{Team1ID: w.teamB, Team2ID: w.teamC,
		StartsAt: time.Now().Add(-10 * time.Minute), EndsAt: time.Now().Add(time.Hour)}); fieldsOf(t, err)["starts_at"] != "must be in the future" {
		t.Errorf("draft, past start: err = %v, want starts_at must be in the future", err)
	}
	if err := w.events.DeleteMatch(ctx, w.orgID, m.ID); err != nil {
		t.Errorf("draft whose start passed: delete: %v", err)
	}

	// A postponed event whose start passed (it can be moved, E2) may
	// change matches too: add one ahead, edit it, delete it. A PATCH
	// sending only ends_at for a match whose start passed is asked for a
	// new starts_at (item 6).
	setStatus(t, tx, w.event.ID, "postponed")
	ahead, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, MatchInput{Team1ID: w.teamB, Team2ID: w.teamC,
		StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(90 * time.Minute)})
	if err != nil {
		t.Fatalf("postponed, start passed: add: %v", err)
	}
	if _, err := w.events.UpdateMatch(ctx, w.orgID, w.userID, ahead.ID, MatchPatch{Team2ID: new(w.teamA)}); err != nil {
		t.Errorf("postponed, start passed: edit: %v", err)
	}
	passed := insertID(t, tx, `INSERT INTO event_matches (event_id, team1_id, team2_id, starts_at, ends_at)
		VALUES ($1, $2, $3, now() - interval '50 minutes', now() - interval '40 minutes') RETURNING match_id`, w.event.ID, w.teamB, w.teamC)
	if _, err := w.events.UpdateMatch(ctx, w.orgID, w.userID, passed, MatchPatch{EndsAt: new(time.Now().Add(time.Hour))}); fieldsOf(t, err)["starts_at"] !=
		"the match's start has passed: send a new starts_at with ends_at" {
		t.Errorf("postponed, only ends_at for a passed match: err = %v", err)
	}
	if _, err := w.events.UpdateMatch(ctx, w.orgID, w.userID, passed, MatchPatch{StartsAt: new(time.Now().Add(-45 * time.Minute))}); fieldsOf(t, err)["starts_at"] != "must be in the future" {
		t.Errorf("postponed, a past starts_at sent: err = %v", err)
	}
	for _, id := range []int64{ahead.ID, passed} {
		if err := w.events.DeleteMatch(ctx, w.orgID, id); err != nil {
			t.Errorf("postponed, start passed: delete: %v", err)
		}
	}

	// Cancelled: everything refused, a no-change PATCH too.
	m2 := insertID(t, tx, `INSERT INTO event_matches (event_id, team1_id, team2_id, starts_at, ends_at)
		VALUES ($1, $2, $3, now() + interval '10 minutes', now() + interval '1 hour') RETURNING match_id`, w.event.ID, w.teamA, w.teamB)
	setStatus(t, tx, w.event.ID, "cancelled")
	if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, MatchInput{Team1ID: w.teamB, Team2ID: w.teamC,
		StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(90 * time.Minute)}); code(err) != "event_cancelled" {
		t.Errorf("cancelled: add: err = %v", err)
	}
	if _, err := w.events.UpdateMatch(ctx, w.orgID, w.userID, m2, MatchPatch{Team2ID: new(w.teamB)}); code(err) != "event_cancelled" {
		t.Errorf("cancelled: no-change edit: err = %v", err)
	}
	if err := w.events.DeleteMatch(ctx, w.orgID, m2); code(err) != "event_cancelled" {
		t.Errorf("cancelled: delete: err = %v", err)
	}
}

// G3: a team can't play two overlapping matches of one event; back to back
// is fine, and so are other pairs at the same time (G2).
func TestTeamBusy(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)
	first, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60))
	if err != nil {
		t.Fatal(err)
	}
	busy := func(err error, ids ...int64) {
		t.Helper()
		if code(err) != "team_busy" {
			t.Errorf("err = %v, want team_busy", err)
			return
		}
		e, _ := apperr.As(err)
		if got := anyInt64s(e.Details["match_ids"]); !slices.Equal(got, ids) {
			t.Errorf("match_ids = %v, want %v", got, ids)
		}
	}
	// The same match twice, the teams swapped, one team overlapping.
	_, err = w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60))
	busy(err, first.ID)
	_, err = w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamB, w.teamA, 30, 90))
	busy(err, first.ID)
	_, err = w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamC, w.teamB, 59, 120))
	busy(err, first.ID)
	// Back to back (half-open times).
	next, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamC, w.teamB, 60, 120))
	if err != nil {
		t.Fatalf("back to back: %v", err)
	}
	// Two clashes listed by ID.
	_, err = w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamB, w.teamC, 30, 90))
	busy(err, first.ID, next.ID)

	// PATCH: a match never clashes with itself; moving into another one is
	// refused.
	if _, err := w.events.UpdateMatch(ctx, w.orgID, w.userID, first.ID, MatchPatch{EndsAt: new(w.start.Add(50 * time.Minute))}); err != nil {
		t.Errorf("moving within its own slot: %v", err)
	}
	_, err = w.events.UpdateMatch(ctx, w.orgID, w.userID, first.ID, MatchPatch{EndsAt: new(w.start.Add(61 * time.Minute))})
	busy(err, next.ID)
	_, err = w.events.UpdateMatch(ctx, w.orgID, w.userID, next.ID, MatchPatch{Team1ID: new(w.teamA), StartsAt: new(w.start.Add(40 * time.Minute))})
	busy(err, first.ID)
}

func TestUpdateMatch(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)
	m, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60))
	if err != nil {
		t.Fatal(err)
	}
	editor, _ := user(t, tx, "manager")

	// No change (the same values sent back): the match, no write. The
	// row's xmin tells: a write in UpdateMatch's savepoint (its own
	// subtransaction ID) would replace it, while updated_at, now() in
	// this one test transaction, couldn't.
	before := matchXmin(t, tx, m.ID)
	got, err := w.events.UpdateMatch(ctx, w.orgID, editor, m.ID, MatchPatch{Team1ID: new(w.teamA), StartsAt: new(m.StartsAt)})
	if err != nil || got != m {
		t.Errorf("no change: %+v, %v; want %+v", got, err, m)
	}
	if after := matchXmin(t, tx, m.ID); after != before {
		t.Errorf("a no-change PATCH wrote the match (xmin %s → %s)", before, after)
	}

	// Swap the teams, move it: kept, updated_by the editor, written.
	got, err = w.events.UpdateMatch(ctx, w.orgID, editor, m.ID, MatchPatch{Team1ID: new(w.teamB), Team2ID: new(w.teamA),
		StartsAt: new(w.start.Add(30 * time.Minute)), EndsAt: new(w.start.Add(100 * time.Minute))})
	if err != nil || got.Team1.ID != w.teamB || got.Team2.ID != w.teamA || !got.StartsAt.Equal(w.start.Add(30*time.Minute)) ||
		!got.EndsAt.Equal(w.start.Add(100*time.Minute)) {
		t.Errorf("swap and move: %+v, %v", got, err)
	}
	var updatedBy int64
	if err := tx.QueryRow(ctx, `SELECT updated_by FROM event_matches WHERE match_id = $1`, m.ID).Scan(&updatedBy); err != nil || updatedBy != editor {
		t.Errorf("updated_by = %d (%v), want %d", updatedBy, err, editor)
	}
	if matchXmin(t, tx, m.ID) == before {
		t.Errorf("a change kept the row's xmin: the no-write check above proves nothing")
	}

	// Refusals on the merged match, each on a field the PATCH sent (item
	// 6): the match is now team B v team A, 30 to 100 minutes in.
	for name, tt := range map[string]struct {
		p     MatchPatch
		field string
		msg   string // "" = any problem on field
	}{
		"team1 becomes team2":     {MatchPatch{Team1ID: new(w.teamA)}, "team1_id", "must differ from team2_id"},
		"team2 becomes team1":     {MatchPatch{Team2ID: new(w.teamB)}, "team2_id", "must differ from team1_id"},
		"both teams the same":     {MatchPatch{Team1ID: new(w.teamC), Team2ID: new(w.teamC)}, "team2_id", ""},
		"ends before it starts":   {MatchPatch{EndsAt: new(w.start.Add(30 * time.Minute))}, "ends_at", "must be after starts_at"},
		"starts after its end":    {MatchPatch{StartsAt: new(w.start.Add(100 * time.Minute))}, "starts_at", "must be before the match's end (" + w.start.Add(100*time.Minute).UTC().Format(time.RFC3339) + ")"},
		"both times out of order": {MatchPatch{StartsAt: new(w.start.Add(50 * time.Minute)), EndsAt: new(w.start.Add(40 * time.Minute))}, "ends_at", ""},
		"outside the event":       {MatchPatch{EndsAt: new(w.start.Add(181 * time.Minute))}, "ends_at", ""},
		"another subcategory":     {MatchPatch{Team2ID: new(w.teamX)}, "team2_id", ""},
	} {
		got := fieldsOf(t, func() error { _, err := w.events.UpdateMatch(ctx, w.orgID, editor, m.ID, tt.p); return err }())
		if got[tt.field] == "" || (tt.msg != "" && got[tt.field] != tt.msg) || len(got) != 1 {
			t.Errorf("%s: problems %v, want only %s: %q", name, got, tt.field, tt.msg)
		}
	}
	if _, err := w.events.UpdateMatch(ctx, w.orgID, editor, m.ID, MatchPatch{Team2ID: new(int64(1 << 62))}); code(err) != "team_not_found" {
		t.Errorf("unknown team: err = %v", err)
	}
	// Only a changed team is checked: a team of the old subcategory kept
	// as it is would pass anyway, so put one of another subcategory in
	// place directly and change only the times.
	execSQL(t, tx, `UPDATE event_matches SET team2_id = $2 WHERE match_id = $1`, m.ID, w.teamX)
	if _, err := w.events.UpdateMatch(ctx, w.orgID, editor, m.ID, MatchPatch{StartsAt: new(w.start.Add(20 * time.Minute))}); err != nil {
		t.Errorf("unchanged teams are not re-checked: %v", err)
	}
	execSQL(t, tx, `UPDATE event_matches SET team2_id = $2 WHERE match_id = $1`, m.ID, w.teamA)

	if _, err := w.events.UpdateMatch(ctx, w.otherOrg, editor, m.ID, MatchPatch{Team2ID: new(w.teamC)}); code(err) != "match_not_found" {
		t.Errorf("another organization's match: err = %v", err)
	}
	if err := w.events.DeleteMatch(ctx, w.otherOrg, m.ID); code(err) != "match_not_found" {
		t.Errorf("another organization's delete: err = %v", err)
	}
	if err := w.events.DeleteMatch(ctx, w.orgID, m.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.events.DeleteMatch(ctx, w.orgID, m.ID); code(err) != "match_not_found" {
		t.Errorf("deleted twice: err = %v", err)
	}
	if _, err := w.events.UpdateMatch(ctx, w.orgID, editor, m.ID, MatchPatch{Team2ID: new(w.teamC)}); code(err) != "match_not_found" {
		t.Errorf("deleted match's PATCH: err = %v", err)
	}
}

// matchXmin is the ID of the (sub)transaction that wrote the match's row.
func matchXmin(t *testing.T, conn Conn, matchID int64) string {
	t.Helper()
	var xmin string
	if err := conn.QueryRow(ctx, `SELECT xmin::text FROM event_matches WHERE match_id = $1`, matchID).Scan(&xmin); err != nil {
		t.Fatal(err)
	}
	return xmin
}

// G8: a safety limit of 500 matches per event.
func TestTooManyMatches(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)
	execSQL(t, tx, `INSERT INTO event_matches (event_id, team1_id, team2_id, starts_at, ends_at)
		SELECT $1, $2, $3, $4, $5 FROM generate_series(1, $6::int)`,
		w.event.ID, w.teamA, w.teamB, w.start, w.start.Add(time.Minute), maxEventMatches-1)
	if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamC, w.teamX, 0, 60)); fieldsOf(t, err)["team2_id"] == "" {
		t.Errorf("checks before the limit still run: err = %v", err)
	}
	other := insertID(t, tx, `INSERT INTO teams (team_name, subcategory_id, venue_id) VALUES ($1, $2, $3) RETURNING team_id`, "Team D "+tag(), w.subcategoryID, w.venueID)
	if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamC, other, 0, 60)); err != nil {
		t.Fatalf("the 500th: %v", err)
	}
	if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamC, other, 60, 120)); code(err) != "too_many_matches" {
		t.Errorf("the 501st: err = %v, want too_many_matches", err)
	}
}

// G1: a draft with matches keeps its subcategory until they are removed.
func TestSubcategoryChangeWithMatches(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)
	m, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, EventPatch{SubcategoryID: new(w.otherSubcat)}); code(err) != "event_has_matches" {
		t.Errorf("err = %v, want event_has_matches", err)
	}
	// The same subcategory sent back is no change.
	if _, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, EventPatch{SubcategoryID: new(w.subcategoryID)}); err != nil {
		t.Errorf("same subcategory: %v", err)
	}
	if err := w.events.DeleteMatch(ctx, w.orgID, m.ID); err != nil {
		t.Fatal(err)
	}
	if e, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, EventPatch{SubcategoryID: new(w.otherSubcat)}); err != nil || e.Subcategory.ID != w.otherSubcat {
		t.Errorf("after removing the match: %v, %v", e.Subcategory, err)
	}
}

// An event PATCH with shift_matches (item 1): a postponed event whose date
// passed, with two matches, moved a week later; without the flag the
// matches would fall outside → 409 and nothing moves; with it both move by
// the same week, their IDs kept, updated_by the editor. The flag without a
// new start shifts nothing, and a refusal after the shift rolls it back.
func TestShiftMatches(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)
	var start, end time.Time
	if err := tx.QueryRow(ctx, `UPDATE events SET event_status = 'postponed', starts_at = now() - interval '2 hours', ends_at = now() - interval '1 hour'
		WHERE event_id = $1 RETURNING starts_at, ends_at`, w.event.ID).Scan(&start, &end); err != nil {
		t.Fatal(err)
	}
	first := insertID(t, tx, `INSERT INTO event_matches (event_id, team1_id, team2_id, starts_at, ends_at)
		VALUES ($1, $2, $3, $4::timestamptz, $4::timestamptz + interval '30 minutes') RETURNING match_id`, w.event.ID, w.teamA, w.teamB, start)
	second := insertID(t, tx, `INSERT INTO event_matches (event_id, team1_id, team2_id, starts_at, ends_at)
		VALUES ($1, $2, $3, $4::timestamptz + interval '30 minutes', $5) RETURNING match_id`, w.event.ID, w.teamA, w.teamC, start, end)
	week := 7 * 24 * time.Hour
	moveAWeek := EventPatch{StartsAt: new(start.Add(week)), EndsAt: new(end.Add(week))}
	times := func() []time.Time {
		t.Helper()
		var a1, a2, b1, b2 time.Time
		if err := tx.QueryRow(ctx, `SELECT a.starts_at, a.ends_at, b.starts_at, b.ends_at FROM event_matches a, event_matches b
			WHERE a.match_id = $1 AND b.match_id = $2`, first, second).Scan(&a1, &a2, &b1, &b2); err != nil {
			t.Fatal(err)
		}
		return []time.Time{a1.UTC(), a2.UTC(), b1.UTC(), b2.UTC()}
	}
	original := times()

	_, err0 := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, moveAWeek)
	if e, ok := apperr.As(err0); !ok || e.Code != "matches_outside_event" || !strings.Contains(e.Message, "send shift_matches") ||
		!slices.Equal(anyInt64s(e.Details["match_ids"]), []int64{first, second}) || e.Details["count"] != 2 {
		t.Errorf("without the flag: err = %v (details %v), want matches_outside_event naming both", err0, detailsOf(err0))
	}
	// Moved a week and cut to 40 minutes: the shifted second match falls
	// outside → 409, and the shift is rolled back with the rest.
	cut := EventPatch{StartsAt: new(start.Add(week)), EndsAt: new(start.Add(week + 40*time.Minute)), ShiftMatches: true}
	_, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, cut)
	if e, ok := apperr.As(err); !ok || e.Code != "matches_outside_event" ||
		e.Message != "The shifted matches fall outside the new times: move ends_at or edit the matches." ||
		!slices.Equal(anyInt64s(e.Details["match_ids"]), []int64{second}) || e.Details["count"] != 1 {
		t.Errorf("shifted but cut: err = %v (details %v), want matches_outside_event naming the second match", err, detailsOf(err))
	}
	if got := times(); !slices.EqualFunc(got, original, time.Time.Equal) {
		t.Errorf("after the refusals: match times %v, want %v (unmoved)", got, original)
	}

	editor, _ := user(t, tx, "manager")
	moveAWeek.ShiftMatches = true
	e, err := w.events.Update(ctx, w.orgID, editor, w.event.ID, moveAWeek)
	if err != nil {
		t.Fatalf("with the flag: %v", err)
	}
	if !slices.Equal(matchIDs(e.Matches), []int64{first, second}) {
		t.Errorf("matches = %v, want [%d %d] (IDs kept)", matchIDs(e.Matches), first, second)
	}
	got := times()
	for i := range got {
		if !got[i].Equal(original[i].Add(week)) {
			t.Errorf("match time %d = %v, want %v (a week later)", i, got[i], original[i].Add(week))
		}
	}
	if !e.Matches[0].StartsAt.Equal(got[0]) || !e.Matches[1].EndsAt.Equal(got[3]) {
		t.Errorf("the answer's matches %+v, want the shifted times", e.Matches)
	}
	if n := countRows(t, tx, `SELECT count(*) FROM event_matches WHERE event_id = $1 AND updated_by = $2`, w.event.ID, editor); n != 2 {
		t.Errorf("%d matches updated by the editor, want 2", n)
	}
	// The flag with only ends_at (the event now ahead): nothing to shift
	// by, so the 409 (the first match would end after the new end).
	if _, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID,
		EventPatch{EndsAt: new(got[0].Add(20 * time.Minute)), ShiftMatches: true}); code(err) != "matches_outside_event" {
		t.Errorf("the flag without a new start: err = %v, want matches_outside_event", err)
	}
}

// More shifts (second round of build step 6's fixes, item 3): a move of
// starts_at alone past a match → 409 and nothing moved, the same with the
// flag → every match moved; the shift touches only this event's matches;
// a negative shift moves them earlier; a published event that started
// refuses a shift as the match endpoints do (event_already_started, by
// Postgres's clock), where the move alone is E2's 400.
func TestShiftMatchesMoves(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)
	m1, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60))
	if err != nil {
		t.Fatal(err)
	}
	m2, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamC, 60, 120))
	if err != nil {
		t.Fatal(err)
	}
	other, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Other match day "+tag()))
	if err != nil {
		t.Fatal(err)
	}
	otherMatch, err := w.events.AddMatch(ctx, w.orgID, w.userID, other.ID, MatchInput{Team1ID: w.teamA, Team2ID: w.teamB,
		StartsAt: other.StartsAt, EndsAt: other.StartsAt.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	matchesOf := func(eventID int64) []EventMatch {
		t.Helper()
		e, err := w.events.Get(ctx, w.orgID, eventID)
		if err != nil {
			t.Fatal(err)
		}
		return e.Matches
	}
	startsOf := func(ms []EventMatch) []time.Time {
		out := make([]time.Time, len(ms))
		for i, m := range ms {
			out[i] = m.StartsAt
		}
		return out
	}
	before := matchesOf(w.event.ID)

	// starts_at alone, 30 minutes later: the first match would start
	// before the event → 409 naming it, nothing moved.
	later := EventPatch{StartsAt: new(w.start.Add(30 * time.Minute))}
	_, err = w.events.Update(ctx, w.orgID, w.userID, w.event.ID, later)
	if code(err) != "matches_outside_event" || !slices.Equal(anyInt64s(detailsOf(err)["match_ids"]), []int64{m1.ID}) {
		t.Errorf("starts_at alone: err = %v (details %v), want matches_outside_event naming the first", err, detailsOf(err))
	}
	if got := matchesOf(w.event.ID); !slices.EqualFunc(startsOf(got), startsOf(before), time.Time.Equal) {
		t.Errorf("after the refusal: %v, want unmoved", startsOf(got))
	}
	// The same with the flag: both moved 30 minutes, the event now 2.5
	// hours long, both still inside.
	later.ShiftMatches = true
	e, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, later)
	if err != nil {
		t.Fatalf("starts_at alone, shifted: %v", err)
	}
	for i, m := range e.Matches {
		if !m.StartsAt.Equal(before[i].StartsAt.Add(30*time.Minute)) || !m.EndsAt.Equal(before[i].EndsAt.Add(30*time.Minute)) {
			t.Errorf("match %d = %v-%v, want 30 minutes later", m.ID, m.StartsAt, m.EndsAt)
		}
	}
	// Another event's match is untouched.
	if got := matchesOf(other.ID); len(got) != 1 || got[0] != otherMatch {
		t.Errorf("the other event's matches = %+v, want %+v", got, otherMatch)
	}
	// A negative shift: a day earlier, both times.
	earlier := EventPatch{StartsAt: new(e.StartsAt.Add(-24 * time.Hour)), EndsAt: new(e.EndsAt.Add(-24 * time.Hour)), ShiftMatches: true}
	moved, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, earlier)
	if err != nil {
		t.Fatalf("a day earlier: %v", err)
	}
	for i, m := range moved.Matches {
		if !m.StartsAt.Equal(e.Matches[i].StartsAt.Add(-24 * time.Hour)) {
			t.Errorf("match %d starts %v, want a day before %v", m.ID, m.StartsAt, e.Matches[i].StartsAt)
		}
	}
	if !slices.Equal(matchIDs(moved.Matches), []int64{m1.ID, m2.ID}) {
		t.Errorf("matches %v, want [%d %d]", matchIDs(moved.Matches), m1.ID, m2.ID)
	}

	// A published event that started: with the flag 409
	// event_already_started (the match rule, Postgres's clock), nothing
	// moved; without it E2's 400.
	var start time.Time
	if err := tx.QueryRow(ctx, `UPDATE events SET event_status = 'published', starts_at = now() - interval '1 hour', ends_at = now() + interval '2 hours'
		WHERE event_id = $1 RETURNING starts_at`, w.event.ID).Scan(&start); err != nil {
		t.Fatal(err)
	}
	execSQL(t, tx, `UPDATE event_matches SET starts_at = $2, ends_at = $2::timestamptz + interval '30 minutes' WHERE event_id = $1`, w.event.ID, start)
	beforeStarted := startsOf(matchesOf(w.event.ID))
	move := EventPatch{StartsAt: new(time.Now().Add(24 * time.Hour)), EndsAt: new(time.Now().Add(27 * time.Hour)), ShiftMatches: true}
	if _, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, move); code(err) != "event_already_started" {
		t.Errorf("started, shifted: err = %v, want event_already_started", err)
	}
	// Postgres's clock decides, not the service's: one running two days
	// behind (the event not started by it) still refuses the shift.
	lagging := NewEvents(NewRepository(tx), nil, func() time.Time { return time.Now().Add(-48 * time.Hour) })
	if _, err := lagging.Update(ctx, w.orgID, w.userID, w.event.ID, move); code(err) != "event_already_started" {
		t.Errorf("started, shifted, the service's clock behind: err = %v, want event_already_started", err)
	}
	if got := startsOf(matchesOf(w.event.ID)); !slices.EqualFunc(got, beforeStarted, time.Time.Equal) {
		t.Errorf("started: matches moved to %v", got)
	}
	move.ShiftMatches = false
	if _, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, move); fieldsOf(t, err)["starts_at"] != "can't change: the event has already started" {
		t.Errorf("started, not shifted: err = %v, want E2's 400", err)
	}
}

func TestListTeams(t *testing.T) {
	tx := testTx(t)
	w := newMatchWorld(t, tx)
	lookups := NewLookups(NewRepository(tx))
	page, err := lookups.Teams(ctx, TeamQuery{NameQuery: NameQuery{Limit: 10}, SubcategoryID: w.subcategoryID})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, team := range page.Teams {
		ids = append(ids, team.ID)
		if team.SubcategoryID != w.subcategoryID {
			t.Errorf("team %+v of another subcategory", team)
		}
	}
	if !slices.Equal(ids, []int64{w.teamA, w.teamB, w.teamC}) || page.NextCursor != "" {
		t.Errorf("teams = %v (next %q), want A, B, C by name", ids, page.NextCursor)
	}
	// Paged: two, then one.
	first, err := lookups.Teams(ctx, TeamQuery{NameQuery: NameQuery{Limit: 2}, SubcategoryID: w.subcategoryID})
	if err != nil || len(first.Teams) != 2 || first.NextCursor == "" {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	c, err := decodeNameCursor(first.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	second, err := lookups.Teams(ctx, TeamQuery{NameQuery: NameQuery{Limit: 2, Cursor: c}, SubcategoryID: w.subcategoryID})
	if err != nil || len(second.Teams) != 1 || second.Teams[0].ID != w.teamC || second.NextCursor != "" {
		t.Errorf("second page: %+v, %v", second, err)
	}
	// q: a part of the name, any subcategory.
	name := teamName(t, tx, w.teamX)
	byName, err := lookups.Teams(ctx, TeamQuery{NameQuery: NameQuery{Q: name[len(name)-8:], Limit: 10}})
	if err != nil || len(byName.Teams) != 1 || byName.Teams[0].ID != w.teamX {
		t.Errorf("q = %q: %+v, %v", name[len(name)-8:], byName, err)
	}
}

func teamName(t *testing.T, conn Conn, teamID int64) string {
	t.Helper()
	var name string
	if err := conn.QueryRow(ctx, `SELECT team_name FROM teams WHERE team_id = $1`, teamID).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestCreateTeam(t *testing.T) {
	tx := testTx(t)
	w := newLayoutWorld(t, tx)
	repo := NewRepository(tx)
	name := "Giants " + tag()
	id, err := CreateTeam(ctx, repo, "  "+name+"  ", w.subcategoryID, w.venueID)
	if err != nil {
		t.Fatal(err)
	}
	if got := teamName(t, tx, id); got != name {
		t.Errorf("stored name %q, want %q (trimmed)", got, name)
	}
	for label, tt := range map[string]struct {
		name          string
		subcat, venue int64
		want          string
	}{
		"blank name":          {"  ", w.subcategoryID, w.venueID, "the team's name must be 1 to 200 characters"},
		"control character":   {"Gi\x00ants", w.subcategoryID, w.venueID, "the team's name must be valid UTF-8 without control characters"},
		"too long":            {strings.Repeat("a", maxTeamNameLen+1), w.subcategoryID, w.venueID, "the team's name must be 1 to 200 characters"},
		"no subcategory ID":   {"New " + tag(), 0, w.venueID, "the subcategory and venue IDs must be positive"},
		"unknown subcategory": {"New " + tag(), 1 << 62, w.venueID, fmt.Sprintf("no subcategory %d or no venue %d", int64(1<<62), w.venueID)},
		"unknown venue":       {"New " + tag(), w.subcategoryID, 1 << 62, fmt.Sprintf("no subcategory %d or no venue %d", w.subcategoryID, int64(1<<62))},
		"the same name":       {name, w.subcategoryID, w.venueID, fmt.Sprintf("subcategory %d already has a team named %q", w.subcategoryID, name)},
		// Unique ignoring case and outer spaces (teams_subcategory_name_ci_key).
		"another case": {" " + strings.ToUpper(name) + " ", w.subcategoryID, w.venueID,
			fmt.Sprintf("subcategory %d already has a team named %q", w.subcategoryID, strings.ToUpper(name))},
	} {
		// Each in a savepoint, rolled back at once: a refused insert must
		// not end tx.
		err := inSavepoint(t, tx, func(sp pgx.Tx) error {
			_, err := CreateTeam(ctx, NewRepository(sp), tt.name, tt.subcat, tt.venue)
			return err
		})
		if err == nil || err.Error() != tt.want {
			t.Errorf("%s: err = %v, want %q", label, err, tt.want)
		}
	}
	// The same name in another subcategory is a different team.
	other := insertID(t, tx, `INSERT INTO subcategories (category_id, subcategory_name) VALUES ($1, $2) RETURNING subcategory_id`, w.categoryID, "Other "+tag())
	if _, err := CreateTeam(ctx, repo, name, other, w.venueID); err != nil {
		t.Errorf("the same name in another subcategory: %v", err)
	}
}

// inSavepoint runs fn in a savepoint of tx and rolls it back, returning
// fn's error.
func inSavepoint(t *testing.T, tx pgx.Tx, fn func(pgx.Tx) error) error {
	t.Helper()
	sp, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sp.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}()
	return fn(sp)
}

// execSQL runs a statement.
func execSQL(t *testing.T, conn Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

// countRows runs a count query.
func countRows(t *testing.T, conn Conn, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
