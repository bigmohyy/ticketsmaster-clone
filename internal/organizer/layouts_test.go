package organizer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
)

// spyLayoutCache records the layouts and sections it was asked to forget.
type spyLayoutCache struct {
	mu      sync.Mutex
	calls   []forgotLayout
	failing bool
}

type forgotLayout struct {
	layoutID   int64
	sectionIDs []int64
}

func (s *spyLayoutCache) ForgetLayout(_ context.Context, layoutID int64, sectionIDs []int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, forgotLayout{layoutID, slices.Clone(sectionIDs)})
	if s.failing {
		return errors.New("redis down")
	}
	return nil
}

// layoutWorld is one organization with a manager, a venue and a
// subcategory for events.
type layoutWorld struct {
	orgID, userID, venueID, subcategoryID int64
	categoryID, cityID                    int64 // the world's own, for the committed world's cleanup
	layouts                               *Layouts
	cache                                 *spyLayoutCache
}

func newLayoutWorld(t *testing.T, conn Conn) *layoutWorld {
	t.Helper()
	w := &layoutWorld{orgID: org(t, conn), cache: &spyLayoutCache{}}
	w.userID, _ = user(t, conn, "manager")
	w.cityID = city(t, conn)
	w.venueID = insertID(t, conn, `INSERT INTO venues (venue_name, city_id) VALUES ($1, $2) RETURNING venue_id`, "Venue "+tag(), w.cityID)
	w.categoryID = insertID(t, conn, `INSERT INTO categories (category_name) VALUES ($1) RETURNING category_id`, "Cat "+tag())
	w.subcategoryID = insertID(t, conn, `INSERT INTO subcategories (category_id, subcategory_name) VALUES ($1, $2) RETURNING subcategory_id`, w.categoryID, "Sub "+tag())
	w.layouts = NewLayouts(NewRepository(conn), catalog.NewRepository(conn), w.cache)
	return w
}

// event creates an event of the world's organization on a layout, with
// one release, and returns both IDs.
func (w *layoutWorld) event(t *testing.T, conn Conn, layoutID int64, status string) (eventID, releaseID int64) {
	t.Helper()
	eventID = insertID(t, conn, `INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, event_status, ticket_limit, starts_at, ends_at)
		VALUES ($1, $2, $3, $4, $5, $6, 4, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING event_id`,
		w.orgID, w.venueID, layoutID, w.subcategoryID, "Event "+tag(), status)
	releaseID = insertID(t, conn, `INSERT INTO releases (event_id, release_name, price) VALUES ($1, 'Standard', 10) RETURNING release_id`, eventID)
	return eventID, releaseID
}

// ticket gives the event a ticket on one of the layout's seats.
func ticket(t *testing.T, conn Conn, eventID, releaseID, layoutID int64) int64 {
	t.Helper()
	return insertID(t, conn, `INSERT INTO tickets (event_id, seat_id, release_id)
		SELECT $1, st.seat_id, $2 FROM seats st JOIN sections s ON s.section_id = st.section_id
		WHERE s.layout_id = $3 ORDER BY st.seat_id LIMIT 1 RETURNING ticket_id`, eventID, releaseID, layoutID)
}

func smallLayout(name string) LayoutInput {
	return LayoutInput{Name: name, ImagePath: "layouts/test.png", Sections: []SectionInput{
		{Name: "Floor", Rows: []RangeInput{{Row: "B", From: 1, To: 3}, {Row: "A", From: 9, To: 10, Rating: intp(5)}}},
		{Name: "Box", Seats: []SeatInput{{Row: "1", Number: "1", Rating: intp(4)}}},
	}}
}

// seatsOf returns a layout's seats as "section row-number" strings, in map
// order.
func seatsOf(l catalog.Layout) []string {
	var out []string
	for _, s := range l.Sections {
		for _, r := range s.Rows {
			for _, st := range r.Seats {
				out = append(out, fmt.Sprintf("%s %s-%s", s.Name, r.Label, st.Number))
			}
		}
	}
	return out
}

