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
	"github.com/bigmohyy/ticketsmaster-clone/internal/organizer"
)

// Events and the pickers through the whole router (step 6, build step 3):
// viewers read, managers write; the list's parameters are strict.
func TestOrganizerEventRoutes(t *testing.T) {
	const origin = "http://localhost:5173"
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{origin}
	service, tx := withDB(t, &deps)
	deps.Events = organizer.NewEventsHandler(organizer.NewEvents(organizer.NewRepository(tx), nil, time.Now))
	deps.Lookups = organizer.NewLookupsHandler(organizer.NewLookups(organizer.NewRepository(tx)))
	h := New(deps)

	manager, viewer := signUp(t, service), signUp(t, service)
	orgID := insertOrg(t, tx)
	addRole(t, tx, orgID, manager.User.ID, auth.RoleManager)
	addRole(t, tx, orgID, viewer.User.ID, auth.RoleViewer)
	var layoutID, subID int64
	if err := tx.QueryRow(context.Background(), `WITH c AS (INSERT INTO cities (city_name, country) VALUES ('Event City ' || clock_timestamp(), 'Testland') RETURNING city_id),
		v AS (INSERT INTO venues (venue_name, city_id) SELECT 'Event Hall', city_id FROM c RETURNING venue_id)
		INSERT INTO layouts (org_id, venue_id, layout_name, image_path) SELECT $1, venue_id, 'Main', 'x.png' FROM v RETURNING layout_id`, orgID).Scan(&layoutID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(context.Background(), `WITH c AS (INSERT INTO categories (category_name) VALUES ('Event Cat ' || clock_timestamp()) RETURNING category_id)
		INSERT INTO subcategories (category_id, subcategory_name) SELECT category_id, 'Event Sub' FROM c RETURNING subcategory_id`).Scan(&subID); err != nil {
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

	start := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second)
	body := `{"name":" Router Night ","layout_id":` + strconv.FormatInt(layoutID, 10) + `,"subcategory_id":` + strconv.FormatInt(subID, 10) +
		`,"starts_at":"` + start.Format(time.RFC3339) + `","ends_at":"` + start.Add(3*time.Hour).Format(time.RFC3339) + `","ticket_limit":4}`

	if rec := send(http.MethodPost, "/api/v1/organizer/events", viewerToken, body); rec.Code != http.StatusForbidden {
		t.Errorf("viewer creates an event: %d %s, want 403", rec.Code, rec.Body)
	}
	rec := send(http.MethodPost, "/api/v1/organizer/events", managerToken, body)
	var created struct {
		Event struct {
			ID      int64           `json:"event_id"`
			Name    string          `json:"name"`
			Status  string          `json:"status"`
			Artists json.RawMessage `json:"artists"`
		}
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.Event.Name != "Router Night" ||
		created.Event.Status != "draft" || string(created.Event.Artists) != "[]" {
		t.Fatalf("manager creates an event: %d %s", rec.Code, rec.Body)
	}
	id := strconv.FormatInt(created.Event.ID, 10)
	// Missing fields: one 400 naming them.
	if rec := send(http.MethodPost, "/api/v1/organizer/events", managerToken, `{"name":"X"}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "layout_id") || !strings.Contains(rec.Body.String(), "starts_at") {
		t.Errorf("missing fields: %d %s", rec.Code, rec.Body)
	}

	// The viewer reads it, in the list (upcoming by default) and alone.
	if rec := send(http.MethodGet, "/api/v1/organizer/events", viewerToken, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"event_id":`+id) {
		t.Errorf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/events?when=past", viewerToken, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"event_id":`+id) {
		t.Errorf("past list: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/events?status=draft&status=published&sort=-starts_at", viewerToken, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"event_id":`+id) {
		t.Errorf("repeated status: %d %s", rec.Code, rec.Body)
	}
	for _, q := range []string{"?when=soon", "?status=sold", "?status=draft&status=draft", "?sort=name", "?q=a%00b", "?limit=0", "?cursor=nope", "?when=all&when=past"} {
		if rec := send(http.MethodGet, "/api/v1/organizer/events"+q, viewerToken, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("list%s: %d %s, want 400", q, rec.Code, rec.Body)
		}
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/events/"+id, viewerToken, ""); rec.Code != http.StatusOK {
		t.Errorf("get: %d %s", rec.Code, rec.Body)
	}
	// when=past lists the latest first without a sort.
	var older, newer int64
	for i, id := range []*int64{&older, &newer} {
		if err := tx.QueryRow(context.Background(), `INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, starts_at, ends_at, ticket_limit)
			SELECT $1, venue_id, layout_id, $2, 'Past ' || $3::int, now() - make_interval(days => 10 - $3::int), now() - make_interval(days => 10 - $3::int) + interval '1 hour', 4
			FROM layouts WHERE layout_id = $4 RETURNING event_id`, orgID, subID, i, layoutID).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/events?when=past", viewerToken, ""); rec.Code != http.StatusOK ||
		strings.Index(rec.Body.String(), `"event_id":`+strconv.FormatInt(newer, 10)) < 0 ||
		strings.Index(rec.Body.String(), `"event_id":`+strconv.FormatInt(newer, 10)) > strings.Index(rec.Body.String(), `"event_id":`+strconv.FormatInt(older, 10)) {
		t.Errorf("past list, latest first: %d %s", rec.Code, rec.Body)
	}

	// PATCH: null and empty bodies refused; the viewer can't.
	for _, b := range []string{`{"name":null}`, `{"artist_ids":null}`, `{}`, `{"layout_id":0}`} {
		if rec := send(http.MethodPatch, "/api/v1/organizer/events/"+id, managerToken, b); rec.Code != http.StatusBadRequest {
			t.Errorf("patch %s: %d %s, want 400", b, rec.Code, rec.Body)
		}
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/events/"+id, viewerToken, `{"name":"X"}`); rec.Code != http.StatusForbidden {
		t.Errorf("viewer patches: %d, want 403", rec.Code)
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/events/"+id, managerToken, `{"name":" Renamed ","high_demand":true,"artist_ids":[]}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"name":"Renamed"`) || !strings.Contains(rec.Body.String(), `"high_demand":true`) {
		t.Errorf("patch: %d %s", rec.Code, rec.Body)
	}

	// The pickers, for any member.
	for _, path := range []string{"/api/v1/organizer/subcategories", "/api/v1/organizer/artists?q=a&limit=5", "/api/v1/organizer/cities?q=Event"} {
		if rec := send(http.MethodGet, path, viewerToken, ""); rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/cities?q=Event", viewerToken, ""); !strings.Contains(rec.Body.String(), `"country":"Testland"`) {
		t.Errorf("cities: %s", rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/subcategories?x=1", viewerToken, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("subcategories with a parameter: %d, want 400", rec.Code)
	}

	// DELETE the draft: 204, then 404.
	if rec := send(http.MethodDelete, "/api/v1/organizer/events/"+id, viewerToken, ""); rec.Code != http.StatusForbidden {
		t.Errorf("viewer deletes: %d, want 403", rec.Code)
	}
	if rec := send(http.MethodDelete, "/api/v1/organizer/events/"+id, managerToken, ""); rec.Code != http.StatusNoContent {
		t.Errorf("delete: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/events/"+id, managerToken, ""); rec.Code != http.StatusNotFound {
		t.Errorf("after the delete: %d, want 404", rec.Code)
	}
}
