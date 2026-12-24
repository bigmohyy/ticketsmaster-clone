package organizer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// spyEventCache records the events whose sale setup it was asked to
// forget.
type spyEventCache struct {
	mu     sync.Mutex
	events []int64
}

func (s *spyEventCache) ForgetEventSales(_ context.Context, eventID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, eventID)
	return nil
}

// eventWorld is a layoutWorld with two layouts of its own, an events
// service, and two artists.
type eventWorld struct {
	*layoutWorld
	events           *Events
	eventCache       *spyEventCache
	layoutA, layoutB int64
	artist1, artist2 int64
}

func newEventWorld(t *testing.T, conn Conn) *eventWorld {
	t.Helper()
	w := &eventWorld{layoutWorld: newLayoutWorld(t, conn), eventCache: &spyEventCache{}}
	for i, id := range []*int64{&w.layoutA, &w.layoutB} {
		l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout([]string{"A", "B"}[i]))
		if err != nil {
			t.Fatal(err)
		}
		*id = l.ID
	}
	w.artist1 = insertID(t, conn, `INSERT INTO artists (artist_name) VALUES ($1) RETURNING artist_id`, "Artist One "+tag())
	w.artist2 = insertID(t, conn, `INSERT INTO artists (artist_name) VALUES ($1) RETURNING artist_id`, "Artist Two "+tag())
	w.events = NewEvents(NewRepository(conn), w.eventCache, time.Now)
	return w
}

// input is a valid new event on layout A, starting in a week.
func (w *eventWorld) input(name string) EventInput {
	start := time.Now().Add(7 * 24 * time.Hour).Truncate(time.Second).UTC()
	return EventInput{Name: name, LayoutID: w.layoutA, SubcategoryID: w.subcategoryID,
		StartsAt: start, EndsAt: start.Add(3 * time.Hour), TicketLimit: 4, ArtistIDs: []int64{w.artist1}}
}

// setStatus sets an event's status directly (publishing comes in build
// step 5).
func setStatus(t *testing.T, conn Conn, eventID int64, status string) {
	t.Helper()
	if _, err := conn.Exec(ctx, `UPDATE events SET event_status = $2 WHERE event_id = $1`, eventID, status); err != nil {
		t.Fatal(err)
	}
}

func artistIDs(e Event) []int64 {
	var out []int64
	for _, a := range e.Artists {
		out = append(out, a.ID)
	}
	slices.Sort(out)
	return out
}

func TestCreateAndGetEvent(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	otherOrg := org(t, tx)

	in := w.input("  ignored by the service: the handler trims  ")
	in.Name = "Concert"
	in.HighDemand = true
	in.ArtistIDs = []int64{w.artist1, w.artist2}
	e, err := w.events.Create(ctx, w.orgID, w.userID, in)
	if err != nil {
		t.Fatal(err)
	}
	if e.Name != "Concert" || e.Status != "draft" || !e.StartsAt.Equal(in.StartsAt) || !e.EndsAt.Equal(in.EndsAt) ||
		e.TicketLimit != 4 || !e.HighDemand || e.Venue.ID != w.venueID || e.Layout.ID != w.layoutA ||
		e.Subcategory.ID != w.subcategoryID || e.Subcategory.Category.ID == 0 || e.HasTickets ||
		!slices.Equal(artistIDs(e), sorted([]int64{w.artist1, w.artist2})) {
		t.Errorf("created event = %+v", e)
	}
	var createdBy int64
	if err := tx.QueryRow(ctx, `SELECT created_by FROM events WHERE event_id = $1`, e.ID).Scan(&createdBy); err != nil || createdBy != w.userID {
		t.Errorf("created_by = %d (%v), want %d", createdBy, err, w.userID)
	}
	// No artists: [] (sent as [], not null).
	in2 := w.input("Solo")
	in2.ArtistIDs = nil
	if e2, err := w.events.Create(ctx, w.orgID, w.userID, in2); err != nil || e2.Artists == nil || len(e2.Artists) != 0 {
		t.Errorf("no artists: %+v, %v", e2.Artists, err)
	}

	// Another organization's event is not found; its layout neither (E1).
	if _, err := w.events.Get(ctx, otherOrg, e.ID); code(err) != "event_not_found" {
		t.Errorf("another organization's Get: err = %v", err)
	}
	if rows, err := NewRepository(tx).q.ListEventsArtists(ctx, db.ListEventsArtistsParams{OrgID: otherOrg, EventIds: []int64{e.ID}}); err != nil || len(rows) != 0 {
		t.Errorf("another organization's event's artists: %v, %v", rows, err)
	}
	if _, err := w.events.Create(ctx, otherOrg, w.userID, w.input("Theirs")); code(err) != "layout_not_found" {
		t.Errorf("another organization's layout: err = %v, want layout_not_found", err)
	}
	bad := w.input("X")
	bad.SubcategoryID = 1 << 62
	if _, err := w.events.Create(ctx, w.orgID, w.userID, bad); code(err) != "subcategory_not_found" {
		t.Errorf("unknown subcategory: err = %v", err)
	}
	bad = w.input("X")
	bad.ArtistIDs = []int64{w.artist1, 1 << 62}
	if _, err := w.events.Create(ctx, w.orgID, w.userID, bad); code(err) != "artist_not_found" {
		t.Errorf("unknown artist: err = %v", err)
	}
}