// sorted returns a sorted copy.
func sorted(ids []int64) []int64 {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

func sectionIDs(l catalog.Layout) []int64 {
	var out []int64
	for _, s := range l.Sections {
		out = append(out, s.ID)
	}
	slices.Sort(out)
	return out
}

func TestCreateAndReadLayout(t *testing.T) {
	tx := testTx(t)
	w := newLayoutWorld(t, tx)
	otherOrg := org(t, tx)

	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Concert"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Box 1-1", "Floor A-9", "Floor A-10", "Floor B-1", "Floor B-2", "Floor B-3"}
	if got := seatsOf(l); !slices.Equal(got, want) || l.Name != "Concert" || l.VenueID != w.venueID || l.ImagePath != "layouts/test.png" {
		t.Errorf("created layout: %s %+v seats %v, want %v", l.Name, l, got, want)
	}
	var owner, createdBy int64
	if err := tx.QueryRow(ctx, `SELECT org_id, created_by FROM layouts WHERE layout_id = $1`, l.ID).Scan(&owner, &createdBy); err != nil ||
		owner != w.orgID || createdBy != w.userID {
		t.Errorf("layout's org_id %d, created_by %d (err %v); want %d, %d", owner, createdBy, err, w.orgID, w.userID)
	}

	// The same name at the same venue: 409; another organization may use it.
	if _, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Concert")); code(err) != "layout_name_taken" {
		t.Errorf("same name again: err = %v, want layout_name_taken", err)
	}
	if _, err := w.layouts.Create(ctx, otherOrg, w.userID, w.venueID, smallLayout("Concert")); err != nil {
		t.Errorf("another organization's layout of the same name: %v", err)
	}
	// An unknown venue.
	if _, err := w.layouts.Create(ctx, w.orgID, w.userID, 1<<62, smallLayout("X")); code(err) != "venue_not_found" {
		t.Errorf("unknown venue: err = %v", err)
	}
	// Another organization's layout is not found, for every endpoint (V3).
	if _, err := w.layouts.Get(ctx, otherOrg, l.ID); code(err) != "layout_not_found" {
		t.Errorf("another organization's Get: err = %v", err)
	}
	if _, err := w.layouts.Update(ctx, otherOrg, w.userID, l.ID, LayoutPatch{Name: strp("Mine")}); code(err) != "layout_not_found" {
		t.Errorf("another organization's Update: err = %v", err)
	}
	if _, err := w.layouts.ReplaceSections(ctx, otherOrg, w.userID, l.ID, smallLayout("").Sections); code(err) != "layout_not_found" {
		t.Errorf("another organization's ReplaceSections: err = %v", err)
	}
	if err := w.layouts.Delete(ctx, otherOrg, l.ID); code(err) != "layout_not_found" {
		t.Errorf("another organization's Delete: err = %v", err)
	}

	// The venue's list: only the organization's own, with its counts.
	list, err := w.layouts.ListForVenue(ctx, w.orgID, w.venueID)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListForVenue: %+v, %v", list, err)
	}
	if s := list[0]; s.ID != l.ID || s.SectionCount != 2 || s.SeatCount != 6 || s.InUse || !s.Editable {
		t.Errorf("summary = %+v", s)
	}
	if _, err := w.layouts.ListForVenue(ctx, w.orgID, 1<<62); code(err) != "venue_not_found" {
		t.Errorf("unknown venue's list: err = %v", err)
	}
	// A published event using it, without tickets: not editable (D6).
	other, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Shown"))
	if err != nil {
		t.Fatal(err)
	}
	w.event(t, tx, other.ID, "published")
	if list, _ := w.layouts.ListForVenue(ctx, w.orgID, w.venueID); len(list) != 2 || list[1].ID != other.ID || !list[1].InUse || list[1].Editable {
		t.Errorf("with a published event: %+v", list)
	}
	// A draft using it: in use, still editable; a ticket: not editable.
	eventID, releaseID := w.event(t, tx, l.ID, "draft")
	if list, _ := w.layouts.ListForVenue(ctx, w.orgID, w.venueID); !list[0].InUse || !list[0].Editable {
		t.Errorf("with an event: %+v", list[0])
	}
	ticket(t, tx, eventID, releaseID, l.ID)
	if list, _ := w.layouts.ListForVenue(ctx, w.orgID, w.venueID); !list[0].InUse || list[0].Editable {
		t.Errorf("with a ticket: %+v", list[0])
	}
	// The body is checked before anything is written.
	bad := smallLayout("Bad")
	bad.Sections[0].Rows[0].To = 0
	if _, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, bad); fieldsOf(t, err)["sections[0].rows[0].to"] == "" {
		t.Errorf("bad body accepted")
	}
	if _, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, LayoutInput{Name: "", ImagePath: "", Sections: bad.Sections}); len(fieldsOf(t, err)) < 2 {
		t.Errorf("blank name and image: %v", err)
	}
}

