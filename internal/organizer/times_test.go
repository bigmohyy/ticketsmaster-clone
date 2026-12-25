package organizer

import (
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
)

// Every time the organizer side answers is in UTC, like the events,
// releases and the fan side: pgx returns timestamptz in the server's local
// zone, so each repository converts (found in build step 7's Postman run:
// members, venues and layouts answered "+02:00"). Location() == time.UTC
// fails for a pgx time even on a machine whose zone is UTC (its location
// is time.Local), so this holds wherever it runs.
func TestTimesAreUTC(t *testing.T) {
	tx := testTx(t)
	w := newLayoutWorld(t, tx)
	utc := func(what string, ts ...time.Time) {
		t.Helper()
		for _, x := range ts {
			if x.Location() != time.UTC {
				t.Errorf("%s: %v is in %v, want UTC", what, x, x.Location())
			}
		}
	}

	members := NewMembers(NewRepository(tx), &spyMarker{})
	_, email := user(t, tx, "times")
	m, err := members.Add(ctx, w.orgID, email, auth.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	utc("Members.Add", m.CreatedAt)
	m, err = members.ChangeRole(ctx, w.orgID, m.UserID, auth.RoleManager)
	if err != nil {
		t.Fatal(err)
	}
	utc("Members.ChangeRole", m.CreatedAt)
	list, err := members.List(ctx, w.orgID)
	if err != nil || len(list) == 0 {
		t.Fatalf("Members.List = %v, %v", list, err)
	}
	utc("Members.List", list[0].CreatedAt)

	venues := NewVenues(NewRepository(tx))
	v, err := venues.Create(ctx, w.orgID, w.userID, venueInput(city(t, tx), "Times Hall "+tag()))
	if err != nil {
		t.Fatal(err)
	}
	utc("Venues.Create", v.CreatedAt, v.UpdatedAt)
	v, err = venues.Get(ctx, w.orgID, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	utc("Venues.Get", v.CreatedAt, v.UpdatedAt)
	page, err := venues.List(ctx, w.orgID, VenueQuery{Q: "Times Hall", Limit: 5})
	if err != nil || len(page.Venues) == 0 {
		t.Fatalf("Venues.List = %+v, %v", page, err)
	}
	utc("Venues.List", page.Venues[0].CreatedAt, page.Venues[0].UpdatedAt)

	if _, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, smallLayout("Times")); err != nil {
		t.Fatal(err)
	}
	ls, err := w.layouts.ListForVenue(ctx, w.orgID, w.venueID)
	if err != nil || len(ls) == 0 {
		t.Fatalf("Layouts.ListForVenue = %v, %v", ls, err)
	}
	utc("Layouts.ListForVenue", ls[0].CreatedAt, ls[0].UpdatedAt)
}
