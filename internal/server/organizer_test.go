package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/organizer"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// The organizer routes through the whole router (step 6, build step 1):
// login sets the organizer cookie (never the fan's); the organizer routes
// read only that cookie and the fan routes only theirs; the members writes
// need the owner role.
func TestOrganizerRoutesThroughTheRouter(t *testing.T) {
	const origin = "http://localhost:5173"
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{origin}
	service, tx := withDB(t, &deps)
	deps.Members = organizer.NewMembersHandler(organizer.NewMembers(organizer.NewRepository(tx), noMarker{}))
	h := New(deps)

	owner, viewer, newcomer := signUp(t, service), signUp(t, service), signUp(t, service)
	orgID := insertOrg(t, tx)
	addRole(t, tx, orgID, owner.User.ID, auth.RoleOwner)
	addRole(t, tx, orgID, viewer.User.ID, auth.RoleViewer)

	send := func(method, path, cookie, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if token != "" {
			req.AddCookie(&http.Cookie{Name: cookie, Value: token})
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	login := func(email string) string {
		t.Helper()
		rec := send(http.MethodPost, "/api/v1/organizer/auth/login", "", "",
			`{"email":"`+email+`","password":"correct horse battery staple"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("organizer login: status %d, body %s", rec.Code, rec.Body)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == auth.SessionCookie {
				t.Errorf("organizer login set the fan cookie")
			}
			if c.Name == auth.OrgSessionCookie && c.Value != "" && c.HttpOnly && c.Secure {
				return c.Value
			}
		}
		t.Fatalf("organizer login set no %s cookie", auth.OrgSessionCookie)
		return ""
	}
	ownerToken, viewerToken := login(owner.User.Email), login(viewer.User.Email)

	// GET /organizer/me with the organizer cookie: the person, organization and role.
	rec := send(http.MethodGet, "/api/v1/organizer/me", auth.OrgSessionCookie, ownerToken, "")
	var me struct {
		User         struct{ Email string }
		Organization struct {
			OrgID int64 `json:"org_id"`
		}
		Role string
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &me) != nil ||
		me.User.Email != owner.User.Email || me.Organization.OrgID != orgID || me.Role != auth.RoleOwner {
		t.Errorf("GET /organizer/me: status %d, body %s", rec.Code, rec.Body)
	}

	// A fan cookie is never read on an organizer route, even under the
	// organizer cookie's name: it fails the organizer token check.
	if rec := send(http.MethodGet, "/api/v1/organizer/me", auth.SessionCookie, owner.Token, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("organizer route with the fan cookie: status %d, want 401", rec.Code)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/me", auth.OrgSessionCookie, owner.Token, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("organizer route with a fan token in the organizer cookie: status %d, want 401", rec.Code)
	}
	// And an organizer cookie is never read on a fan route.
	if rec := send(http.MethodGet, "/api/v1/me", auth.OrgSessionCookie, ownerToken, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("fan route with the organizer cookie: status %d, want 401", rec.Code)
	}
	if rec := send(http.MethodGet, "/api/v1/me", auth.SessionCookie, ownerToken, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("fan route with an organizer token in the fan cookie: status %d, want 401", rec.Code)
	}

	// Every member can list; only an owner can add (M2).
	if rec := send(http.MethodGet, "/api/v1/organizer/members", auth.OrgSessionCookie, viewerToken, ""); rec.Code != http.StatusOK {
		t.Errorf("viewer lists members: status %d, want 200", rec.Code)
	}
	add := `{"email":"` + newcomer.User.Email + `","role":"manager"}`
	if rec := send(http.MethodPost, "/api/v1/organizer/members", auth.OrgSessionCookie, viewerToken, add); rec.Code != http.StatusForbidden {
		t.Errorf("viewer adds a member: status %d, want 403", rec.Code)
	} else {
		assertErrorCode(t, rec, "forbidden_role")
	}
	if rec := send(http.MethodPost, "/api/v1/organizer/members", auth.OrgSessionCookie, ownerToken, add); rec.Code != http.StatusCreated {
		t.Errorf("owner adds a member: status %d, body %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/members/abc", auth.OrgSessionCookie, ownerToken, `{"role":"viewer"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("PATCH with a bad user_id: status %d, want 400", rec.Code)
	}
	if rec := send(http.MethodPatch, "/api/v1/organizer/members/1", auth.OrgSessionCookie, ownerToken, `{"role":"boss"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("PATCH with an unknown role: status %d, want 400", rec.Code)
	}

	// Demoting the viewer to... the same role ends nothing; making them a
	// manager ends their session, so their cookie stops working.
	path := "/api/v1/organizer/members/" + itoa(viewer.User.ID)
	if rec := send(http.MethodPatch, path, auth.OrgSessionCookie, ownerToken, `{"role":"manager"}`); rec.Code != http.StatusOK {
		t.Fatalf("owner changes a role: status %d, body %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/me", auth.OrgSessionCookie, viewerToken, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("after the role change, the old session: status %d, want 401", rec.Code)
	}

	// Signed in again, the former viewer is a manager: the login's answer
	// shows the role, and a manager still can't add, re-role or remove
	// members (owner only, M2).
	rec = send(http.MethodPost, "/api/v1/organizer/auth/login", "", "",
		`{"email":"`+viewer.User.Email+`","password":"correct horse battery staple"}`)
	var loggedIn struct{ Role string }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &loggedIn) != nil || loggedIn.Role != auth.RoleManager {
		t.Fatalf("the manager's login: status %d, body %s; want role manager", rec.Code, rec.Body)
	}
	managerToken := login(viewer.User.Email)
	ownerPath := "/api/v1/organizer/members/" + itoa(owner.User.ID)
	for _, tt := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/organizer/members", `{"email":"` + owner.User.Email + `","role":"viewer"}`},
		{http.MethodPatch, ownerPath, `{"role":"viewer"}`},
		{http.MethodDelete, ownerPath, ""},
	} {
		rec := send(tt.method, tt.path, auth.OrgSessionCookie, managerToken, tt.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("manager %s %s: status %d, want 403", tt.method, tt.path, rec.Code)
			continue
		}
		assertErrorCode(t, rec, "forbidden_role")
	}

	// Organizer logout clears only the organizer cookie.
	rec = send(http.MethodPost, "/api/v1/organizer/auth/logout", auth.OrgSessionCookie, ownerToken, "")
	if rec.Code != http.StatusNoContent {
		t.Errorf("organizer logout: status %d, want 204", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.SessionCookie {
			t.Errorf("organizer logout touched the fan cookie")
		}
	}
	if rec := send(http.MethodGet, "/api/v1/organizer/me", auth.OrgSessionCookie, ownerToken, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("after logout: status %d, want 401", rec.Code)
	}
	// The fan session is untouched by all of this.
	if rec := send(http.MethodGet, "/api/v1/me", auth.SessionCookie, owner.Token, ""); rec.Code != http.StatusOK {
		t.Errorf("the fan session after organizer logout: status %d, want 200", rec.Code)
	}
}

func insertOrg(t *testing.T, tx pgx.Tx) int64 {
	t.Helper()
	var id int64
	if err := tx.QueryRow(context.Background(), `INSERT INTO organizations (org_name) VALUES ('Router Org ' || clock_timestamp()) RETURNING org_id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func addRole(t *testing.T, tx pgx.Tx, orgID, userID int64, role string) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), `INSERT INTO organization_members (org_id, user_id, member_role) VALUES ($1, $2, $3)`, orgID, userID, role); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// The fan and organizer logins count in one per-IP bucket (step 6, call 1
// of the build step 1 review): the same Login rule, keyed by IP, on both
// routes. Two fan logins use up a limit of 2, so the organizer login from
// the same IP gets 429.
func TestFanAndOrganizerLoginsShareThePerIPBucket(t *testing.T) {
	const origin = "http://localhost:5173"
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{origin}
	deps.RateLimit.Login = ratelimit.Rule{Name: "login", Limit: 2, Per: time.Hour}
	withDB(t, &deps)
	h := New(deps)
	login := func(path string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path,
			strings.NewReader(`{"email":"nobody@test.invalid","password":"correct horse battery staple"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		req.RemoteAddr = "198.51.100.7:4000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := range 2 {
		if code := login("/api/v1/auth/login"); code == http.StatusTooManyRequests {
			t.Fatalf("fan login %d: 429 before the limit", i+1)
		}
	}
	if code := login("/api/v1/organizer/auth/login"); code != http.StatusTooManyRequests {
		t.Errorf("organizer login after two fan logins from the same IP: status %d, want 429", code)
	}
}