func TestUpdateLayout(t *testing.T) {
	tx := testTx(t)
	w := newLayoutWorld(t, tx)
	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("One"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Two")); err != nil {
		t.Fatal(err)
	}
	// Renamed even with tickets (any time), the image kept; the cache is told.
	eventID, releaseID := w.event(t, tx, l.ID, "published")
	ticket(t, tx, eventID, releaseID, l.ID)
	got, err := w.layouts.Update(ctx, w.orgID, w.userID, l.ID, LayoutPatch{Name: strp("Uno")})
	if err != nil || got.Name != "Uno" || got.ImagePath != "layouts/test.png" {
		t.Fatalf("rename: %+v, %v", got, err)
	}
	if len(w.cache.calls) != 1 || w.cache.calls[0].layoutID != l.ID {
		t.Errorf("cache calls = %+v, want one for layout %d", w.cache.calls, l.ID)
	}
	// A name taken by another of the organization's layouts at the venue.
	if _, err := w.layouts.Update(ctx, w.orgID, w.userID, l.ID, LayoutPatch{Name: strp("Two")}); code(err) != "layout_name_taken" {
		t.Errorf("rename onto Two: err = %v", err)
	}
	if _, err := w.layouts.Update(ctx, w.orgID, w.userID, l.ID, LayoutPatch{ImagePath: strp("")}); fieldsOf(t, err)["image_path"] == "" {
		t.Errorf("blank image accepted")
	}
}