func TestEventFieldRefusals(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	now := time.Now()
	tests := []struct {
		name   string
		change func(in *EventInput)
		field  string
		want   string
	}{
		{"blank name", func(in *EventInput) { in.Name = "" }, "name", "required"},
		{"long name", func(in *EventInput) { in.Name = strings.Repeat("n", 201) }, "name", "at most 200"},
		{"NUL in the name", func(in *EventInput) { in.Name = "a\x00b" }, "name", "control characters"},
		{"limit 0", func(in *EventInput) { in.TicketLimit = 0 }, "ticket_limit", "1 to 100"},
		{"limit 101", func(in *EventInput) { in.TicketLimit = 101 }, "ticket_limit", "1 to 100"},
		{"21 artists", func(in *EventInput) {
			in.ArtistIDs = nil
			for i := int64(1); i <= 21; i++ {
				in.ArtistIDs = append(in.ArtistIDs, i)
			}
		}, "artist_ids", "at most 20"},
		{"an artist twice", func(in *EventInput) { in.ArtistIDs = []int64{w.artist1, w.artist1} }, "artist_ids", "repeat"},
		{"starts in the past", func(in *EventInput) { in.StartsAt = now.Add(-time.Minute) }, "starts_at", "future"},
		{"starts in 3 years", func(in *EventInput) {
			in.StartsAt = now.Add(3 * 365 * 24 * time.Hour)
			in.EndsAt = in.StartsAt.Add(time.Hour)
		}, "starts_at", "2 years"},
		{"ends when it starts", func(in *EventInput) { in.EndsAt = in.StartsAt }, "ends_at", "after starts_at"},
		{"lasts 31 days", func(in *EventInput) { in.EndsAt = in.StartsAt.Add(31 * 24 * time.Hour) }, "ends_at", "30 days"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := w.input("Event")
			tt.change(&in)
			_, err := w.events.Create(ctx, w.orgID, w.userID, in)
			if f := fieldsOf(t, err); !strings.Contains(f[tt.field], tt.want) {
				t.Errorf("fields = %v, want %s containing %q", f, tt.field, tt.want)
			}
		})
	}
}

