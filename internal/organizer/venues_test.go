package organizer

import (
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

func strp(s string) *string { return &s }

// city inserts a city of its own.
func city(t *testing.T, conn Conn) int64 {
	t.Helper()
	return insertID(t, conn, `INSERT INTO cities (city_name, country) VALUES ($1, 'Testland') RETURNING city_id`, "City "+tag())
}

func venueInput(cityID int64, name string) VenueInput {
	return VenueInput{Name: name, CityID: cityID, Address: "1 Test Road"}
}

// detailsOf returns an error's details, or nil.
func detailsOf(err error) map[string]any {
	if e, ok := apperr.As(err); ok {
		return e.Details
	}
	return nil
}

func TestCreateVenue(t *testing.T) {
	tx := testTx(t)
	orgA, orgB := org(t, tx), org(t, tx)
	userA, _ := user(t, tx, "a")
	userB, _ := user(t, tx, "b")
	cityID := city(t, tx)
	venues := NewVenues(NewRepository(tx))

	v, err := venues.Create(ctx, orgA, userA, VenueInput{Name: "Grand Hall", CityID: cityID, Address: "1 Main St",
		PostalCode: strp("12345"), Capacity: intp(5000), Website: strp("https://grandhall.example/")})
	if err != nil {
		t.Fatal(err)
	}
	if v.ID == 0 || v.Name != "Grand Hall" || v.City.ID != cityID || v.Address != "1 Main St" ||
		*v.PostalCode != "12345" || *v.Capacity != 5000 || *v.Website != "https://grandhall.example/" || !v.Editable {
		t.Errorf("created venue = %+v", v)
	}
	// Another organization sees it, not editable.
	if got, err := venues.Get(ctx, orgB, v.ID); err != nil || got.Editable {
		t.Errorf("another organization's view: editable = %v, err = %v", got.Editable, err)
	}

	// The same place, by another organization, in other case and spaces
	// (the handler trims; the index ignores case): 409 with its ID.
	_, err = venues.Create(ctx, orgB, userB, venueInput(cityID, "GRAND hall"))
	if code(err) != "venue_exists" || detailsOf(err)["venue_id"] != v.ID {
		t.Errorf("the same venue again: err = %v, details %v; want venue_exists with %d", err, detailsOf(err), v.ID)
	}
	// The same name in another city is another place.
	if _, err := venues.Create(ctx, orgB, userB, venueInput(city(t, tx), "Grand Hall")); err != nil {
		t.Errorf("the same name in another city: %v", err)
	}
	// An unknown city.
	if _, err := venues.Create(ctx, orgA, userA, venueInput(1<<62, "Nowhere Hall")); code(err) != "city_not_found" {
		t.Errorf("unknown city: err = %v, want city_not_found", err)
	}

	// A control character (a NUL byte would be a Postgres error, a 500).
	_, err = venues.Create(ctx, orgA, userA, VenueInput{Name: "Grand\x00Hall", CityID: cityID, Address: "1\nMain St"})
	if f := fieldsOf(t, err); !strings.Contains(f["name"], "control characters") || !strings.Contains(f["address"], "control characters") {
		t.Errorf("control characters: fields = %v", f)
	}

	// Every field problem in one answer.
	_, err = venues.Create(ctx, orgA, userA, VenueInput{Name: strings.Repeat("n", 201), CityID: cityID, Address: "",
		PostalCode: strp(strings.Repeat("1", 21)), Capacity: intp(0), Website: strp("ftp://files.example")})
	fields := fieldsOf(t, err)
	for _, f := range []string{"name", "address", "postal_code", "capacity", "website"} {
		if fields[f] == "" {
			t.Errorf("fields = %v, want a problem with %s", fields, f)
		}
	}
}

func TestCheckWebsite(t *testing.T) {
	for _, ok := range []string{"http://a.example", "https://a.example/path?x=1"} {
		if msg := checkWebsite(ok); msg != "" {
			t.Errorf("%q refused: %s", ok, msg)
		}
	}
	for _, bad := range []string{"ftp://a.example", "a.example", "https://", "javascript:alert(1)", "https://user:pw@a.example",
		"https://" + strings.Repeat("a", 500) + ".example"} {
		if checkWebsite(bad) == "" {
			t.Errorf("%q accepted; want refused", bad)
		}
	}
}

func TestUpdateVenue(t *testing.T) {
	tx := testTx(t)
	orgA, orgB := org(t, tx), org(t, tx)
	userA, _ := user(t, tx, "a")
	userB, _ := user(t, tx, "b")
	cityID := city(t, tx)
	venues := NewVenues(NewRepository(tx))
	v, err := venues.Create(ctx, orgA, userA, VenueInput{Name: "Arena One", CityID: cityID, Address: "1 Road",
		PostalCode: strp("111"), Website: strp("https://one.example")})
	if err != nil {
		t.Fatal(err)
	}
	other, err := venues.Create(ctx, orgA, userA, venueInput(cityID, "Arena Two"))
	if err != nil {
		t.Fatal(err)
	}

	// A change: the name, the capacity set, the postal code cleared, the
	// website kept.
	got, err := venues.Update(ctx, orgA, userA, v.ID, VenuePatch{Name: strp("Arena Uno"), Capacity: intp(900), ClearPostalCode: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Arena Uno" || got.PostalCode != nil || got.Capacity == nil || *got.Capacity != 900 ||
		got.Website == nil || *got.Website != "https://one.example" || got.Address != "1 Road" {
		t.Errorf("updated venue = %+v", got)
	}

	// Another organization can't change it, and nothing changes.
	if _, err := venues.Update(ctx, orgB, userB, v.ID, VenuePatch{Name: strp("Mine")}); code(err) != "venue_not_editable" {
		t.Errorf("another organization's change: err = %v, want venue_not_editable", err)
	}
	// Nor anyone a venue no organization created (the seed's).
	seeded := insertID(t, tx, `INSERT INTO venues (venue_name, city_id) VALUES ($1, $2) RETURNING venue_id`, "Old Place "+tag(), cityID)
	if _, err := venues.Update(ctx, orgA, userA, seeded, VenuePatch{Name: strp("Mine")}); code(err) != "venue_not_editable" {
		t.Errorf("a venue no organization created: err = %v, want venue_not_editable", err)
	}
	// A rename onto another venue of the city: 409 with its ID.
	_, err = venues.Update(ctx, orgA, userA, v.ID, VenuePatch{Name: strp("arena two")})
	if code(err) != "venue_exists" || detailsOf(err)["venue_id"] != other.ID {
		t.Errorf("rename onto another venue: err = %v, details %v", err, detailsOf(err))
	}
	// The transaction survived the refusal (savepoint): the venue is as before.
	if got, err := venues.Get(ctx, orgA, v.ID); err != nil || got.Name != "Arena Uno" {
		t.Errorf("after the refused rename: %+v, %v", got, err)
	}
	// An unknown city, an unknown venue, a bad field.
	if _, err := venues.Update(ctx, orgA, userA, v.ID, VenuePatch{CityID: func() *int64 { n := int64(1 << 62); return &n }()}); code(err) != "city_not_found" {
		t.Errorf("unknown city: err = %v", err)
	}
	if _, err := venues.Update(ctx, orgA, userA, 1<<62, VenuePatch{Name: strp("x")}); code(err) != "venue_not_found" {
		t.Errorf("unknown venue: err = %v", err)
	}
	if _, err := venues.Update(ctx, orgA, userA, v.ID, VenuePatch{Website: strp("nope")}); fieldsOf(t, err)["website"] == "" {
		t.Errorf("bad website accepted")
	}
}

func TestListVenues(t *testing.T) {
	tx := testTx(t)
	orgA, orgB := org(t, tx), org(t, tx)
	userA, _ := user(t, tx, "a")
	cityID := city(t, tx)
	venues := NewVenues(NewRepository(tx))
	// Names chosen so the order ignores case: alpha, Beta, gamma, 50% Hall.
	want := []string{"50% Hall", "alpha", "Beta", "gamma"}
	ids := map[string]int64{}
	for _, name := range []string{"gamma", "Beta", "alpha", "50% Hall"} {
		v, err := venues.Create(ctx, orgA, userA, venueInput(cityID, name))
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = v.ID
	}

	// Every page size walks the same order, with no empty last page.
	for limit := 1; limit <= 5; limit++ {
		var got []string
		var cursor *venueCursor
		pages := 0
		for {
			page, err := venues.List(ctx, orgB, VenueQuery{CityID: cityID, Limit: limit, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			pages++
			for _, v := range page.Venues {
				got = append(got, v.Name)
				if v.Editable {
					t.Errorf("organization B sees %s as editable", v.Name)
				}
			}
			if page.NextCursor == "" {
				break
			}
			if cursor, err = decodeVenueCursor(page.NextCursor); err != nil {
				t.Fatal(err)
			}
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("limit %d: %v, want %v", limit, got, want)
		}
		if wantPages := (len(want) + limit - 1) / limit; pages != wantPages {
			t.Errorf("limit %d: %d pages, want %d", limit, pages, wantPages)
		}
	}

	// q matches a part of the name, ignoring case, and its % is a percent sign.
	page, err := venues.List(ctx, orgA, VenueQuery{CityID: cityID, Q: "%", Limit: 10})
	if err != nil || len(page.Venues) != 1 || page.Venues[0].ID != ids["50% Hall"] || !page.Venues[0].Editable {
		t.Errorf("q=%%: %+v, %v", page.Venues, err)
	}
	page, err = venues.List(ctx, orgA, VenueQuery{CityID: cityID, Q: "ET", Limit: 10})
	if err != nil || len(page.Venues) != 1 || page.Venues[0].Name != "Beta" {
		t.Errorf("q=ET: %+v, %v", page.Venues, err)
	}
	page, err = venues.List(ctx, orgA, VenueQuery{CityID: cityID, Q: "_", Limit: 10})
	if err != nil || len(page.Venues) != 0 {
		t.Errorf("q=_ (a literal underscore): %+v, %v", page.Venues, err)
	}
}

func TestVenueCursor(t *testing.T) {
	c := venueCursor{Key: "grand hall", ID: 7}
	got, err := decodeVenueCursor(c.encode())
	if err != nil || *got != c {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	for _, bad := range []string{"", "!!!", venueCursor{Key: "x", ID: 0}.encode(), strings.Repeat("A", maxVenueCursorLen+1),
		venueCursor{Key: "a\x00b", ID: 1}.encode(), venueCursor{Key: "a\u0085b", ID: 1}.encode(), // a NUL, a C1 control
		"eyJrIjoieCIsImkiOjEsInoiOjF9"} { // {"k":"x","i":1,"z":1}
		if _, err := decodeVenueCursor(bad); err == nil {
			t.Errorf("cursor %q accepted", bad)
		}
	}
}

// Two organizations creating the same venue at the same moment: one makes
// it, the other gets 409 venue_exists with its ID (V1). The second insert
// waits for the first (ON CONFLICT), so the answer never depends on luck.
func TestCreatingTheSameVenueAtOnce(t *testing.T) {
	pool := testPool(t)
	orgA, orgB := org(t, pool), org(t, pool)
	userB, _ := user(t, pool, "b")
	cityID := city(t, pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM venues WHERE city_id = $1`, cityID)
		_, _ = pool.Exec(ctx, `DELETE FROM cities WHERE city_id = $1`, cityID)
		_, _ = pool.Exec(ctx, `DELETE FROM organizations WHERE org_id IN ($1, $2)`, orgA, orgB)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE user_id = $1`, userB)
	})

	// Organization A's insert, not committed yet.
	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback(ctx) }()
	firstID := insertID(t, first, `INSERT INTO venues (venue_name, city_id, created_by_org) VALUES ('Twin Hall', $1, $2) RETURNING venue_id`, cityID, orgA)

	done := make(chan error, 1)
	go func() {
		_, err := NewVenues(NewRepository(pool)).Create(ctx, orgB, userB, venueInput(cityID, "twin hall"))
		done <- err
	}()
	waitForLockWait(t, pool, "%INSERT%INTO%venues%", done)
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	err = <-done
	if code(err) != "venue_exists" || detailsOf(err)["venue_id"] != firstID {
		t.Errorf("the racing create: err = %v, details %v; want venue_exists with %d", err, detailsOf(err), firstID)
	}
}

// waitForLockWait waits until a query matching pattern waits on a lock;
// it fails the test if done reports first or nothing waits within 5 s.
func waitForLockWait(t *testing.T, conn Conn, pattern string, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE $1 AND query NOT LIKE '%pg_stat_activity%'`, pattern).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("the request finished (err = %v) instead of waiting on the lock", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing waited on the lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
