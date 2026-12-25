package organizer

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
)

// window is a valid window input: open now (no starts_at) to a day ahead.
func window(code *string) WindowInput {
	return WindowInput{EndsAt: time.Now().Add(24 * time.Hour), PresaleCode: code}
}

func TestAddAndDeleteWindow(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Windows")
	rel := w.release(t, ev, "Floor")
	otherOrg := org(t, tx)

	// A public window, then a presale whose code is trimmed and upper-cased
	// (W2); the times are stored to microseconds.
	in := window(nil)
	in.StartsAt = new(time.Now().Add(time.Hour + 123*time.Nanosecond))
	pub, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, in, auth.RoleManager)
	if err != nil || pub.Presale || pub.PresaleCode != nil || !pub.StartsAt.Equal(toMicros(*in.StartsAt)) {
		t.Fatalf("public window: %+v, %v", pub, err)
	}
	pre, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(strp(" fans-1 ")), auth.RoleOwner)
	if err != nil || !pre.Presale || pre.PresaleCode == nil || *pre.PresaleCode != "FANS-1" {
		t.Fatalf("presale window: %+v, %v", pre, err)
	}
	var createdBy int64
	var stored string
	if err := tx.QueryRow(ctx, `SELECT created_by, presale_code FROM release_windows WHERE window_id = $1`, pre.ID).Scan(&createdBy, &stored); err != nil ||
		createdBy != w.userID || stored != "FANS-1" {
		t.Errorf("stored: created_by %d, code %q (%v)", createdBy, stored, err)
	}
	// The answer hides the code from a role that can't see it (R9).
	hidden, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(strp("FANS-1")), auth.RoleViewer)
	if err != nil || !hidden.Presale || hidden.PresaleCode != nil {
		t.Errorf("answered for a viewer's role: %+v, %v", hidden, err)
	}
	got, err := w.releases.Get(ctx, w.orgID, rel, auth.RoleManager)
	if err != nil || len(got.Windows) != 3 {
		t.Fatalf("release after the adds: %+v, %v", got, err)
	}
	// A draft clears no cache.
	if len(w.eventCache.events) != 0 || len(w.seatCache.sections) != 0 {
		t.Errorf("a draft's window cleared caches: events %v, sections %v", w.eventCache.events, w.seatCache.sections)
	}

	// Another organization's release or window is not found.
	if _, err := w.releases.AddWindow(ctx, otherOrg, w.userID, rel, window(nil), auth.RoleManager); code(err) != "release_not_found" {
		t.Errorf("another organization's release: err = %v", err)
	}
	if err := w.releases.DeleteWindow(ctx, otherOrg, pub.ID); code(err) != "window_not_found" {
		t.Errorf("another organization's window: err = %v", err)
	}

	// Published: a change clears the event's sales and the release's
	// sections, and the last window may go (W4).
	seats, sectionOf := layoutSeats(t, tx, w.layoutA)
	if _, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SeatIDs: seats[:2]}); err != nil {
		t.Fatal(err)
	}
	setStatus(t, tx, ev, "published")
	for _, id := range []int64{pub.ID, pre.ID, hidden.ID} {
		w.eventCache.events, w.seatCache.sections = nil, nil
		if err := w.releases.DeleteWindow(ctx, w.orgID, id); err != nil {
			t.Fatalf("delete window %d: %v", id, err)
		}
		want := releaseSectionsWant(seats[:2], sectionOf)
		if !slices.Equal(w.eventCache.events, []int64{ev}) || !slices.Equal(w.seatCache.sections, want) {
			t.Errorf("published delete cleared events %v, sections %v; want [%d], %v", w.eventCache.events, w.seatCache.sections, ev, want)
		}
	}
	if got, _ := w.releases.Get(ctx, w.orgID, rel, auth.RoleManager); len(got.Windows) != 0 {
		t.Errorf("windows left: %+v", got.Windows)
	}
	if err := w.releases.DeleteWindow(ctx, w.orgID, pub.ID); code(err) != "window_not_found" {
		t.Errorf("deleted twice: err = %v", err)
	}
	w.eventCache.events, w.seatCache.sections = nil, nil
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager); err != nil ||
		!slices.Equal(w.eventCache.events, []int64{ev}) || !slices.Equal(w.seatCache.sections, releaseSectionsWant(seats[:2], sectionOf)) {
		t.Errorf("published add: cleared events %v, sections %v (%v)", w.eventCache.events, w.seatCache.sections, err)
	}

	// Cancelled: no window changes.
	if got, _ = w.releases.Get(ctx, w.orgID, rel, auth.RoleManager); len(got.Windows) != 1 {
		t.Fatalf("windows: %+v", got.Windows)
	}
	setStatus(t, tx, ev, "cancelled")
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager); code(err) != "event_cancelled" {
		t.Errorf("add on a cancelled event: err = %v", err)
	}
	if err := w.releases.DeleteWindow(ctx, w.orgID, got.Windows[0].ID); code(err) != "event_cancelled" {
		t.Errorf("delete on a cancelled event: err = %v", err)
	}
}

