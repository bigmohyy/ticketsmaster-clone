package organizer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// spySeatCache records the sections whose ticket lists it was asked to
// forget.
type spySeatCache struct {
	mu       sync.Mutex
	sections []int64
}

func (s *spySeatCache) ForgetSectionTickets(_ context.Context, _ int64, sectionIDs []int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sections = append(s.sections, sectionIDs...)
	return nil
}

// releaseWorld is an eventWorld with a releases service and spies on both
// caches.
type releaseWorld struct {
	*eventWorld
	releases  *Releases
	seatCache *spySeatCache
	fans      *fanList // committed worlds only
}

func newReleaseWorld(t *testing.T, conn Conn) *releaseWorld {
	t.Helper()
	w := &releaseWorld{eventWorld: newEventWorld(t, conn), seatCache: &spySeatCache{}}
	w.releases = NewReleases(NewRepository(conn), w.eventCache, w.seatCache)
	return w
}

// draft creates a draft event on layout A.
func (w *releaseWorld) draft(t *testing.T, name string) int64 {
	t.Helper()
	e, err := w.events.Create(ctx, w.orgID, w.userID, w.input(name))
	if err != nil {
		t.Fatal(err)
	}
	return e.ID
}

// release creates a release of the event.
func (w *releaseWorld) release(t *testing.T, eventID int64, name string) int64 {
	t.Helper()
	r, err := w.releases.Create(ctx, w.orgID, w.userID, eventID, ReleaseInput{Name: name, PriceCents: 1000}, auth.RoleManager)
	if err != nil {
		t.Fatal(err)
	}
	return r.ID
}