// A rename and an image change at once: the second waits for the first's
// lock, then reads its result, so both are kept (no lost update).
func TestUpdateLayoutRenameAndImageAtOnce(t *testing.T) {
	w, pool := committedLayoutWorld(t)
	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Before"))
	if err != nil {
		t.Fatal(err)
	}
	second := NewLayouts(NewRepository(pool), catalog.NewRepository(pool), nil) // no hooks
	imageErr := make(chan error, 1)
	w.layouts.hooks = layoutHooks{afterUpdateRead: func() {
		go func() {
			_, err := second.Update(ctx, w.orgID, w.userID, l.ID, LayoutPatch{ImagePath: strp("layouts/new.png")})
			imageErr <- err
		}()
		// Wait until the image change waits for the lock, or (without the
		// lock) has finished.
		waitForLockWait(t, pool, "%FROM%layouts%FOR UPDATE%", imageErr)
	}}
	if _, err := w.layouts.Update(ctx, w.orgID, w.userID, l.ID, LayoutPatch{Name: strp("After")}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	w.layouts.hooks = layoutHooks{}
	select {
	case err := <-imageErr:
		if err != nil {
			t.Fatalf("image change: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the image change never finished")
	}
	got, err := w.layouts.Get(ctx, w.orgID, l.ID)
	if err != nil || got.Name != "After" || got.ImagePath != "layouts/new.png" {
		t.Errorf("after both: name %q, image %q (%v); want both changes", got.Name, got.ImagePath, err)
	}
}

func TestReplaceSections(t *testing.T) {
	tx := testTx(t)
	w := newLayoutWorld(t, tx)
	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Concert"))
	if err != nil {
		t.Fatal(err)
	}
	old := sectionIDs(l)
	w.event(t, tx, l.ID, "draft") // an event without tickets doesn't stop it

	got, err := w.layouts.ReplaceSections(ctx, w.orgID, w.userID, l.ID, []SectionInput{
		{Name: "Pit", Rows: []RangeInput{{Row: "A", From: 1, To: 2}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if seats := seatsOf(got); !slices.Equal(seats, []string{"Pit A-1", "Pit A-2"}) {
		t.Errorf("after the replacement: %v", seats)
	}
	var left int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM sections WHERE section_id = ANY($1)`, old).Scan(&left); err != nil || left != 0 {
		t.Errorf("old sections left: %d (%v)", left, err)
	}
	// The old sections come back from the DELETE in no set order.
	if len(w.cache.calls) != 1 || !slices.Equal(sorted(w.cache.calls[0].sectionIDs), old) {
		t.Errorf("cache calls = %+v, want the old sections %v", w.cache.calls, old)
	}

	// A ticket on the layout: 409, nothing changed, the cache not touched.
	eventID, releaseID := w.event(t, tx, l.ID, "draft")
	ticket(t, tx, eventID, releaseID, l.ID)
	_, err = w.layouts.ReplaceSections(ctx, w.orgID, w.userID, l.ID, smallLayout("").Sections)
	if code(err) != "layout_has_tickets" {
		t.Errorf("with a ticket: err = %v, want layout_has_tickets", err)
	}
	if again, _ := w.layouts.Get(ctx, w.orgID, l.ID); !slices.Equal(seatsOf(again), []string{"Pit A-1", "Pit A-2"}) || len(w.cache.calls) != 1 {
		t.Errorf("after the refusal: seats %v, cache calls %d", seatsOf(again), len(w.cache.calls))
	}

	// A published event using it, with no ticket: 409 layout_published
	// (D6), nothing changed, the cache not touched.
	shown, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Shown"))
	if err != nil {
		t.Fatal(err)
	}
	w.cache.calls = nil
	w.event(t, tx, shown.ID, "published")
	if _, err := w.layouts.ReplaceSections(ctx, w.orgID, w.userID, shown.ID, []SectionInput{{Name: "Pit", Seats: []SeatInput{{Row: "A", Number: "1"}}}}); code(err) != "layout_published" {
		t.Errorf("with a published event: err = %v, want layout_published", err)
	}
	if again, _ := w.layouts.Get(ctx, w.orgID, shown.ID); !slices.Equal(seatsOf(again), seatsOf(shown)) || len(w.cache.calls) != 0 {
		t.Errorf("after the published refusal: seats %v, cache calls %d", seatsOf(again), len(w.cache.calls))
	}
}

// A cache that fails doesn't fail the change: the entries expire on their
// own.
func TestLayoutChangeWithTheCacheDown(t *testing.T) {
	tx := testTx(t)
	w := newLayoutWorld(t, tx)
	w.cache.failing = true
	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Concert"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.layouts.Update(ctx, w.orgID, w.userID, l.ID, LayoutPatch{Name: strp("New")}); err != nil {
		t.Errorf("rename with the cache down: %v", err)
	}
}

func TestDeleteLayout(t *testing.T) {
	tx := testTx(t)
	w := newLayoutWorld(t, tx)
	unused, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Unused"))
	if err != nil {
		t.Fatal(err)
	}
	used, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Used"))
	if err != nil {
		t.Fatal(err)
	}
	w.event(t, tx, used.ID, "draft")

	if err := w.layouts.Delete(ctx, w.orgID, used.ID); code(err) != "layout_in_use" {
		t.Errorf("deleting a layout an event uses: err = %v, want layout_in_use", err)
	}
	if len(w.cache.calls) != 0 {
		t.Errorf("a refused delete touched the cache: %+v", w.cache.calls)
	}
	if err := w.layouts.Delete(ctx, w.orgID, unused.ID); err != nil {
		t.Fatal(err)
	}
	// The cache is told after the commit: the layout and its sections.
	if len(w.cache.calls) != 1 || w.cache.calls[0].layoutID != unused.ID ||
		!slices.Equal(sorted(w.cache.calls[0].sectionIDs), sectionIDs(unused)) {
		t.Errorf("cache calls = %+v, want layout %d with sections %v", w.cache.calls, unused.ID, sectionIDs(unused))
	}
	if _, err := w.layouts.Get(ctx, w.orgID, unused.ID); code(err) != "layout_not_found" {
		t.Errorf("after deleting: err = %v", err)
	}
	var seats int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM sections WHERE layout_id = $1`, unused.ID).Scan(&seats); err != nil || seats != 0 {
		t.Errorf("sections left: %d (%v)", seats, err)
	}
	// The repository maps an event's foreign key refusal to layout_in_use,
	// so a delete that gets past the check never answers a 500.
	if _, err := NewRepository(tx).deleteLayout(ctx, used.ID); !errors.Is(err, errLayoutInUse) {
		t.Errorf("deleteLayout under an event: err = %v, want errLayoutInUse", err)
	}
}

// committedLayoutWorld is a layoutWorld on committed data, removed when the
// test ends: the race tests need a second connection to see it.
func committedLayoutWorld(t *testing.T) (*layoutWorld, Conn) {
	t.Helper()
	pool := testPool(t)
	w := newLayoutWorld(t, pool)
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM tickets WHERE event_id IN (SELECT event_id FROM events WHERE org_id = $1)`,
			`DELETE FROM releases WHERE event_id IN (SELECT event_id FROM events WHERE org_id = $1)`,
			`DELETE FROM events WHERE org_id = $1`,
			`DELETE FROM sections WHERE layout_id IN (SELECT layout_id FROM layouts WHERE org_id = $1)`,
			`DELETE FROM layouts WHERE org_id = $1`,
			`DELETE FROM organizations WHERE org_id = $1`,
		} {
			if _, err := pool.Exec(ctx, q, w.orgID); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
		_, _ = pool.Exec(ctx, `DELETE FROM venues WHERE venue_id = $1`, w.venueID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE user_id = $1`, w.userID)
		// The category with its subcategories (their teams cascade), then
		// the city: TestMain counts them too.
		deleteCategory(t, pool, w.categoryID)
		if _, err := pool.Exec(ctx, `DELETE FROM cities WHERE city_id = $1`, w.cityID); err != nil {
			t.Errorf("cleanup city: %v", err)
		}
	})
	return w, pool
}

// deleteCategory deletes a committed test category with its subcategories
// (a subcategory's foreign key refuses deleting its category first).
func deleteCategory(t *testing.T, pool Conn, categoryID int64) {
	t.Helper()
	for _, q := range []string{
		`DELETE FROM subcategories WHERE category_id = $1`,
		`DELETE FROM categories WHERE category_id = $1`,
	} {
		if _, err := pool.Exec(ctx, q, categoryID); err != nil {
			t.Errorf("cleanup category: %v", err)
		}
	}
}

// A ticket made between the replacement's check and its delete (on
// another connection, which build step 4's seat assignment will stop by
// locking the layout too) makes the delete hit the ticket's foreign key:
// 409 layout_has_tickets, never a 500, and the layout unchanged.
func TestReplaceSectionsRacingATicket(t *testing.T) {
	w, pool := committedLayoutWorld(t)
	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Race"))
	if err != nil {
		t.Fatal(err)
	}
	eventID, releaseID := w.event(t, pool, l.ID, "draft")
	w.layouts.hooks = layoutHooks{afterTicketCheck: func() {
		ticket(t, pool, eventID, releaseID, l.ID) // its own transaction, committed
	}}
	_, err = w.layouts.ReplaceSections(ctx, w.orgID, w.userID, l.ID, []SectionInput{{Name: "New", Seats: []SeatInput{{Row: "A", Number: "1"}}}})
	if code(err) != "layout_has_tickets" {
		t.Errorf("err = %v, want layout_has_tickets", err)
	}
	w.layouts.hooks = layoutHooks{}
	if again, _ := w.layouts.Get(ctx, w.orgID, l.ID); !slices.Equal(seatsOf(again), seatsOf(l)) {
		t.Errorf("after the refusal: seats %v, want %v", seatsOf(again), seatsOf(l))
	}
}

// An event being created on a layout while it is deleted: the event's
// insert (its foreign key holds FOR KEY SHARE on the layout) commits while
// the delete waits on the layout's lock; the delete then sees the event and
// answers 409 layout_in_use, not a 500.
func TestDeleteLayoutRacingAnEventCreation(t *testing.T) {
	w, pool := committedLayoutWorld(t)
	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Race"))
	if err != nil {
		t.Fatal(err)
	}
	creating, err := testPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = creating.Rollback(ctx) }()
	w.event(t, creating, l.ID, "draft") // not committed yet

	done := make(chan error, 1)
	go func() { done <- w.layouts.Delete(ctx, w.orgID, l.ID) }()
	waitForLockWait(t, pool, "%FROM%layouts%FOR UPDATE%", done)
	if err := creating.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; code(err) != "layout_in_use" {
		t.Errorf("err = %v, want layout_in_use", err)
	}
}

// The other order: the delete got past its check first; the event's
// insert waits for the delete's lock, then fails on its foreign key. The
// delete succeeds.
func TestEventCreationRacingALayoutDelete(t *testing.T) {
	w, pool := committedLayoutWorld(t)
	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Race"))
	if err != nil {
		t.Fatal(err)
	}
	insertErr := make(chan error, 1)
	w.layouts.hooks = layoutHooks{afterInUseCheck: func() {
		go func() {
			_, err := pool.Exec(ctx, `INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, ticket_limit, starts_at, ends_at)
				VALUES ($1, $2, $3, $4, 'Late', 4, now() + interval '1 day', now() + interval '2 days')`,
				w.orgID, w.venueID, l.ID, w.subcategoryID)
			insertErr <- err
		}()
		waitForLockWait(t, pool, "%INSERT INTO events%", nil)
	}}
	if err := w.layouts.Delete(ctx, w.orgID, l.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := <-insertErr; pgCode(err) != pgForeignKeyViolation {
		t.Errorf("the event's insert: err = %v, want a foreign key violation", err)
	}
}

// A 100,000-seat layout is created, then replaced, each well within
// REQUEST_TIMEOUT (10 s), with a realistic number of tickets in the table:
// deleting each seat checks tickets.seat_id through tickets_seat_id_idx
// (6.5, decision 4).
func TestReplacingAHundredThousandSeatsInTime(t *testing.T) {
	if testing.Short() {
		t.Skip("slow: -short")
	}
	if raceEnabled {
		t.Skip("timing test: the race detector makes it several times slower")
	}
	const requestTimeout = 10 * time.Second
	tx := testTx(t)
	w := newLayoutWorld(t, tx)

	// 300,000 tickets of another event, on its own 300,000 seats: a few
	// stadium events' worth.
	other := insertID(t, tx, `INSERT INTO layouts (org_id, venue_id, layout_name, image_path) VALUES ($1, $2, 'Big Other', 'x.png') RETURNING layout_id`, w.orgID, w.venueID)
	section := insertID(t, tx, `INSERT INTO sections (layout_id, section_name) VALUES ($1, 'All') RETURNING section_id`, other)
	if _, err := tx.Exec(ctx, `INSERT INTO seats (section_id, row_label, seat_number)
		SELECT $1, (n / 1000)::text, (n % 1000)::text FROM generate_series(0, 299999) n`, section); err != nil {
		t.Fatal(err)
	}
	eventID, releaseID := w.event(t, tx, other, "published")
	if _, err := tx.Exec(ctx, `INSERT INTO tickets (event_id, seat_id, release_id)
		SELECT $1, st.seat_id, $2 FROM seats st WHERE st.section_id = $3`, eventID, releaseID, section); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `ANALYZE tickets; ANALYZE seats`); err != nil {
		t.Fatal(err)
	}

	big := func(prefix string) []SectionInput {
		var sections []SectionInput
		for s := 0; s < 10; s++ {
			sec := SectionInput{Name: fmt.Sprintf("%s %d", prefix, s)}
			for r := 0; r < 100; r++ {
				sec.Rows = append(sec.Rows, RangeInput{Row: fmt.Sprintf("R%d", r), From: 1, To: 100})
			}
			sections = append(sections, sec)
		}
		return sections // 10 × 100 × 100 = 100,000 seats
	}
	start := time.Now()
	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, LayoutInput{Name: "Stadium", ImagePath: "s.png", Sections: big("Lower")})
	created := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(seatsOf(l)); n != maxLayoutSeats {
		t.Fatalf("created %d seats, want %d", n, maxLayoutSeats)
	}
	start = time.Now()
	l, err = w.layouts.ReplaceSections(ctx, w.orgID, w.userID, l.ID, big("Upper"))
	replaced := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(seatsOf(l)); n != maxLayoutSeats {
		t.Fatalf("replaced with %d seats, want %d", n, maxLayoutSeats)
	}
	t.Logf("100,000 seats: created in %v, replaced in %v (300,000 tickets in the table)", created, replaced)
	if created > requestTimeout/2 || replaced > requestTimeout/2 {
		t.Errorf("created in %v, replaced in %v; want each within half of REQUEST_TIMEOUT (%v)", created, replaced, requestTimeout)
	}
}