func TestWindowRefusals(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Refusals")
	rel := w.release(t, ev, "Floor")
	var eventEnd time.Time
	if err := tx.QueryRow(ctx, `SELECT ends_at FROM events WHERE event_id = $1`, ev).Scan(&eventEnd); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	with := func(f func(*WindowInput)) WindowInput { in := window(nil); f(&in); return in }
	tests := []struct {
		name  string
		in    WindowInput
		field string
		want  string
	}{
		{"no end", with(func(in *WindowInput) { in.EndsAt = time.Time{} }), "ends_at", "required"},
		{"two days in the past", with(func(in *WindowInput) { in.StartsAt = new(now.Add(-48 * time.Hour)) }), "starts_at", "must not be in the past"},
		{"end before start", with(func(in *WindowInput) { in.StartsAt = new(now.Add(2 * time.Hour)); in.EndsAt = now.Add(time.Hour) }), "ends_at", "after starts_at"},
		{"end equal to start", with(func(in *WindowInput) { in.StartsAt = new(now.Add(time.Hour)); in.EndsAt = now.Add(time.Hour) }), "ends_at", "after starts_at"},
		{"ended", with(func(in *WindowInput) { in.EndsAt = now.Add(-time.Hour) }), "ends_at", "future"},
		{"after the event's end", with(func(in *WindowInput) { in.EndsAt = eventEnd.Add(time.Second) }), "ends_at", "event's end"},
		{"blank code", window(strp("   ")), "presale_code", "blank"},
		{"empty code", window(strp("")), "presale_code", "blank"},
		{"a space inside", window(strp("FANS 1")), "presale_code", "letters, digits or dashes"},
		{"a tab inside", window(strp("FANS\t1")), "presale_code", "letters, digits or dashes"},
		{"long s", window(strp("ſALE")), "presale_code", "letters, digits or dashes"},
		{"dotless i", window(strp("VıP")), "presale_code", "letters, digits or dashes"},
		{"101 characters", window(strp(strings.Repeat("A", 101))), "presale_code", "letters, digits or dashes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, tt.in, auth.RoleManager)
			if f := fieldsOf(t, err); !strings.Contains(f[tt.field], tt.want) {
				t.Errorf("fields = %v, want %s containing %q", f, tt.field, tt.want)
			}
		})
	}
	// Accepted at the edges: ending exactly at the event's end; 100
	// characters; a start in the past (open now).
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, with(func(in *WindowInput) { in.EndsAt = eventEnd }), auth.RoleManager); err != nil {
		t.Errorf("ending at the event's end: %v", err)
	}
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(strp(strings.Repeat("a", 100))), auth.RoleManager); err != nil {
		t.Errorf("100 characters: %v", err)
	}
	if n := windowCount(t, tx, rel); n != 2 {
		t.Errorf("windows = %d, want 2 (the refusals stored nothing)", n)
	}
}