// layoutSeats returns a layout's seat IDs, sorted, and each seat's section.
func layoutSeats(t *testing.T, conn Conn, layoutID int64) ([]int64, map[int64]int64) {
	t.Helper()
	rows, err := conn.Query(ctx, `SELECT st.seat_id, st.section_id FROM seats st JOIN sections s ON s.section_id = st.section_id
		WHERE s.layout_id = $1 ORDER BY st.seat_id`, layoutID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var seats []int64
	section := map[int64]int64{}
	for rows.Next() {
		var seat, sec int64
		if err := rows.Scan(&seat, &sec); err != nil {
			t.Fatal(err)
		}
		seats = append(seats, seat)
		section[seat] = sec
	}
	return seats, section
}

// seatReleases returns, for each of the event's tickets, its seat's
// release.
func seatReleases(t *testing.T, conn Conn, eventID int64) map[int64]int64 {
	t.Helper()
	rows, err := conn.Query(ctx, `SELECT seat_id, release_id FROM tickets WHERE event_id = $1`, eventID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var seat, rel int64
		if err := rows.Scan(&seat, &rel); err != nil {
			t.Fatal(err)
		}
		out[seat] = rel
	}
	return out
}

func ticketOf(t *testing.T, conn Conn, eventID, seatID int64) int64 {
	t.Helper()
	var id int64
	if err := conn.QueryRow(ctx, `SELECT ticket_id FROM tickets WHERE event_id = $1 AND seat_id = $2`, eventID, seatID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// activeHold makes an active hold of a new fan on the event.
func activeHold(t *testing.T, conn Conn, eventID int64) int64 {
	t.Helper()
	fan, _ := user(t, conn, "fan")
	return insertID(t, conn, `INSERT INTO holds (user_id, event_id, expires_at) VALUES ($1, $2, now() + interval '10 minutes') RETURNING hold_id`, fan, eventID)
}

func holdTicket(t *testing.T, conn Conn, holdID, ticketID int64) {
	t.Helper()
	if _, err := conn.Exec(ctx, `UPDATE tickets SET ticket_status = 'held', hold_id = $1, held_price = 10 WHERE ticket_id = $2`, holdID, ticketID); err != nil {
		t.Fatal(err)
	}
}

// sellTicket sells a ticket to a new buyer and returns the buyer: on
// committed data, the caller must delete it (a committed world's fans).
func sellTicket(t *testing.T, conn Conn, ticketID int64) int64 {
	t.Helper()
	fan, _ := user(t, conn, "buyer")
	if _, err := conn.Exec(ctx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = $2 WHERE ticket_id = $3`, fan, "B"+tag(), ticketID); err != nil {
		t.Fatal(err)
	}
	return fan
}

func TestCreateAndReadRelease(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Releases")
	otherOrg := org(t, tx)

	r, err := w.releases.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: "Floor", PriceCents: 19950}, auth.RoleManager)
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "Floor" || r.Type != "standard" || r.PriceCents != 19950 || r.Currency != "USD" || r.EventID != ev ||
		r.Tickets != (ReleaseTickets{}) || r.Windows == nil || len(r.Windows) != 0 {
		t.Errorf("created = %+v", r)
	}
	var createdBy int64
	var price string
	if err := tx.QueryRow(ctx, `SELECT created_by, price::text FROM releases WHERE release_id = $1`, r.ID).Scan(&createdBy, &price); err != nil ||
		createdBy != w.userID || price != "199.50" {
		t.Errorf("stored created_by %d, price %s (%v)", createdBy, price, err)
	}
	vip, err := w.releases.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: "VIP", Type: strp("vip"), PriceCents: 10_000_000}, auth.RoleManager)
	if err != nil || vip.Type != "vip" || vip.PriceCents != 10_000_000 {
		t.Fatalf("vip at the highest price: %+v, %v", vip, err)
	}

	// The same name in another case: taken (R8; the handler trims spaces).
	if _, err := w.releases.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: "vIp", PriceCents: 100}, auth.RoleManager); code(err) != "release_name_taken" {
		t.Errorf("a name taken: err = %v", err)
	}

	// Ticket counts and windows; presale codes only when shown (R9).
	seats, _ := layoutSeats(t, tx, w.layoutA)
	if _, err := w.releases.Assign(ctx, w.orgID, r.ID, Assignment{SeatIDs: seats[:3]}); err != nil {
		t.Fatal(err)
	}
	holdTicket(t, tx, activeHold(t, tx, ev), ticketOf(t, tx, ev, seats[0]))
	sellTicket(t, tx, ticketOf(t, tx, ev, seats[1]))
	if _, err := tx.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code) VALUES
		($1, $2, now() + interval '2 days', now() + interval '3 days', NULL), ($1, $2, now() + interval '1 day', now() + interval '2 days', 'FANS')`, r.ID, ev); err != nil {
		t.Fatal(err)
	}
	got, err := w.releases.Get(ctx, w.orgID, r.ID, auth.RoleManager)
	if err != nil || got.Tickets != (ReleaseTickets{Available: 1, Held: 1, Sold: 1}) || len(got.Windows) != 2 ||
		!got.Windows[0].Presale || got.Windows[0].PresaleCode == nil || *got.Windows[0].PresaleCode != "FANS" ||
		got.Windows[1].Presale || got.Windows[1].PresaleCode != nil {
		t.Errorf("read by a manager: %+v, %v", got, err)
	}
	hidden, err := w.releases.Get(ctx, w.orgID, r.ID, auth.RoleViewer)
	if err != nil || !hidden.Windows[0].Presale || hidden.Windows[0].PresaleCode != nil {
		t.Errorf("read by a viewer: %+v, %v", hidden.Windows, err)
	}
	list, err := w.releases.List(ctx, w.orgID, ev, auth.RoleViewer)
	if err != nil || len(list) != 2 || list[0].ID != r.ID || list[1].ID != vip.ID || list[0].Windows[0].PresaleCode != nil {
		t.Errorf("list: %+v, %v", list, err)
	}
	// The service decides from the role (R9): an owner sees the code; an
	// empty or unknown role doesn't, and neither does a viewer's create.
	for role, want := range map[string]bool{auth.RoleOwner: true, auth.RoleManager: true, auth.RoleViewer: false, "": false, "admin": false} {
		got, err := w.releases.Get(ctx, w.orgID, r.ID, role)
		if err != nil || (got.Windows[0].PresaleCode != nil) != want {
			t.Errorf("role %q: code shown = %v, want %v (%v)", role, got.Windows[0].PresaleCode != nil, want, err)
		}
		list, err := w.releases.List(ctx, w.orgID, ev, role)
		if err != nil || (list[0].Windows[0].PresaleCode != nil) != want {
			t.Errorf("role %q list: code shown = %v, want %v (%v)", role, err == nil && list[0].Windows[0].PresaleCode != nil, want, err)
		}
	}
	if upd, err := w.releases.Update(ctx, w.orgID, w.userID, r.ID, ReleasePatch{PriceCents: new(int64(19950))}, auth.RoleViewer); err != nil || upd.Windows[0].PresaleCode != nil {
		t.Errorf("an update answered for a viewer's role shows the code: %+v, %v", upd.Windows, err)
	}

	// Another organization: its event and release are not found.
	if _, err := w.releases.List(ctx, otherOrg, ev, auth.RoleManager); code(err) != "event_not_found" {
		t.Errorf("another organization's list: err = %v", err)
	}
	if _, err := w.releases.Get(ctx, otherOrg, r.ID, auth.RoleManager); code(err) != "release_not_found" {
		t.Errorf("another organization's release: err = %v", err)
	}
	if _, err := w.releases.Create(ctx, otherOrg, w.userID, ev, ReleaseInput{Name: "X", PriceCents: 100}, auth.RoleManager); code(err) != "event_not_found" {
		t.Errorf("another organization's event: err = %v", err)
	}

	// A cancelled event takes no release (R2); at most 100 per event.
	c := w.draft(t, "Cancelled")
	setStatus(t, tx, c, "cancelled")
	if _, err := w.releases.Create(ctx, w.orgID, w.userID, c, ReleaseInput{Name: "X", PriceCents: 100}, auth.RoleManager); code(err) != "event_cancelled" {
		t.Errorf("a cancelled event: err = %v", err)
	}
	full := w.draft(t, "Full")
	if _, err := tx.Exec(ctx, `INSERT INTO releases (event_id, release_name, price) SELECT $1, 'R' || n, 1 FROM generate_series(1, 100) n`, full); err != nil {
		t.Fatal(err)
	}
	if _, err := w.releases.Create(ctx, w.orgID, w.userID, full, ReleaseInput{Name: "One more", PriceCents: 100}, auth.RoleManager); code(err) != "too_many_releases" {
		t.Errorf("a 101st release: err = %v", err)
	}
}

func TestReleaseFieldRefusals(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Refusals")
	rel := w.release(t, ev, "Standard")
	tests := []struct {
		name  string
		in    ReleaseInput
		patch ReleasePatch
		field string
		want  string
	}{
		{"blank name", ReleaseInput{Name: "", PriceCents: 100}, ReleasePatch{Name: strp("")}, "name", "required"},
		{"NUL in the name", ReleaseInput{Name: "a\x00b", PriceCents: 100}, ReleasePatch{Name: strp("a\x00b")}, "name", "control characters"},
		{"long name", ReleaseInput{Name: strings.Repeat("n", 101), PriceCents: 100}, ReleasePatch{Name: strp(strings.Repeat("n", 101))}, "name", "at most 100"},
		{"unknown type", ReleaseInput{Name: "X", Type: strp("gold"), PriceCents: 100}, ReleasePatch{Type: strp("gold")}, "type", "standard or vip"},
		{"empty type", ReleaseInput{Name: "X", Type: strp(""), PriceCents: 100}, ReleasePatch{Type: strp("")}, "type", "standard or vip"},
		{"free", ReleaseInput{Name: "X", PriceCents: 0}, ReleasePatch{PriceCents: new(int64(0))}, "price_cents", "1 to 10000000"},
		{"negative", ReleaseInput{Name: "X", PriceCents: -5}, ReleasePatch{PriceCents: new(int64(-5))}, "price_cents", "1 to 10000000"},
		{"over $100,000", ReleaseInput{Name: "X", PriceCents: 10_000_001}, ReleasePatch{PriceCents: new(int64(10_000_001))}, "price_cents", "1 to 10000000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := w.releases.Create(ctx, w.orgID, w.userID, ev, tt.in, auth.RoleManager)
			if f := fieldsOf(t, err); !strings.Contains(f[tt.field], tt.want) {
				t.Errorf("create: fields = %v, want %s containing %q", f, tt.field, tt.want)
			}
			_, err = w.releases.Update(ctx, w.orgID, w.userID, rel, tt.patch, auth.RoleManager)
			if f := fieldsOf(t, err); !strings.Contains(f[tt.field], tt.want) {
				t.Errorf("patch: fields = %v, want %s containing %q", f, tt.field, tt.want)
			}
		})
	}
}

func TestUpdateRelease(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Changes")
	rel := w.release(t, ev, "Standard")
	w.release(t, ev, "Balcony")

	got, err := w.releases.Update(ctx, w.orgID, w.userID, rel, ReleasePatch{Name: strp("Floor"), Type: strp("vip"), PriceCents: new(int64(2500))}, auth.RoleManager)
	if err != nil || got.Name != "Floor" || got.Type != "vip" || got.PriceCents != 2500 {
		t.Fatalf("draft change: %+v, %v", got, err)
	}
	if len(w.eventCache.events) != 0 {
		t.Errorf("a draft's release change cleared the cache: %v", w.eventCache.events)
	}
	if _, err := w.releases.Update(ctx, w.orgID, w.userID, rel, ReleasePatch{Name: strp("BALCONY")}, auth.RoleManager); code(err) != "release_name_taken" {
		t.Errorf("renamed to a taken name: err = %v", err)
	}

	// Published: the price changes at any time; the type only until a
	// ticket sells; the event's sale setup is forgotten after each change.
	setStatus(t, tx, ev, "published")
	seats, _ := layoutSeats(t, tx, w.layoutA)
	if _, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SeatIDs: seats[:1]}); err != nil {
		t.Fatal(err)
	}
	sellTicket(t, tx, ticketOf(t, tx, ev, seats[0]))
	w.eventCache.events = nil
	if got, err := w.releases.Update(ctx, w.orgID, w.userID, rel, ReleasePatch{PriceCents: new(int64(3000)), Type: strp("vip")}, auth.RoleManager); err != nil || got.PriceCents != 3000 {
		t.Errorf("a sold release's price (and its own type sent back): %+v, %v", got, err)
	}
	if !slices.Equal(w.eventCache.events, []int64{ev}) {
		t.Errorf("cache calls = %v, want [%d]", w.eventCache.events, ev)
	}
	if _, err := w.releases.Update(ctx, w.orgID, w.userID, rel, ReleasePatch{Type: strp("standard")}, auth.RoleManager); code(err) != "release_type_locked" {
		t.Errorf("a sold release's type: err = %v", err)
	}
	// A held ticket locks the type too (D12 revised).
	held := w.release(t, ev, "Held")
	if _, err := w.releases.Assign(ctx, w.orgID, held, Assignment{SeatIDs: seats[1:2]}); err != nil {
		t.Fatal(err)
	}
	holdTicket(t, tx, activeHold(t, tx, ev), ticketOf(t, tx, ev, seats[1]))
	if _, err := w.releases.Update(ctx, w.orgID, w.userID, held, ReleasePatch{Type: strp("vip")}, auth.RoleManager); code(err) != "release_type_locked" {
		t.Errorf("a held release's type: err = %v", err)
	}
	// A PATCH equal to the current values writes nothing and clears no
	// cache.
	var before, after time.Time
	if err := tx.QueryRow(ctx, `SELECT updated_at FROM releases WHERE release_id = $1`, rel).Scan(&before); err != nil {
		t.Fatal(err)
	}
	w.eventCache.events = nil
	if got, err := w.releases.Update(ctx, w.orgID, w.userID, rel, ReleasePatch{Name: strp("Floor"), Type: strp("vip"), PriceCents: new(int64(3000))}, auth.RoleManager); err != nil || got.PriceCents != 3000 {
		t.Errorf("an unchanged PATCH: %+v, %v", got, err)
	}
	if err := tx.QueryRow(ctx, `SELECT updated_at FROM releases WHERE release_id = $1`, rel).Scan(&after); err != nil || !after.Equal(before) || len(w.eventCache.events) != 0 {
		t.Errorf("an unchanged PATCH: updated_at %v → %v, cache calls %v; want no write, no clear", before, after, w.eventCache.events)
	}
	// Cancelled: nothing changes. Another organization: not found.
	setStatus(t, tx, ev, "cancelled")
	if _, err := w.releases.Update(ctx, w.orgID, w.userID, rel, ReleasePatch{Name: strp("X")}, auth.RoleManager); code(err) != "event_cancelled" {
		t.Errorf("a cancelled event's release: err = %v", err)
	}
	if _, err := w.releases.Update(ctx, org(t, tx), w.userID, rel, ReleasePatch{Name: strp("X")}, auth.RoleManager); code(err) != "release_not_found" {
		t.Errorf("another organization's release: err = %v", err)
	}
}

