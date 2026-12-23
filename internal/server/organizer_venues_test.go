package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/organizer"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// Venues and layouts through the whole router (step 6, build step 2):
// viewers read, managers write; creating and replacing a layout share one
// per-user bucket (RATE_LIMIT_LAYOUTS); a new layout is the organizer's to
// read and 404 on the public route until a published event uses it.
func TestOrganizerVenueAndLayoutRoutes(t *testing.T) {
	const origin = "http://localhost:5173"
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{origin}
	deps.RateLimit.Layouts = ratelimit.Rule{Name: "layouts", Limit: 2, Per: time.Minute}
	service, tx := withDB(t, &deps)
	catalogRepo := catalog.NewRepository(tx)
	deps.Catalog = catalog.NewHandler(catalog.NewService(catalog.Sources{Events: noEvents{}, Layouts: catalogRepo, Sales: noEvents{}}, time.Now))
	deps.Venues = organizer.NewVenuesHandler(organizer.NewVenues(organizer.NewRepository(tx)))
	deps.Layouts = organizer.NewLayoutsHandler(organizer.NewLayouts(organizer.NewRepository(tx), catalogRepo, nil))
	h := New(deps)

	manager, viewer := signUp(t, service), signUp(t, service)
	orgID := insertOrg(t, tx)
	addRole(t, tx, orgID, manager.User.ID, auth.RoleManager)
	addRole(t, tx, orgID, viewer.User.ID, auth.RoleViewer)
	var cityID int64
	if err := tx.QueryRow(context.Background(), `INSERT INTO cities (city_name, country) VALUES ('Router City ' || clock_timestamp(), 'Testland') RETURNING city_id`).Scan(&cityID); err != nil {
		t.Fatal(err)
	}

	send := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if token != "" {
			req.AddCookie(&http.Cookie{Name: auth.OrgSessionCookie, Value: token})
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	login := func(email string) string {
		t.Helper()
		rec := send(http.MethodPost, "/api/v1/organizer/auth/login", "", `{"email":"`+email+`","password":"correct horse battery staple"}`)
		for _, c := range rec.Result().Cookies() {
			if c.Name == auth.OrgSessionCookie && c.Value != "" {
				return c.Value
			}
		}
		t.Fatalf("login: status %d, body %s", rec.Code, rec.Body)
		return ""
	}
	managerToken, viewerToken := login(manager.User.Email), login(viewer.User.Email)
	city := strconv.FormatInt(cityID, 10)
	venueBody := `{"name":"Router Hall","city_id":` + city + `,"address":"1 Road","website":"https://hall.example"}`

	// A viewer reads but can't write; without a session, 401.
	if rec := send(http.MethodPost, "/api/v1/organizer/venues", viewerToken, venueBody); rec.Code != http.StatusForbidden {
		t.Errorf("viewer creates a venue: %d %s, want 403", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/venues", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no session: %d, want 401", rec.Code)
	}
	rec := send(http.MethodPost, "/api/v1/organizer/venues", managerToken, venueBody)
	var created struct {
		Venue struct {
			ID       int64 `json:"venue_id"`
			Editable bool
		}
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || !created.Venue.Editable {
		t.Fatalf("manager creates a venue: %d %s", rec.Code, rec.Body)
	}
	venue := strconv.FormatInt(created.Venue.ID, 10)
	// The same place again (other case, outer spaces): 409 with its ID.
	rec = send(http.MethodPost, "/api/v1/organizer/venues", managerToken, `{"name":"  router HALL ","city_id":`+city+`,"address":"2 Road"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"venue_id":`+venue) {
		t.Errorf("the same venue again: %d %s", rec.Code, rec.Body)
	}
	// Listing: the viewer finds it by city; bad parameters are refused.
	rec = send(http.MethodGet, "/api/v1/organizer/venues?city_id="+city+"&q=router", viewerToken, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"venue_id":`+venue) || !strings.Contains(rec.Body.String(), `"next_cursor":null`) {
		t.Errorf("list: %d %s", rec.Code, rec.Body)
	}
	for _, q := range []string{"?sort=name", "?limit=0", "?limit=101", "?city_id=x", "?q=", "?q=a%00b", "?q=%ff", "?cursor=nope", "?limit=1&limit=2"} {
		if rec := send(http.MethodGet, "/api/v1/organizer/venues"+q, viewerToken, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("list%s: %d %s, want 400", q, rec.Code, rec.Body)
		}
	}
	// PATCH: null clears an optional field, and is refused for a required one.
	if rec := send(http.MethodPatch, "/api/v1/organizer/venues/"+venue, managerToken, `{"website":null}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"website":null`) {
		t.Errorf("clear the website: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/venues/"+venue, managerToken, `{"name":null}`); rec.Code != http.StatusBadRequest {
		t.Errorf("null name: %d %s, want 400", rec.Code, rec.Body)
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/venues/"+venue, managerToken, `{}`); rec.Code != http.StatusBadRequest {
		t.Errorf("empty patch: %d %s, want 400", rec.Code, rec.Body)
	}

	// A layout: created, read by the organizer, hidden from fans.
	layoutBody := `{"name":"Main","image_path":"layouts/main.png","sections":[{"name":"Floor","rows":[{"row":"A","from":1,"to":20,"rating":3}]}]}`
	rec = send(http.MethodPost, "/api/v1/organizer/venues/"+venue+"/layouts", managerToken, layoutBody)
	var layout struct {
		Layout struct {
			ID       int64 `json:"layout_id"`
			Sections []struct{ Rows []struct{ Seats []any } }
		}
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &layout) != nil || len(layout.Layout.Sections) != 1 ||
		len(layout.Layout.Sections[0].Rows[0].Seats) != 20 {
		t.Fatalf("create a layout: %d %s", rec.Code, rec.Body)
	}
	lid := strconv.FormatInt(layout.Layout.ID, 10)
	if rec := send(http.MethodGet, "/api/v1/organizer/layouts/"+lid, viewerToken, ""); rec.Code != http.StatusOK {
		t.Errorf("viewer reads the layout: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/layouts/"+lid, "", ""); rec.Code != http.StatusNotFound {
		t.Errorf("the public route, no event uses it: %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/venues/"+venue+"/layouts", viewerToken, ""); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"seat_count":20`) {
		t.Errorf("the venue's layouts: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/layouts/"+lid, viewerToken, `{"name":"X"}`); rec.Code != http.StatusForbidden {
		t.Errorf("viewer renames: %d, want 403", rec.Code)
	}
	// Creating and replacing share one bucket (limit 2 here): the replace
	// is the second, the next create the third → 429.
	if rec := send(http.MethodPut, "/api/v1/organizer/layouts/"+lid+"/sections", managerToken, `{"sections":[{"name":"Pit","seats":[{"row":"A","number":"1"}]}]}`); rec.Code != http.StatusOK {
		t.Errorf("replace the sections: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodPost, "/api/v1/organizer/venues/"+venue+"/layouts", managerToken, layoutBody); rec.Code != http.StatusTooManyRequests {
		t.Errorf("a third layout write in a minute: %d %s, want 429", rec.Code, rec.Body)
	}
	// Renaming and deleting aren't limited.
	if rec := send(http.MethodPatch, "/api/v1/organizer/layouts/"+lid, managerToken, `{"name":"Renamed"}`); rec.Code != http.StatusOK {
		t.Errorf("rename: %d %s", rec.Code, rec.Body)
	}
	// A published event using it: the public route answers 200 with the
	// seats; the delete is refused while the event exists.
	var eventID int64
	if err := tx.QueryRow(context.Background(), `WITH c AS (INSERT INTO categories (category_name) VALUES ('Router Cat ' || clock_timestamp()) RETURNING category_id),
		s AS (INSERT INTO subcategories (category_id, subcategory_name) SELECT category_id, 'Router Sub' FROM c RETURNING subcategory_id)
		INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, event_status, ticket_limit, starts_at, ends_at)
		SELECT $1, $2, $3, subcategory_id, 'Router Event', 'published', 4, now() + interval '1 day', now() + interval '2 days' FROM s
		RETURNING event_id`, orgID, created.Venue.ID, layout.Layout.ID).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	if rec := send(http.MethodGet, "/api/v1/layouts/"+lid, "", ""); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"name":"Renamed"`) || !strings.Contains(rec.Body.String(), `"Pit"`) {
		t.Errorf("the public route, a published event uses it: %d %s, want 200 with its seats", rec.Code, rec.Body)
	}
	if rec := send(http.MethodDelete, "/api/v1/organizer/layouts/"+lid, managerToken, ""); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "layout_in_use") {
		t.Errorf("delete while an event uses it: %d %s, want 409 layout_in_use", rec.Code, rec.Body)
	}
	if _, err := tx.Exec(context.Background(), `DELETE FROM events WHERE event_id = $1`, eventID); err != nil {
		t.Fatal(err)
	}
	if rec := send(http.MethodDelete, "/api/v1/organizer/layouts/"+lid, managerToken, ""); rec.Code != http.StatusNoContent {
		t.Errorf("delete: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/layouts/"+lid, managerToken, ""); rec.Code != http.StatusNotFound {
		t.Errorf("after the delete: %d, want 404", rec.Code)
	}
}