// PATCH by status (6.6): a draft changes everything (its layout only
// without tickets); published and postponed events the allowed fields;
// cancelled nothing.
func TestUpdateEventByStatus(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Draft"))
	if err != nil {
		t.Fatal(err)
	}

	// A draft: every field, the cache not told (drafts aren't cached).
	start := e.StartsAt.Add(24 * time.Hour)
	otherSub := insertID(t, tx, `INSERT INTO subcategories (category_id, subcategory_name)
		SELECT category_id, $2 FROM subcategories WHERE subcategory_id = $1 RETURNING subcategory_id`, w.subcategoryID, "Other "+tag())
	got, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{
		Name: strp("Renamed"), LayoutID: new(w.layoutB), SubcategoryID: new(otherSub),
		StartsAt: new(start), EndsAt: new(start.Add(2 * time.Hour)), TicketLimit: new(6), HighDemand: new(true),
		ArtistIDs: new([]int64{w.artist2}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Renamed" || got.Layout.ID != w.layoutB || got.Subcategory.ID != otherSub || !got.StartsAt.Equal(start) ||
		got.TicketLimit != 6 || !got.HighDemand || !slices.Equal(artistIDs(got), []int64{w.artist2}) {
		t.Errorf("draft after the change: %+v", got)
	}
	if len(w.eventCache.events) != 0 {
		t.Errorf("a draft's change cleared the cache: %v", w.eventCache.events)
	}
	// Another organization's layout: not found. A draft with a ticket:
	// its layout can't change, but sending the current one is no change.
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{LayoutID: new(int64(1 << 62))}); code(err) != "layout_not_found" {
		t.Errorf("unknown layout: err = %v", err)
	}
	releaseID := insertID(t, tx, `INSERT INTO releases (event_id, release_name, price) VALUES ($1, 'Standard', 10) RETURNING release_id`, e.ID)
	ticket(t, tx, e.ID, releaseID, w.layoutB)
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{LayoutID: new(w.layoutA)}); code(err) != "event_has_tickets" {
		t.Errorf("a draft with a ticket, new layout: err = %v, want event_has_tickets", err)
	}
	if got, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{LayoutID: new(w.layoutB), Name: strp("Same layout")}); err != nil || got.Name != "Same layout" || !got.HasTickets {
		t.Errorf("the same layout sent back: %+v, %v", got, err)
	}

	for _, status := range []string{"published", "postponed"} {
		t.Run(status, func(t *testing.T) {
			ev, err := w.events.Create(ctx, w.orgID, w.userID, w.input(status))
			if err != nil {
				t.Fatal(err)
			}
			setStatus(t, tx, ev.ID, status)
			w.eventCache.events = nil
			s := ev.StartsAt.Add(time.Hour)
			got, err := w.events.Update(ctx, w.orgID, w.userID, ev.ID, EventPatch{Name: strp("New name"),
				StartsAt: new(s), EndsAt: new(s.Add(time.Hour)), TicketLimit: new(2), HighDemand: new(true),
				ArtistIDs: new([]int64{}), LayoutID: new(w.layoutA), SubcategoryID: new(w.subcategoryID)}) // the same layout and subcategory
			if err != nil || got.Name != "New name" || got.TicketLimit != 2 || !got.HighDemand || len(got.Artists) != 0 {
				t.Fatalf("allowed fields: %+v, %v", got, err)
			}
			if !slices.Equal(w.eventCache.events, []int64{ev.ID}) {
				t.Errorf("cache calls = %v, want [%d]", w.eventCache.events, ev.ID)
			}
			_, err = w.events.Update(ctx, w.orgID, w.userID, ev.ID, EventPatch{LayoutID: new(w.layoutB), SubcategoryID: new(otherSub)})
			if code(err) != "event_field_locked" || !slices.Equal(anyStrings(detailsOf(err)["fields"]), []string{"layout_id", "subcategory_id"}) {
				t.Errorf("locked fields: err = %v, details %v", err, detailsOf(err))
			}
		})
	}

	// Cancelled: every field refused.
	c, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Cancelled"))
	if err != nil {
		t.Fatal(err)
	}
	setStatus(t, tx, c.ID, "cancelled")
	for _, p := range []EventPatch{{Name: strp("X")}, {HighDemand: new(true)}, {ArtistIDs: new([]int64{})}} {
		if _, err := w.events.Update(ctx, w.orgID, w.userID, c.ID, p); code(err) != "event_cancelled" {
			t.Errorf("cancelled %+v: err = %v, want event_cancelled", p, err)
		}
	}
	// Another organization's event.
	if _, err := w.events.Update(ctx, org(t, tx), w.userID, c.ID, EventPatch{Name: strp("X")}); code(err) != "event_not_found" {
		t.Errorf("another organization's Update: err = %v", err)
	}
}

func anyStrings(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		var out []string
		for _, x := range s {
			out = append(out, x.(string))
		}
		return out
	}
	return nil
}