// D12 and the owner's question 3: what a delete removes, what refuses it,
// and that a ticket an old hold once had deletes like any other.
func TestDeleteRelease(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Deletes")
	setStatus(t, tx, ev, "published")
	seats, section := layoutSeats(t, tx, w.layoutA)

	// Available tickets (one of them in a hold that ended), a window: the
	// tickets and the window go, the seats have no ticket again, the
	// ended hold stays and reads no tickets.
	rel := w.release(t, ev, "Goes")
	if _, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SeatIDs: seats[:2]}); err != nil {
		t.Fatal(err)
	}
	old := activeHold(t, tx, ev)
	holdTicket(t, tx, old, ticketOf(t, tx, ev, seats[0]))
	if _, err := tx.Exec(ctx, `UPDATE tickets SET ticket_status = 'available', hold_id = NULL, held_price = NULL WHERE hold_id = $1;
		`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE holds SET hold_status = 'released', ended_at = now() WHERE hold_id = $1`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at) VALUES ($1, $2, now(), now() + interval '1 day')`, rel, ev); err != nil {
		t.Fatal(err)
	}
	w.seatCache.sections = nil
	w.eventCache.events = nil
	if err := w.releases.Delete(ctx, w.orgID, rel); err != nil {
		t.Fatalf("delete: %v", err)
	}
	var left int
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM releases WHERE release_id = $1) + (SELECT count(*) FROM tickets WHERE release_id = $1)
		+ (SELECT count(*) FROM release_windows WHERE release_id = $1)`, rel).Scan(&left); err != nil || left != 0 {
		t.Errorf("rows left: %d (%v)", left, err)
	}
	if n, err := db.New(tx).ListHoldTickets(ctx, old); err != nil || len(n) != 0 {
		t.Errorf("the ended hold's tickets: %v, %v", n, err)
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT hold_status FROM holds WHERE hold_id = $1`, old).Scan(&status); err != nil || status != "released" {
		t.Errorf("the ended hold: %q (%v)", status, err)
	}
	if !slices.Equal(w.eventCache.events, []int64{ev}) || !slices.Equal(w.seatCache.sections, []int64{section[seats[0]]}) {
		t.Errorf("cache calls: events %v, sections %v", w.eventCache.events, w.seatCache.sections)
	}

	// A held or a sold ticket refuses it (R4), and nothing is deleted.
	for _, state := range []string{"held", "sold"} {
		t.Run(state, func(t *testing.T) {
			r := w.release(t, ev, "Stays "+state)
			if _, err := w.releases.Assign(ctx, w.orgID, r, Assignment{SeatIDs: seats[2:4]}); err != nil {
				t.Fatal(err)
			}
			id := ticketOf(t, tx, ev, seats[2])
			if state == "held" {
				holdTicket(t, tx, activeHold(t, tx, ev), id)
			} else {
				sellTicket(t, tx, id)
			}
			err := w.releases.Delete(ctx, w.orgID, r)
			if code(err) != "tickets_held_or_sold" || !slices.Equal(anyInt64s(detailsOf(err)["ticket_ids"]), []int64{id}) || detailsOf(err)["count"] != 1 {
				t.Errorf("err = %v, details %v", err, detailsOf(err))
			}
			if got := seatReleases(t, tx, ev); got[seats[3]] != r {
				t.Errorf("the available ticket was deleted: %v", got)
			}
			if _, err := tx.Exec(ctx, `DELETE FROM tickets WHERE release_id = $1`, r); err != nil { // free the seats for the next case
				t.Fatal(err)
			}
		})
	}

	// A ticket the delete doesn't remove (the check skipped): the foreign
	// key refuses the release, answered 409, never a 500.
	r := w.release(t, ev, "Guarded")
	if _, err := w.releases.Assign(ctx, w.orgID, r, Assignment{SeatIDs: seats[4:5]}); err != nil {
		t.Fatal(err)
	}
	sellTicket(t, tx, ticketOf(t, tx, ev, seats[4]))
	if _, err := NewRepository(tx).deleteRelease(ctx, r); !errors.Is(err, errReleaseHasSales) {
		t.Errorf("deleteRelease with a sold ticket: err = %v, want errReleaseHasSales", err)
	}
}

