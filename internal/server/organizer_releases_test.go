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

// Releases and seat assignment through the whole router (step 6, build
// step 4): viewers read without presale codes, managers write; the
// assignment's body may carry 20,000 seat IDs.
func TestOrganizerReleaseRoutes(t *testing.T) {
	const origin = "http://localhost:5173"
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{origin}
	service, tx := withDB(t, &deps)
	deps.Events = organizer.NewEventsHandler(organizer.NewEvents(organizer.NewRepository(tx), nil, time.Now))
	deps.Lookups = organizer.NewLookupsHandler(organizer.NewLookups(organizer.NewRepository(tx)))
	deps.Releases = organizer.NewReleasesHandler(organizer.NewReleases(organizer.NewRepository(tx), nil, nil))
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

	var eventID int64
	if err := tx.QueryRow(context.Background(), `INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, starts_at, ends_at, ticket_limit)
		SELECT $1, venue_id, layout_id, $2, 'Release Night', now() + interval '3 days', now() + interval '3 days 3 hours', 4
		FROM layouts WHERE layout_id = $3 RETURNING event_id`, orgID, subID, layoutID).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	var seatID int64
	if err := tx.QueryRow(context.Background(), `WITH s AS (INSERT INTO sections (layout_id, section_name) VALUES ($1, 'Floor') RETURNING section_id)
		INSERT INTO seats (section_id, row_label, seat_number) SELECT section_id, 'A', '1' FROM s RETURNING seat_id`, layoutID).Scan(&seatID); err != nil {
		t.Fatal(err)
	}
	ev := strconv.FormatInt(eventID, 10)

	if rec := send(http.MethodPost, "/api/v1/organizer/events/"+ev+"/releases", viewerToken, `{"name":"Floor","price_cents":5000}`); rec.Code != http.StatusForbidden {
		t.Errorf("viewer creates a release: %d, want 403", rec.Code)
	}
	rec := send(http.MethodPost, "/api/v1/organizer/events/"+ev+"/releases", managerToken, `{"name":" Floor ","price_cents":5000}`)
	var created struct {
		Release struct {
			ID         int64  `json:"release_id"`
			Name       string `json:"name"`
			Type       string `json:"type"`
			PriceCents int64  `json:"price_cents"`
			Currency   string `json:"currency"`
		}
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.Release.Name != "Floor" ||
		created.Release.Type != "standard" || created.Release.PriceCents != 5000 || created.Release.Currency != "USD" {
		t.Fatalf("manager creates a release: %d %s", rec.Code, rec.Body)
	}
	rel := strconv.FormatInt(created.Release.ID, 10)
	// type absent is standard (above); "" and null are refused, like PATCH.
	for _, body := range []string{`{"name":"Empty","type":"","price_cents":5000}`, `{"name":"Null","type":null,"price_cents":5000}`} {
		if rec := send(http.MethodPost, "/api/v1/organizer/events/"+ev+"/releases", managerToken, body); rec.Code != http.StatusBadRequest ||
			!strings.Contains(rec.Body.String(), `"type"`) {
			t.Errorf("create with %s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if rec := send(http.MethodPost, "/api/v1/organizer/events/"+ev+"/releases", managerToken, `{"name":"X"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "price_cents") {
		t.Errorf("no price: %d %s", rec.Code, rec.Body)
	}

	// per_fan_limit (6.2, F1): a value, then null clears it (a PATCH with
	// only that null is a change, not "changes nothing").
	for _, step := range []struct{ body, want string }{ // in order: set, then clear
		{`{"per_fan_limit":2}`, `"per_fan_limit":2`},
		{`{"per_fan_limit":null}`, `"per_fan_limit":null`},
	} {
		if rec := send(http.MethodPatch, "/api/v1/organizer/releases/"+rel, managerToken, step.body); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), step.want) {
			t.Errorf("PATCH %s: %d %s", step.body, rec.Code, rec.Body)
		}
	}
	// On create: a value is shown; 0 and a fraction are 400s.
	rec = send(http.MethodPost, "/api/v1/organizer/events/"+ev+"/releases", managerToken, `{"name":"Limited","price_cents":5000,"per_fan_limit":2}`)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"per_fan_limit":2`) {
		t.Errorf("create with per_fan_limit 2: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{`{"name":"Zero","price_cents":5000,"per_fan_limit":0}`, `{"name":"Half","price_cents":5000,"per_fan_limit":2.5}`} {
		if rec := send(http.MethodPost, "/api/v1/organizer/events/"+ev+"/releases", managerToken, body); rec.Code != http.StatusBadRequest {
			t.Errorf("create with %s: %d %s, want 400", body, rec.Code, rec.Body)
		}
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/releases/"+rel, managerToken, `{"per_fan_limit":5}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ticket limit (4)") {
		t.Errorf("PATCH above ticket_limit: %d %s", rec.Code, rec.Body)
	}

	// A presale window: the manager sees its code, the viewer doesn't.
	if _, err := tx.Exec(context.Background(), `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
		VALUES ($1, $2, now(), now() + interval '1 day', 'SECRET')`, created.Release.ID, eventID); err != nil {
		t.Fatal(err)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/releases/"+rel, managerToken, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"presale_code":"SECRET"`) {
		t.Errorf("manager reads: %d %s", rec.Code, rec.Body)
	}
	for _, path := range []string{"/api/v1/organizer/releases/" + rel, "/api/v1/organizer/events/" + ev + "/releases"} {
		rec := send(http.MethodGet, path, viewerToken, "")
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "SECRET") || !strings.Contains(rec.Body.String(), `"presale":true,"presale_code":null`) {
			t.Errorf("viewer reads %s: %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/events/"+ev+"/releases?x=1", viewerToken, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("list with a parameter: %d, want 400", rec.Code)
	}

	// PATCH: null and empty bodies refused; the viewer can't.
	for _, b := range []string{`{"name":null}`, `{}`, `{"price_cents":"5"}`} {
		if rec := send(http.MethodPatch, "/api/v1/organizer/releases/"+rel, managerToken, b); rec.Code != http.StatusBadRequest {
			t.Errorf("patch %s: %d %s, want 400", b, rec.Code, rec.Body)
		}
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/releases/"+rel, viewerToken, `{"name":"X"}`); rec.Code != http.StatusForbidden {
		t.Errorf("viewer patches: %d, want 403", rec.Code)
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/releases/"+rel, managerToken, `{"price_cents":7500,"type":"vip"}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"price_cents":7500`) || !strings.Contains(rec.Body.String(), `"type":"vip"`) {
		t.Errorf("patch: %d %s", rec.Code, rec.Body)
	}

	// Assignment: counts; a body of 20,000 seat IDs gets through the body
	// limit (and is refused by the service: they aren't the layout's);
	// one over the limit doesn't.
	if rec := send(http.MethodPost, "/api/v1/organizer/releases/"+rel+"/tickets", viewerToken, `{"seat_ids":[1]}`); rec.Code != http.StatusForbidden {
		t.Errorf("viewer assigns: %d, want 403", rec.Code)
	}
	if rec := send(http.MethodPost, "/api/v1/organizer/releases/"+rel+"/tickets", managerToken, `{"seat_ids":[`+strconv.FormatInt(seatID, 10)+`]}`); rec.Code != http.StatusOK ||
		rec.Body.String() != `{"tickets":{"created":1,"moved":0,"unchanged":0}}`+"\n" {
		t.Errorf("assign: %d %q", rec.Code, rec.Body)
	}
	ids := make([]string, 20_000)
	for i := range ids {
		ids[i] = strconv.FormatInt(1_000_000_000_000_000_000+int64(i), 10) // 19 digits each
	}
	big := `{"seat_ids":[` + strings.Join(ids, ",") + `]}`
	if rec := send(http.MethodPost, "/api/v1/organizer/releases/"+rel+"/tickets", managerToken, big); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "seat_not_found") {
		t.Errorf("20,000 seat IDs (%d bytes): %d %.200s", len(big), rec.Code, rec.Body)
	}
	if organizer.MaxAssignmentBody != 512<<10 {
		t.Errorf("MaxAssignmentBody = %d, want 512 KiB (6.7)", organizer.MaxAssignmentBody)
	}
	// Exactly at the limit (padded with spaces, valid JSON) gets through;
	// one byte over is refused.
	padded := func(size int) string {
		head, tail := `{"seat_ids":[1]`, `}`
		return head + strings.Repeat(" ", size-len(head)-len(tail)) + tail
	}
	if body := padded(organizer.MaxAssignmentBody); len(body) != organizer.MaxAssignmentBody {
		t.Fatalf("padded body is %d bytes", len(body))
	}
	if rec := send(http.MethodPost, "/api/v1/organizer/releases/"+rel+"/tickets", managerToken, padded(organizer.MaxAssignmentBody)); rec.Code != http.StatusNotFound {
		t.Errorf("exactly at the body limit: %d %.200s, want the service's 404 (seat 1 isn't the layout's)", rec.Code, rec.Body)
	}
	if rec := send(http.MethodPost, "/api/v1/organizer/releases/"+rel+"/tickets", managerToken, padded(organizer.MaxAssignmentBody+1)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "body_too_large") {
		t.Errorf("one byte over the body limit: %d %.200s", rec.Code, rec.Body)
	}

	// Windows (6.8, 5a): managers add and delete; viewers can't, and see
	// the code hidden.
	winBody := `{"starts_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `","ends_at":"` +
		time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339) + `","presale_code":" fans-1 "}`
	if rec := send(http.MethodPost, "/api/v1/organizer/releases/"+rel+"/windows", viewerToken, winBody); rec.Code != http.StatusForbidden {
		t.Errorf("viewer adds a window: %d, want 403", rec.Code)
	}
	rec = send(http.MethodPost, "/api/v1/organizer/releases/"+rel+"/windows", managerToken, winBody)
	var win struct {
		Window struct {
			ID          int64   `json:"window_id"`
			PresaleCode *string `json:"presale_code"`
		}
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &win) != nil || win.Window.PresaleCode == nil || *win.Window.PresaleCode != "FANS-1" {
		t.Fatalf("manager adds a window: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/releases/"+rel, viewerToken, ""); rec.Code != http.StatusOK ||
		strings.Contains(rec.Body.String(), "FANS-1") || !strings.Contains(rec.Body.String(), `"presale":true`) {
		t.Errorf("viewer reads the window: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodPost, "/api/v1/organizer/releases/"+rel+"/windows", managerToken, `{"starts_at":"2030-01-01T00:00:00Z"}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), `"ends_at"`) {
		t.Errorf("a window without ends_at: %d %s", rec.Code, rec.Body)
	}
	winID := strconv.FormatInt(win.Window.ID, 10)
	if rec := send(http.MethodDelete, "/api/v1/organizer/windows/"+winID, viewerToken, ""); rec.Code != http.StatusForbidden {
		t.Errorf("viewer deletes a window: %d, want 403", rec.Code)
	}
	if rec := send(http.MethodDelete, "/api/v1/organizer/windows/"+winID, managerToken, ""); rec.Code != http.StatusNoContent {
		t.Errorf("delete a window: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodDelete, "/api/v1/organizer/windows/"+winID, managerToken, ""); rec.Code != http.StatusNotFound ||
		!strings.Contains(rec.Body.String(), "window_not_found") {
		t.Errorf("delete it again: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodDelete, "/api/v1/organizer/windows/x", managerToken, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("a bad window ID: %d, want 400", rec.Code)
	}

	// Publish and unpublish (6.8, 5b): managers only; the release's ticket
	// and an open window make the event publishable; nothing sold, so the
	// unpublish makes it a draft again.
	if _, err := tx.Exec(context.Background(), `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at) VALUES ($1, $2, now(), now() + interval '1 day')`,
		created.Release.ID, eventID); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"publish", "unpublish"} {
		if rec := send(http.MethodPost, "/api/v1/organizer/events/"+ev+"/"+action, viewerToken, ""); rec.Code != http.StatusForbidden {
			t.Errorf("viewer %ss: %d, want 403", action, rec.Code)
		}
	}
	for _, step := range []struct{ action, status string }{{"publish", "published"}, {"publish", "published"}, {"unpublish", "draft"}, {"unpublish", "draft"}} {
		rec := send(http.MethodPost, "/api/v1/organizer/events/"+ev+"/"+step.action, managerToken, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"`+step.status+`"`) {
			t.Errorf("manager %ss: %d %s, want 200 %s", step.action, rec.Code, rec.Body, step.status)
		}
	}
	if rec := send(http.MethodPost, "/api/v1/organizer/events/x/publish", managerToken, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("publish a bad event ID: %d, want 400", rec.Code)
	}

	// DELETE: 204 (its available ticket goes with it), then 404.
	if rec := send(http.MethodDelete, "/api/v1/organizer/releases/"+rel, viewerToken, ""); rec.Code != http.StatusForbidden {
		t.Errorf("viewer deletes: %d, want 403", rec.Code)
	}
	if rec := send(http.MethodDelete, "/api/v1/organizer/releases/"+rel, managerToken, ""); rec.Code != http.StatusNoContent {
		t.Errorf("delete: %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/releases/"+rel, managerToken, ""); rec.Code != http.StatusNotFound {
		t.Errorf("after the delete: %d, want 404", rec.Code)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/releases/abc", managerToken, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("a bad ID: %d, want 400", rec.Code)
	}
}