// Times on PATCH (E2, D9): checked only when they change; they must still
// contain the event's matches.
func TestUpdateEventTimes(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Match day"))
	if err != nil {
		t.Fatal(err)
	}
	team1 := insertID(t, tx, `INSERT INTO teams (team_name, subcategory_id, venue_id) VALUES ($1, $2, $3) RETURNING team_id`, "Team A "+tag(), w.subcategoryID, w.venueID)
	team2 := insertID(t, tx, `INSERT INTO teams (team_name, subcategory_id, venue_id) VALUES ($1, $2, $3) RETURNING team_id`, "Team B "+tag(), w.subcategoryID, w.venueID)
	if _, err := tx.Exec(ctx, `INSERT INTO event_matches (event_id, team1_id, team2_id, starts_at, ends_at) VALUES ($1, $2, $3, $4, $5)`,
		e.ID, team1, team2, e.StartsAt.Add(time.Hour), e.StartsAt.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Ending before the match ends: 409.
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(e.StartsAt.Add(90 * time.Minute))}); code(err) != "matches_outside_event" {
		t.Errorf("cutting the match: err = %v, want matches_outside_event", err)
	}
	// Still containing it: fine.
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(e.StartsAt.Add(150 * time.Minute))}); err != nil {
		t.Errorf("still containing the match: %v", err)
	}
	// Into the past: 400.
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{StartsAt: new(time.Now().Add(-time.Hour))}); fieldsOf(t, err)["starts_at"] == "" {
		t.Errorf("starting in the past accepted")
	}
	// A published event that has started changes its name, not its times.
	setStatus(t, tx, e.ID, "published")
	if _, err := tx.Exec(ctx, `UPDATE events SET starts_at = now() - interval '1 hour', ends_at = now() + interval '5 hours' WHERE event_id = $1`, e.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM event_matches WHERE event_id = $1`, e.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{Name: strp("Started")}); err != nil {
		t.Errorf("renaming a started event: %v", err)
	}
	// Only ends_at sent: the answer names ends_at and says why, not
	// "starts_at must be in the future".
	_, err = w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(time.Now().Add(6 * time.Hour))})
	if f := fieldsOf(t, err); !strings.Contains(f["ends_at"], "already started") || f["starts_at"] != "" {
		t.Errorf("changing a started event's end: fields = %v", f)
	}
	// Moved to valid future times, a started event is still refused (E2),
	// and so is an event that has ended.
	future := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	_, err = w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{StartsAt: new(future), EndsAt: new(future.Add(time.Hour))})
	if f := fieldsOf(t, err); !strings.Contains(f["starts_at"], "already started") || !strings.Contains(f["ends_at"], "already started") {
		t.Errorf("a started event moved to the future: fields = %v", f)
	}
	ended, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Ended"))
	if err != nil {
		t.Fatal(err)
	}
	setStatus(t, tx, ended.ID, "published")
	if _, err := tx.Exec(ctx, `UPDATE events SET starts_at = now() - interval '2 days', ends_at = now() - interval '1 day' WHERE event_id = $1`, ended.ID); err != nil {
		t.Fatal(err)
	}
	_, err = w.events.Update(ctx, w.orgID, w.userID, ended.ID, EventPatch{StartsAt: new(future)})
	if f := fieldsOf(t, err); !strings.Contains(f["starts_at"], "already started") {
		t.Errorf("an ended event moved to the future: fields = %v", f)
	}
	// The lock is the published status's only: a draft or a postponed
	// event whose date passed moves to new times that pass
	// checkEventTimes, and still not into the past.
	for _, status := range []string{"draft", "postponed"} {
		passed, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Passed "+status))
		if err != nil {
			t.Fatal(err)
		}
		setStatus(t, tx, passed.ID, status)
		if _, err := tx.Exec(ctx, `UPDATE events SET starts_at = now() - interval '2 days', ends_at = now() - interval '1 day' WHERE event_id = $1`, passed.ID); err != nil {
			t.Fatal(err)
		}
		_, err = w.events.Update(ctx, w.orgID, w.userID, passed.ID, EventPatch{StartsAt: new(time.Now().Add(-time.Hour)), EndsAt: new(future)})
		if f := fieldsOf(t, err); !strings.Contains(f["starts_at"], "future") {
			t.Errorf("a %s event moved into the past: fields = %v", status, f)
		}
		// Only ends_at sent: the answer asks for a new starts_at.
		_, err = w.events.Update(ctx, w.orgID, w.userID, passed.ID, EventPatch{EndsAt: new(future)})
		if f := fieldsOf(t, err); f["starts_at"] != "the event's start has passed: send a new starts_at with ends_at" || len(f) != 1 {
			t.Errorf("a %s event, only ends_at sent: fields = %v", status, f)
		}
		got, err := w.events.Update(ctx, w.orgID, w.userID, passed.ID, EventPatch{StartsAt: new(future), EndsAt: new(future.Add(time.Hour))})
		if err != nil {
			t.Errorf("a %s event whose date passed moved to the future: %v", status, err)
		} else if !got.StartsAt.Equal(future) {
			t.Errorf("a %s event: starts_at = %v, want %v", status, got.StartsAt, future)
		}
	}
	// Times are truncated to microseconds: the stored start sent back with
	// nanoseconds added is no change, so the started event accepts it.
	var stored time.Time
	if err := tx.QueryRow(ctx, `SELECT starts_at FROM events WHERE event_id = $1`, e.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{StartsAt: new(stored.Add(999 * time.Nanosecond)), Name: strp("Same start")}); err != nil {
		t.Errorf("the same start with nanoseconds: %v", err)
	}
}

// Create stores times truncated to microseconds and answers with what it
// stored.
func TestEventTimesTruncated(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	in := w.input("Nanos")
	in.StartsAt = in.StartsAt.Add(123456789 * time.Nanosecond)
	in.EndsAt = in.EndsAt.Add(987654321 * time.Nanosecond)
	e, err := w.events.Create(ctx, w.orgID, w.userID, in)
	if err != nil {
		t.Fatal(err)
	}
	if !e.StartsAt.Equal(in.StartsAt.Truncate(time.Microsecond)) || !e.EndsAt.Equal(in.EndsAt.Truncate(time.Microsecond)) {
		t.Errorf("times = %v, %v; want them truncated to microseconds", e.StartsAt, e.EndsAt)
	}
}

// E2's bound is exact: two years ahead is allowed, a microsecond more isn't.
func TestEventTwoYearBound(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	now := time.Now().Truncate(time.Microsecond)
	events := NewEvents(NewRepository(tx), nil, func() time.Time { return now })
	in := w.input("Far")
	in.StartsAt = now.Add(maxEventAhead)
	in.EndsAt = in.StartsAt.Add(time.Hour)
	if _, err := events.Create(ctx, w.orgID, w.userID, in); err != nil {
		t.Errorf("exactly two years ahead: %v", err)
	}
	in.StartsAt = in.StartsAt.Add(time.Microsecond)
	in.EndsAt = in.StartsAt.Add(time.Hour)
	if _, err := events.Create(ctx, w.orgID, w.userID, in); !strings.Contains(fieldsOf(t, err)["starts_at"], "2 years") {
		t.Errorf("a microsecond past two years: err = %v", err)
	}
}

// PATCH refusals (as TestEventFieldRefusals for create): each answered
// before anything is written.
func TestUpdateEventRefusals(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Patch me"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		patch EventPatch
		field string // a 400 naming it, else code
		want  string
		code  string
	}{
		{name: "blank name", patch: EventPatch{Name: strp("")}, field: "name", want: "required"},
		{name: "NUL in the name", patch: EventPatch{Name: strp("a\x00b")}, field: "name", want: "control characters"},
		{name: "long name", patch: EventPatch{Name: strp(strings.Repeat("n", 201))}, field: "name", want: "at most 200"},
		{name: "limit 0", patch: EventPatch{TicketLimit: new(0)}, field: "ticket_limit", want: "1 to 100"},
		{name: "limit 101", patch: EventPatch{TicketLimit: new(101)}, field: "ticket_limit", want: "1 to 100"},
		{name: "an artist twice", patch: EventPatch{ArtistIDs: new([]int64{w.artist1, w.artist1})}, field: "artist_ids", want: "repeat"},
		{name: "unknown artist", patch: EventPatch{ArtistIDs: new([]int64{w.artist1, 1 << 62})}, code: "artist_not_found"},
		{name: "unknown subcategory", patch: EventPatch{SubcategoryID: new(int64(1 << 62))}, code: "subcategory_not_found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, tt.patch)
			if tt.code != "" {
				if code(err) != tt.code {
					t.Errorf("err = %v, want %s", err, tt.code)
				}
				return
			}
			if f := fieldsOf(t, err); !strings.Contains(f[tt.field], tt.want) {
				t.Errorf("fields = %v, want %s containing %q", f, tt.field, tt.want)
			}
		})
	}
	got, err := w.events.Get(ctx, w.orgID, e.ID)
	if err != nil || got.Name != "Patch me" || got.TicketLimit != 4 || !slices.Equal(artistIDs(got), []int64{w.artist1}) || got.Subcategory.ID != w.subcategoryID {
		t.Errorf("after the refusals: %+v, %v; want it unchanged", got, err)
	}

	// A draft moved to a layout at another venue takes that venue (E1).
	otherVenue := insertID(t, tx, `INSERT INTO venues (venue_name, city_id) SELECT $2, city_id FROM venues WHERE venue_id = $1 RETURNING venue_id`, w.venueID, "Other Hall "+tag())
	other, err := w.layouts.Create(ctx, w.orgID, w.userID, otherVenue, smallLayout("Elsewhere"))
	if err != nil {
		t.Fatal(err)
	}
	moved, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{LayoutID: new(other.ID)})
	if err != nil || moved.Layout.ID != other.ID || moved.Venue.ID != otherVenue {
		t.Errorf("moved to another venue's layout: venue %d, layout %d (%v); want venue %d", moved.Venue.ID, moved.Layout.ID, err, otherVenue)
	}
	var stored int64
	if err := tx.QueryRow(ctx, `SELECT venue_id FROM events WHERE event_id = $1`, e.ID).Scan(&stored); err != nil || stored != otherVenue {
		t.Errorf("stored venue_id = %d (%v), want %d", stored, err, otherVenue)
	}
}

func TestDeleteEvent(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	create := func(name string) Event {
		t.Helper()
		e, err := w.events.Create(ctx, w.orgID, w.userID, w.input(name))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}

	// A draft with a release, a window and artists: all gone.
	d := create("Draft")
	releaseID := insertID(t, tx, `INSERT INTO releases (event_id, release_name, price) VALUES ($1, 'Standard', 10) RETURNING release_id`, d.ID)
	if _, err := tx.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at) VALUES ($1, $2, now(), now() + interval '1 day')`, releaseID, d.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.events.Delete(ctx, w.orgID, d.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM events WHERE event_id = $1) + (SELECT count(*) FROM releases WHERE event_id = $1)
		+ (SELECT count(*) FROM release_windows WHERE event_id = $1) + (SELECT count(*) FROM event_artists WHERE event_id = $1)`, d.ID).Scan(&left); err != nil || left != 0 {
		t.Errorf("rows left after the delete: %d (%v)", left, err)
	}

	// Not a draft; a ticket; another organization's.
	p := create("Published")
	setStatus(t, tx, p.ID, "published")
	if err := w.events.Delete(ctx, w.orgID, p.ID); code(err) != "event_not_draft" {
		t.Errorf("published: err = %v, want event_not_draft", err)
	}
	withTicket := create("Ticketed")
	rel := insertID(t, tx, `INSERT INTO releases (event_id, release_name, price) VALUES ($1, 'Standard', 10) RETURNING release_id`, withTicket.ID)
	ticket(t, tx, withTicket.ID, rel, w.layoutA)
	if err := w.events.Delete(ctx, w.orgID, withTicket.ID); code(err) != "event_has_tickets" {
		t.Errorf("a ticket: err = %v, want event_has_tickets", err)
	}
	if err := w.events.Delete(ctx, org(t, tx), p.ID); code(err) != "event_not_found" {
		t.Errorf("another organization's: err = %v", err)
	}

	// A draft that was on sale before: an old hold points to it → 409
	// event_has_history, and the repository maps the foreign key refusal
	// to the same answer, never a 500.
	h := create("Was on sale")
	fan, _ := user(t, tx, "fan")
	if _, err := tx.Exec(ctx, `INSERT INTO holds (user_id, event_id, hold_status, expires_at, ended_at)
		VALUES ($1, $2, 'released', now(), now())`, fan, h.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.events.Delete(ctx, w.orgID, h.ID); code(err) != "event_has_history" {
		t.Errorf("an old hold: err = %v, want event_has_history", err)
	}
	if err := NewRepository(tx).deleteEvent(ctx, h.ID); !errors.Is(err, errEventHasHistory) {
		t.Errorf("deleteEvent under a hold: err = %v, want errEventHasHistory", err)
	}
}

// The list (E6): when, status, q, the orders and paging.
func TestListEvents(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	ids := map[string]int64{}
	for i, name := range []string{"Soon", "Later", "Latest 50%"} {
		in := w.input(name)
		in.StartsAt = in.StartsAt.Add(time.Duration(i) * 24 * time.Hour)
		in.EndsAt = in.StartsAt.Add(time.Hour)
		e, err := w.events.Create(ctx, w.orgID, w.userID, in)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = e.ID
	}
	// Two past events (moved there directly), one cancelled.
	for i, name := range []string{"Last month", "Last week"} {
		e, err := w.events.Create(ctx, w.orgID, w.userID, w.input(name))
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = e.ID
		days := []int{30, 7}[i]
		if _, err := tx.Exec(ctx, `UPDATE events SET starts_at = now() - make_interval(days => $2), ends_at = now() - make_interval(days => $2) + interval '1 hour', event_status = 'cancelled' WHERE event_id = $1`, e.ID, days); err != nil {
			t.Fatal(err)
		}
	}
	org(t, tx) // another organization's events never show: it has none of ours

	names := func(q EventQuery) []string {
		t.Helper()
		var out []string
		var cursor *eventCursor
		for range 10 {
			q.Cursor = cursor
			page, err := w.events.List(ctx, w.orgID, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range page.Events {
				out = append(out, e.Name)
			}
			if page.NextCursor == "" {
				return out
			}
			if cursor, err = decodeEventCursor(page.NextCursor); err != nil {
				t.Fatal(err)
			}
		}
		t.Fatal("too many pages")
		return nil
	}
	for _, limit := range []int{1, 2, 10} {
		if got := names(EventQuery{When: "upcoming", Limit: limit}); !slices.Equal(got, []string{"Soon", "Later", "Latest 50%"}) {
			t.Errorf("upcoming, limit %d: %v", limit, got)
		}
		if got := names(EventQuery{When: "past", Latest: true, Limit: limit}); !slices.Equal(got, []string{"Last week", "Last month"}) {
			t.Errorf("past, limit %d: %v", limit, got)
		}
		if got := names(EventQuery{When: "all", Limit: limit}); !slices.Equal(got, []string{"Last month", "Last week", "Soon", "Later", "Latest 50%"}) {
			t.Errorf("all, limit %d: %v", limit, got)
		}
	}
	if got := names(EventQuery{When: "upcoming", Latest: true, Limit: 2}); !slices.Equal(got, []string{"Latest 50%", "Later", "Soon"}) {
		t.Errorf("upcoming, latest first: %v", got)
	}
	if got := names(EventQuery{When: "all", Statuses: []string{"cancelled"}, Limit: 5}); !slices.Equal(got, []string{"Last month", "Last week"}) {
		t.Errorf("cancelled: %v", got)
	}
	if got := names(EventQuery{When: "all", Q: "50%", Limit: 5}); !slices.Equal(got, []string{"Latest 50%"}) {
		t.Errorf("q 50%%: %v", got)
	}
	if got := names(EventQuery{When: "all", Q: "%", Limit: 5}); !slices.Equal(got, []string{"Latest 50%"}) {
		t.Errorf("q %% (escaped, not a wildcard): %v", got)
	}

	// A full last page has no next cursor; a cursor at the last event
	// gives an empty page, no cursor.
	page, err := w.events.List(ctx, w.orgID, EventQuery{When: "upcoming", Limit: 3})
	if err != nil || len(page.Events) != 3 || page.NextCursor != "" {
		t.Errorf("a full last page: %d events, cursor %q (%v)", len(page.Events), page.NextCursor, err)
	}
	if len(page.Events) == 3 {
		last := page.Events[2]
		page, err = w.events.List(ctx, w.orgID, EventQuery{When: "upcoming", Limit: 3, Cursor: &eventCursor{StartsAt: last.StartsAt, ID: last.ID}})
		if err != nil || len(page.Events) != 0 || page.NextCursor != "" {
			t.Errorf("after the last event: %d events, cursor %q (%v)", len(page.Events), page.NextCursor, err)
		}
	}

	// An event that has started but not ended is still upcoming.
	if _, err := tx.Exec(ctx, `UPDATE events SET starts_at = now() - interval '1 hour', ends_at = now() + interval '1 hour' WHERE event_id = $1`, ids["Soon"]); err != nil {
		t.Fatal(err)
	}
	if got := names(EventQuery{When: "upcoming", Limit: 5}); !slices.Equal(got, []string{"Soon", "Later", "Latest 50%"}) {
		t.Errorf("upcoming with a started event: %v", got)
	}
	if got := names(EventQuery{When: "past", Latest: true, Limit: 5}); slices.Contains(got, "Soon") {
		t.Errorf("past with a started event: %v", got)
	}
}

// Events starting at the same moment page by ID, in both orders.
func TestListEventsSameStart(t *testing.T) {
	tx := testTx(t)
	w := newEventWorld(t, tx)
	var ids []int64
	for _, name := range []string{"Twin 1", "Twin 2", "Twin 3"} {
		e, err := w.events.Create(ctx, w.orgID, w.userID, w.input(name)) // the same start
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, e.ID)
	}
	for _, latest := range []bool{false, true} {
		var got []int64
		var cursor *eventCursor
		for range 5 {
			page, err := w.events.List(ctx, w.orgID, EventQuery{When: "all", Latest: latest, Limit: 1, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range page.Events {
				got = append(got, e.ID)
			}
			if page.NextCursor == "" {
				break
			}
			if cursor, err = decodeEventCursor(page.NextCursor); err != nil {
				t.Fatal(err)
			}
		}
		want := slices.Clone(ids)
		if latest {
			slices.Reverse(want)
		}
		if !slices.Equal(got, want) {
			t.Errorf("latest %v: %v, want %v", latest, got, want)
		}
	}
}

func TestEventCursor(t *testing.T) {
	c := eventCursor{StartsAt: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC), ID: 7}
	got, err := decodeEventCursor(c.encode())
	if err != nil || !got.StartsAt.Equal(c.StartsAt) || got.ID != 7 {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	for _, bad := range []string{"", "!!!", eventCursor{StartsAt: c.StartsAt}.encode(), strings.Repeat("A", maxEventCursorLen+1),
		"eyJzIjoiMDAwMC0wMS0wMVQwMDowMDowMFoiLCJpIjoxfQ",           // {"s":"0000-01-01T00:00:00Z","i":1}
		"eyJzIjoiMjAyNy0wMS0wMVQwMDowMDowMFoiLCJpIjoxLCJ6IjoxfQ"} { // an unknown field
		if _, err := decodeEventCursor(bad); err == nil {
			t.Errorf("cursor %q accepted", bad)
		}
	}
}

// Two changes at once (a rename and a new limit): the second waits for the
// first's lock, then reads its result, so both are kept.
func TestUpdateEventsAtOnce(t *testing.T) {
	w, pool := committedEventWorld(t)
	e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Before"))
	if err != nil {
		t.Fatal(err)
	}
	second := NewEvents(NewRepository(pool), nil, time.Now) // no hooks
	limitErr := make(chan error, 1)
	w.events.hooks = eventHooks{afterEventLock: func() {
		go func() {
			_, err := second.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{TicketLimit: new(9)})
			limitErr <- err
		}()
		waitForLockWait(t, pool, "%FROM%events%FOR UPDATE%", limitErr)
	}}
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{Name: strp("After")}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	w.events.hooks = eventHooks{}
	if err := <-limitErr; err != nil {
		t.Fatalf("limit change: %v", err)
	}
	got, err := w.events.Get(ctx, w.orgID, e.ID)
	if err != nil || got.Name != "After" || got.TicketLimit != 9 {
		t.Errorf("after both: %q, limit %d (%v); want both changes", got.Name, got.TicketLimit, err)
	}
}

// A ticket being inserted (its foreign key holds FOR KEY SHARE on the
// event) while the layout changes: the change waits for the event's lock,
// then sees the ticket → 409 event_has_tickets.
func TestEventLayoutChangeRacingATicket(t *testing.T) {
	w, pool := committedEventWorld(t)
	e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Race"))
	if err != nil {
		t.Fatal(err)
	}
	releaseID := insertID(t, pool, `INSERT INTO releases (event_id, release_name, price) VALUES ($1, 'Standard', 10) RETURNING release_id`, e.ID)
	inserting, err := testPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inserting.Rollback(ctx) }()
	ticket(t, inserting, e.ID, releaseID, w.layoutA) // not committed yet

	done := make(chan error, 1)
	go func() {
		_, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{LayoutID: new(w.layoutB)})
		done <- err
	}()
	waitForLockWait(t, pool, "%FROM%events%FOR UPDATE%", done)
	if err := inserting.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; code(err) != "event_has_tickets" {
		t.Errorf("err = %v, want event_has_tickets", err)
	}
}

// An event's create or layout change racing the layout's deletion (item
// 1 of the review): whichever takes the layout's lock first wins, and the
// other answers 404 layout_not_found or 409 layout_in_use, never a 500.
func TestEventsRacingALayoutDelete(t *testing.T) {
	// The deletion first: the create waits on FOR KEY SHARE, then finds
	// no layout.
	t.Run("delete first, create", func(t *testing.T) {
		w, pool := committedEventWorld(t)
		done := make(chan error, 1)
		w.layouts.hooks = layoutHooks{afterInUseCheck: func() {
			go func() {
				_, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Too late"))
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%layouts%FOR KEY SHARE%", done)
		}}
		if err := w.layouts.Delete(ctx, w.orgID, w.layoutA); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if err := <-done; code(err) != "layout_not_found" {
			t.Errorf("create: err = %v, want layout_not_found", err)
		}
	})
	t.Run("delete first, patch", func(t *testing.T) {
		w, pool := committedEventWorld(t)
		e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Mover"))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		w.layouts.hooks = layoutHooks{afterInUseCheck: func() {
			go func() {
				_, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{LayoutID: new(w.layoutB)})
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%layouts%FOR KEY SHARE%", done)
		}}
		if err := w.layouts.Delete(ctx, w.orgID, w.layoutB); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if err := <-done; code(err) != "layout_not_found" {
			t.Errorf("patch: err = %v, want layout_not_found", err)
		}
	})
	// The event first: the deletion waits on FOR UPDATE, then sees the
	// event.
	t.Run("create first", func(t *testing.T) {
		w, pool := committedEventWorld(t)
		done := make(chan error, 1)
		deleter := NewLayouts(NewRepository(pool), catalog.NewRepository(pool), nil) // no hooks
		w.events.hooks = eventHooks{afterLayoutRead: func() {
			go func() { done <- deleter.Delete(ctx, w.orgID, w.layoutA) }()
			waitForLockWait(t, pool, "%FROM%layouts%FOR UPDATE%", done)
		}}
		if _, err := w.events.Create(ctx, w.orgID, w.userID, w.input("First")); err != nil {
			t.Fatalf("create: %v", err)
		}
		if err := <-done; code(err) != "layout_in_use" {
			t.Errorf("delete: err = %v, want layout_in_use", err)
		}
	})
	t.Run("patch first", func(t *testing.T) {
		w, pool := committedEventWorld(t)
		e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Mover"))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		deleter := NewLayouts(NewRepository(pool), catalog.NewRepository(pool), nil)
		w.events.hooks = eventHooks{afterLayoutRead: func() {
			go func() { done <- deleter.Delete(ctx, w.orgID, w.layoutB) }()
			waitForLockWait(t, pool, "%FROM%layouts%FOR UPDATE%", done)
		}}
		if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{LayoutID: new(w.layoutB)}); err != nil {
			t.Fatalf("patch: %v", err)
		}
		if err := <-done; code(err) != "layout_in_use" {
			t.Errorf("delete: err = %v, want layout_in_use", err)
		}
	})
}

// committedEventWorld is an eventWorld on committed data, removed when the
// test ends.
func committedEventWorld(t *testing.T) (*eventWorld, Conn) {
	t.Helper()
	lw, pool := committedLayoutWorld(t) // its cleanup removes the events, layouts and the rest
	w := &eventWorld{layoutWorld: lw, eventCache: &spyEventCache{}}
	for i, id := range []*int64{&w.layoutA, &w.layoutB} {
		l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout([]string{"A", "B"}[i]))
		if err != nil {
			t.Fatal(err)
		}
		*id = l.ID
	}
	w.artist1 = insertID(t, pool, `INSERT INTO artists (artist_name) VALUES ($1) RETURNING artist_id`, "Artist One "+tag())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM event_artists WHERE artist_id = $1`, w.artist1)
		_, _ = pool.Exec(ctx, `DELETE FROM artists WHERE artist_id = $1`, w.artist1)
	})
	w.events = NewEvents(NewRepository(pool), w.eventCache, time.Now)
	return w, pool
}