func anyInt64s(v any) []int64 {
	switch s := v.(type) {
	case []int64:
		return s
	case []any:
		var out []int64
		for _, x := range s {
			switch n := x.(type) {
			case float64:
				out = append(out, int64(n))
			case int64:
				out = append(out, n)
			}
		}
		return out
	}
	return nil
}

func TestAssignSeats(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Assign")
	seats, section := layoutSeats(t, tx, w.layoutA)
	floor, box := section[seats[0]], section[seats[len(seats)-1]]
	r1, r2 := w.release(t, ev, "One"), w.release(t, ev, "Two")

	// New tickets for seats, then a whole section: some created, some
	// unchanged.
	res, err := w.releases.Assign(ctx, w.orgID, r1, Assignment{SeatIDs: seats[:2]})
	if err != nil || res != (AssignmentResult{Created: 2}) {
		t.Fatalf("two seats: %+v, %v", res, err)
	}
	var floorSeats []int64
	for _, s := range seats {
		if section[s] == floor {
			floorSeats = append(floorSeats, s)
		}
	}
	res, err = w.releases.Assign(ctx, w.orgID, r1, Assignment{SectionIDs: []int64{floor}})
	if err != nil || res != (AssignmentResult{Created: len(floorSeats) - 2, Unchanged: 2}) {
		t.Fatalf("the floor: %+v, %v", res, err)
	}
	// Moving: available tickets of another release move; seats and
	// sections together count each seat once.
	res, err = w.releases.Assign(ctx, w.orgID, r2, Assignment{SeatIDs: []int64{seats[0], seats[len(seats)-1]}, SectionIDs: []int64{floor}})
	if err != nil || res != (AssignmentResult{Created: 1, Moved: len(floorSeats)}) {
		t.Fatalf("moving the floor and adding the box: %+v, %v", res, err)
	}
	got := seatReleases(t, tx, ev)
	for _, s := range seats {
		if got[s] != r2 {
			t.Errorf("seat %d in release %d, want %d", s, got[s], r2)
		}
	}
	if len(w.seatCache.sections) != 0 {
		t.Errorf("a draft's assignment cleared the cache: %v", w.seatCache.sections)
	}

	// Held and sold tickets refuse the whole request (R4): nothing moves.
	h := ticketOf(t, tx, ev, seats[0])
	holdTicket(t, tx, activeHold(t, tx, ev), h)
	s := ticketOf(t, tx, ev, seats[1])
	sellTicket(t, tx, s)
	_, err = w.releases.Assign(ctx, w.orgID, r1, Assignment{SectionIDs: []int64{floor, box}})
	if code(err) != "tickets_held_or_sold" || !slices.Equal(anyInt64s(detailsOf(err)["ticket_ids"]), sorted([]int64{h, s})) || detailsOf(err)["count"] != 2 {
		t.Errorf("held and sold: err = %v, details %v", err, detailsOf(err))
	}
	if got := seatReleases(t, tx, ev); got[seats[2]] != r2 {
		t.Errorf("a refused assignment moved a ticket: %v", got)
	}

	// A published event: the touched sections are forgotten.
	setStatus(t, tx, ev, "published")
	if _, err := w.releases.Assign(ctx, w.orgID, r1, Assignment{SeatIDs: []int64{seats[len(seats)-1]}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.seatCache.sections, []int64{box}) {
		t.Errorf("sections forgotten: %v, want [%d]", w.seatCache.sections, box)
	}
}

func TestAssignRefusals(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "Refused")
	rel := w.release(t, ev, "Standard")
	seats, section := layoutSeats(t, tx, w.layoutA)
	otherSeats, otherSection := layoutSeats(t, tx, w.layoutB) // the event is on layout A

	for _, tt := range []struct {
		name string
		a    Assignment
		code string
		fld  string
	}{
		{"another layout's seat", Assignment{SeatIDs: []int64{seats[0], otherSeats[0]}}, "seat_not_found", ""},
		{"another layout's section", Assignment{SectionIDs: []int64{otherSection[otherSeats[0]]}}, "section_not_found", ""},
		{"a missing seat", Assignment{SeatIDs: []int64{1 << 62}}, "seat_not_found", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := w.releases.Assign(ctx, w.orgID, rel, tt.a)
			if tt.code != "" {
				if code(err) != tt.code {
					t.Errorf("err = %v, want %s", err, tt.code)
				}
				return
			}
			if fieldsOf(t, err)[tt.fld] == "" {
				t.Errorf("err = %v, want a 400 on %s", err, tt.fld)
			}
		})
	}
	if _, err := w.releases.Assign(ctx, org(t, tx), rel, Assignment{SeatIDs: seats[:1]}); code(err) != "release_not_found" {
		t.Errorf("another organization's release: err = %v", err)
	}
	setStatus(t, tx, ev, "cancelled")
	if _, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SectionIDs: []int64{section[seats[0]]}}); code(err) != "event_cancelled" {
		t.Errorf("a cancelled event: err = %v", err)
	}
	if n := len(seatReleases(t, tx, ev)); n != 0 {
		t.Errorf("refused assignments made %d tickets", n)
	}
}