func windowCount(t *testing.T, conn Conn, releaseID int64) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM release_windows WHERE release_id = $1`, releaseID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// W5: at most 20 windows per release.
func TestWindowCap(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Cap")
	rel, other := w.release(t, ev, "Floor"), w.release(t, ev, "Balcony")
	for range maxReleaseWindows {
		if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager); code(err) != "too_many_windows" {
		t.Errorf("the 21st: err = %v", err)
	}
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, other, window(nil), auth.RoleManager); err != nil {
		t.Errorf("another release is unaffected: %v", err)
	}
}

// D13: a code belongs to one release of its event.
func TestPresaleCodeTaken(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Codes")
	r1, r2 := w.release(t, ev, "One"), w.release(t, ev, "Two")
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, r1, window(strp("FANS")), auth.RoleManager); err != nil {
		t.Fatal(err)
	}
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, r2, window(strp(" fans ")), auth.RoleManager); code(err) != "presale_code_taken" {
		t.Errorf("the code on another release: err = %v", err)
	}
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, r1, window(strp("fans")), auth.RoleManager); err != nil {
		t.Errorf("the code again on its own release: %v", err)
	}
	other := w.draft(t, "Other night")
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, w.release(t, other, "One"), window(strp("FANS")), auth.RoleManager); err != nil {
		t.Errorf("the code on another event: %v", err)
	}
}

// W3: an event's end can't move before one of its windows ends.
func TestEventEndBeforeWindows(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Ends"))
	if err != nil {
		t.Fatal(err)
	}
	rel := w.release(t, e.ID, "Floor")
	in := window(nil)
	in.EndsAt = e.EndsAt.Add(-time.Hour)
	win, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, in, auth.RoleManager)
	if err != nil {
		t.Fatal(err)
	}
	in.EndsAt = e.EndsAt.Add(-30 * time.Minute)
	later, err := w.releases.AddWindow(ctx, w.orgID, w.userID, w.release(t, e.ID, "Balcony"), in, auth.RoleManager)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"draft", "published"} {
		setStatus(t, tx, e.ID, status)
		// Before both windows' ends: both named, with the count.
		_, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(win.EndsAt.Add(-time.Minute))})
		d := detailsOf(err)
		if code(err) != "windows_outside_event" || !slices.Equal(anyInt64s(d["window_ids"]), []int64{win.ID, later.ID}) || d["count"] != 2 {
			t.Errorf("%s: ending before both windows: err = %v, details %v", status, err, d)
		}
		// Between them: only the later one.
		_, err = w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(win.EndsAt.Add(time.Minute))})
		if d := detailsOf(err); code(err) != "windows_outside_event" || !slices.Equal(anyInt64s(d["window_ids"]), []int64{later.ID}) || d["count"] != 1 {
			t.Errorf("%s: ending between the windows: err = %v, details %v", status, err, d)
		}
	}
	// More than 100: the first 100 IDs and the full count.
	if _, err := tx.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at)
		SELECT $1, $2, now(), $3 FROM generate_series(1, 100)`, rel, e.ID, win.EndsAt); err != nil {
		t.Fatal(err)
	}
	_, err = w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(win.EndsAt.Add(-time.Minute))})
	if d := detailsOf(err); len(anyInt64s(d["window_ids"])) != 100 || d["count"] != 102 {
		t.Errorf("102 windows outside: %d IDs, count %v (%v)", len(anyInt64s(d["window_ids"])), d["count"], err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM release_windows WHERE release_id = $1 AND window_id <> $2`, rel, win.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.releases.DeleteWindow(ctx, w.orgID, later.ID); err != nil {
		t.Fatal(err)
	}
	// Ending exactly at the window's end, or later: fine.
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(win.EndsAt)}); err != nil {
		t.Errorf("ending with the window: %v", err)
	}
	if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(e.EndsAt.Add(time.Hour))}); err != nil {
		t.Errorf("ending later: %v", err)
	}
}

// releaseSectionsWant is the sorted, distinct sections of seats.
func releaseSectionsWant(seats []int64, sectionOf map[int64]int64) []int64 {
	var out []int64
	for _, s := range seats {
		if !slices.Contains(out, sectionOf[s]) {
			out = append(out, sectionOf[s])
		}
	}
	slices.Sort(out)
	return out
}

// W1: starts_at left out opens the window now; up to 15 minutes in the
// past it is stored as now; further back it is refused. Each field's
// problem is reported on its own.
func TestWindowStart(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	rel := w.release(t, w.draft(t, "Start"), "Floor")
	// "Now" is Postgres's clock when the insert runs (statement_timestamp(),
	// item 3 of build step 6's fixes), so between a clock read before the
	// add and one after.
	dbClock := func() time.Time {
		t.Helper()
		var at time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	opensNow := func(label string, got ReleaseWindow, err error, before, after time.Time) {
		t.Helper()
		if err != nil || got.StartsAt.Before(before.Truncate(time.Microsecond)) || got.StartsAt.After(after) {
			t.Errorf("%s: starts_at %v (%v), want now (between %v and %v)", label, got.StartsAt, err, before, after)
		}
	}
	before := dbClock()
	missing, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager)
	opensNow("starts_at left out", missing, err, before, dbClock())
	in := window(nil)
	in.StartsAt = new(time.Now().Add(-10 * time.Minute))
	before = dbClock()
	recent, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, in, auth.RoleManager)
	opensNow("10 minutes in the past", recent, err, before, dbClock())
	// Two problems at once: both fields named, nothing compared.
	_, err = w.releases.AddWindow(ctx, w.orgID, w.userID, rel,
		WindowInput{StartsAt: new(time.Now().Add(-48 * time.Hour)), EndsAt: time.Now().Add(-time.Hour)}, auth.RoleManager)
	if f := fieldsOf(t, err); !strings.Contains(f["starts_at"], "past") || !strings.Contains(f["ends_at"], "future") {
		t.Errorf("both wrong: fields = %v", f)
	}
}