// R3's cap counts the seats of seat_ids and section_ids together, before
// any ticket is touched.
func TestAssignCap(t *testing.T) {
	if raceEnabled {
		t.Skip("20,001 seats: slow under -race")
	}
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	big, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, LayoutInput{Name: "Big", ImagePath: "x.png", Sections: []SectionInput{
		{Name: "North", Rows: rowsOf(10, 1000)},
		{Name: "South", Rows: append(rowsOf(10, 1000), RangeInput{Row: "Z", From: 1, To: 1})},
	}})
	if err != nil {
		t.Fatal(err)
	}
	in := w.input("Big night")
	in.LayoutID = big.ID
	e, err := w.events.Create(ctx, w.orgID, w.userID, in)
	if err != nil {
		t.Fatal(err)
	}
	rel := w.release(t, e.ID, "All")
	var sections []int64
	if err := tx.QueryRow(ctx, `SELECT array_agg(section_id ORDER BY section_id) FROM sections WHERE layout_id = $1`, big.ID).Scan(&sections); err != nil {
		t.Fatal(err)
	}
	_, err = w.releases.Assign(ctx, w.orgID, rel, Assignment{SectionIDs: sections})
	if f := fieldsOf(t, err); f["section_ids"] != "these sections have 20001 seats; one request takes at most 20000 seats" || f["seat_ids"] != "" {
		t.Errorf("20,001 seats from section_ids: fields = %v, want section_ids named", f)
	}
	if n := len(seatReleases(t, tx, e.ID)); n != 0 {
		t.Errorf("the refused assignment made %d tickets", n)
	}
	// Exactly 20,000 pass: the 10,000-seat section and 10,000 seats of
	// the other.
	seats, section := layoutSeats(t, tx, big.ID)
	bySection := map[int64][]int64{}
	for _, s := range seats {
		bySection[section[s]] = append(bySection[section[s]], s)
	}
	small, large := sections[0], sections[1]
	if len(bySection[small]) != 10_000 {
		small, large = large, small
	}
	res, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SectionIDs: []int64{small}, SeatIDs: bySection[large][:10_000]})
	if err != nil || res.Created != 20_000 {
		t.Errorf("exactly 20,000: %+v, %v", res, err)
	}
}

// rowsOf is n rows ("R1", "R2", ...) of perRow seats each.
func rowsOf(n, perRow int) []RangeInput {
	out := make([]RangeInput, n)
	for i := range out {
		out[i] = RangeInput{Row: fmt.Sprintf("R%d", i+1), From: 1, To: perRow}
	}
	return out
}

// The assignment's shape is the handler's (assignRequest.Validate).
func TestAssignRequestValidate(t *testing.T) {
	for _, tt := range []struct {
		name  string
		req   assignRequest
		field string // "" = valid
	}{
		{"seats", assignRequest{SeatIDs: []int64{1, 2}}, ""},
		{"sections", assignRequest{SectionIDs: []int64{3}}, ""},
		{"nothing", assignRequest{}, "seat_ids"},
		{"empty lists", assignRequest{SeatIDs: []int64{}, SectionIDs: []int64{}}, "seat_ids"},
		{"a repeated seat", assignRequest{SeatIDs: []int64{4, 4}}, "seat_ids"},
		{"a zero seat", assignRequest{SeatIDs: []int64{0}}, "seat_ids"},
		{"a negative section", assignRequest{SectionIDs: []int64{-1}}, "section_ids"},
		{"a repeated section", assignRequest{SeatIDs: []int64{1}, SectionIDs: []int64{5, 5}}, "section_ids"},
		{"20,001 seat IDs", assignRequest{SeatIDs: make([]int64, 20_001)}, "seat_ids"},
		{"1,001 sections", assignRequest{SectionIDs: make([]int64, 1_001)}, "section_ids"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.Validate()
			if tt.field == "" {
				if err != nil {
					t.Errorf("err = %v, want valid", err)
				}
				return
			}
			if fieldsOf(t, err)[tt.field] == "" {
				t.Errorf("err = %v, want a problem on %s", err, tt.field)
			}
		})
	}
	ids := make([]int64, 20_000)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	if err := (&assignRequest{SeatIDs: ids}).Validate(); err != nil {
		t.Errorf("exactly 20,000 seat IDs: %v", err)
	}
}

// D11 revised (owner's call 2): a ticket already in the release stays,
// held and sold ones too; only tickets that would move are refused.
func TestAssignKeepsHeldAndSoldInPlace(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	ev := w.draft(t, "In place")
	seats, section := layoutSeats(t, tx, w.layoutA)
	floor := section[seats[0]]
	rel := w.release(t, ev, "Floor")
	res, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SectionIDs: []int64{floor}})
	if err != nil {
		t.Fatal(err)
	}
	sellTicket(t, tx, ticketOf(t, tx, ev, seats[0]))
	holdTicket(t, tx, activeHold(t, tx, ev), ticketOf(t, tx, ev, seats[1]))
	again, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SectionIDs: []int64{floor}})
	if err != nil || again != (AssignmentResult{Unchanged: res.Created}) {
		t.Errorf("the section again, a seat sold and one held: %+v, %v; want %d unchanged", again, err, res.Created)
	}
	// Moving them elsewhere is still refused.
	other := w.release(t, ev, "Other")
	if _, err := w.releases.Assign(ctx, w.orgID, other, Assignment{SectionIDs: []int64{floor}}); code(err) != "tickets_held_or_sold" {
		t.Errorf("moving the section away: err = %v", err)
	}
}

// R4: a 409 lists the first 100 ticket IDs and counts them all, for an
// assignment and a delete alike.
func TestConflictListsAtMostAHundred(t *testing.T) {
	tx := testTx(t)
	w := newReleaseWorld(t, tx)
	l, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, LayoutInput{Name: "Hall", ImagePath: "x.png",
		Sections: []SectionInput{{Name: "Stalls", Rows: rowsOf(1, 150)}}})
	if err != nil {
		t.Fatal(err)
	}
	in := w.input("Busy")
	in.LayoutID = l.ID
	e, err := w.events.Create(ctx, w.orgID, w.userID, in)
	if err != nil {
		t.Fatal(err)
	}
	from, to := w.release(t, e.ID, "From"), w.release(t, e.ID, "To")
	seats, section := layoutSeats(t, tx, l.ID)
	if _, err := w.releases.Assign(ctx, w.orgID, from, Assignment{SeatIDs: seats}); err != nil {
		t.Fatal(err)
	}
	hold := activeHold(t, tx, e.ID)
	if _, err := tx.Exec(ctx, `UPDATE tickets SET ticket_status = 'held', hold_id = $1, held_price = 10 WHERE event_id = $2`, hold, e.ID); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	if err := tx.QueryRow(ctx, `SELECT array_agg(ticket_id ORDER BY ticket_id) FROM tickets WHERE event_id = $1`, e.ID).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"assign": func() error {
			_, err := w.releases.Assign(ctx, w.orgID, to, Assignment{SectionIDs: []int64{section[seats[0]]}})
			return err
		}(),
		"delete": w.releases.Delete(ctx, w.orgID, from),
	} {
		d := detailsOf(err)
		if code(err) != "tickets_held_or_sold" || d["count"] != 150 || !slices.Equal(anyInt64s(d["ticket_ids"]), ids[:100]) {
			t.Errorf("%s: err = %v, count %v, %d IDs", name, err, d["count"], len(anyInt64s(d["ticket_ids"])))
		}
	}
}

// The over-20,000 message is written out for each shape of request (R3).
func TestAssignmentTooBigMessages(t *testing.T) {
	tests := []struct {
		name  string
		a     Assignment
		field string
		want  string
	}{
		{"seat_ids", Assignment{SeatIDs: []int64{1}}, "seat_ids",
			"names 20001 seats; one request takes at most 20000 seats"},
		{"section_ids", Assignment{SectionIDs: []int64{1}}, "section_ids",
			"these sections have 20001 seats; one request takes at most 20000 seats"},
		{"both", Assignment{SeatIDs: []int64{1}, SectionIDs: []int64{1}}, "section_ids",
			"these sections and seat_ids together name 20001 seats; one request takes at most 20000 seats"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := fieldsOf(t, errAssignmentTooBig(tt.a, 20_001))
			if len(f) != 1 || f[tt.field] != tt.want {
				t.Errorf("fields = %v, want %s: %q", f, tt.field, tt.want)
			}
		})
	}
}

type failingSales struct{}

func (failingSales) ForgetEventSales(context.Context, int64) error { return errors.New("sales down") }

type failingSeats struct{}

func (failingSeats) ForgetSectionTickets(context.Context, int64, []int64) error {
	return errors.New("seats down")
}

// afterChange writes one warning per change, naming every cache clear that
// failed.
func TestAfterChangeLogsOneWarning(t *testing.T) {
	tests := []struct {
		name   string
		sales  EventSalesCache
		seats  SectionTicketsCache
		failed string
	}{
		{"both", failingSales{}, failingSeats{}, "failed=event_sales,section_tickets"},
		{"sales only", failingSales{}, &spySeatCache{}, "failed=event_sales "},
		{"seats only", &spyEventCache{}, failingSeats{}, "failed=section_tickets "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prev)
			s := NewReleases(nil, tt.sales, tt.seats)
			s.afterChange(ctx, "published", 7, []int64{1, 2})
			out := logs.String()
			if n := strings.Count(out, "\n"); n != 1 || !strings.Contains(out, tt.failed) || !strings.Contains(out, "event_id=7") {
				t.Errorf("%d lines, want 1 naming %q: %s", n, tt.failed, out)
			}
		})
	}
	// Nothing failed: no line.
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	NewReleases(nil, &spyEventCache{}, &spySeatCache{}).afterChange(ctx, "published", 7, []int64{1})
	if logs.Len() != 0 {
		t.Errorf("logged with no failure: %s", logs.String())
	}
}
