package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
	"github.com/bigmohyy/ticketsmaster-clone/internal/orders"
	"github.com/bigmohyy/ticketsmaster-clone/internal/organizer"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/metrics"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/prometheus/client_golang/prometheus"
)

// fakePinger lets tests choose whether the database is reachable.
type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

// testDeps returns dependencies with limits high enough never to trip.
// Auth has no database (see testAuth): no request in these tests carries a
// well-formed session cookie, except in the tests that use withDB.
func testDeps(db Pinger) Deps {
	deps := Deps{
		DB:            db,
		Limiter:       ratelimit.NewMemory(1000),
		GlobalLimiter: ratelimit.NewMemory(10),
		RateLimit: config.RateLimitConfig{
			Global:            ratelimit.Rule{Name: "global", Limit: 10_000, Per: time.Second},
			GlobalConcurrency: 100,
			Anonymous:         ratelimit.Rule{Name: "client_anonymous", Limit: 10_000, Per: time.Minute},
			User:              ratelimit.Rule{Name: "client_user", Limit: 10_000, Per: time.Minute},
			Signup:            ratelimit.Rule{Name: "signup", Limit: 10, Per: time.Hour},
			Login:             ratelimit.Rule{Name: "login", Limit: 30, Per: 10 * time.Minute},
			Holds:             ratelimit.Rule{Name: "holds", Limit: 20, Per: time.Minute},
		},
		RequestTimeout: 10 * time.Second,
		Catalog: catalog.NewHandler(catalog.NewService(catalog.Sources{
			Events:  noEvents{},
			Layouts: noLayouts{},
			Sales:   noEvents{},
		}, time.Now)),
	}
	_, deps.Auth, deps.Sessions, deps.OrgSessions = testAuth(nil, roomyReadLimit())
	deps.Members = organizer.NewMembersHandler(organizer.NewMembers(organizer.NewRepository(nil), noMarker{}))
	deps.Venues = organizer.NewVenuesHandler(organizer.NewVenues(organizer.NewRepository(nil)))
	deps.Layouts = organizer.NewLayoutsHandler(organizer.NewLayouts(organizer.NewRepository(nil), noLayouts{}, nil))
	deps.Events = organizer.NewEventsHandler(organizer.NewEvents(organizer.NewRepository(nil), nil, time.Now))
	deps.Lookups = organizer.NewLookupsHandler(organizer.NewLookups(organizer.NewRepository(nil)))
	deps.Releases = organizer.NewReleasesHandler(organizer.NewReleases(organizer.NewRepository(nil), nil, nil))
	// No database: no request in these tests reaches a holds handler
	// except behind a failed session lookup (RequireUser answers first).
	holds, err := checkout.NewService(checkout.NewRepository(nil), nil, nil, ratelimit.NewMemoryCeiling(10),
		checkout.HoldPolicy{Duration: 10 * time.Minute, RushDuration: 5 * time.Minute, RushRate: 100, RushPeriod: time.Hour,
			SpinLimit: ratelimit.Rule{Name: "hold_spin", Limit: 5, Per: time.Hour}, PresaleFailures: 5, PresaleWindow: 15 * time.Minute, PaymentExpiryGrace: 2 * time.Minute})
	if err != nil {
		panic(err)
	}
	deps.Holds = checkout.NewHandler(holds)
	payments, err := checkout.NewPayments(checkout.NewRepository(nil), checkout.NewHTTPProvider("fakepay", "http://provider.invalid", "", time.Second), nil,
		checkout.PaymentPolicy{HoldExtension: 5 * time.Minute, HoldMaxLifetime: 30 * time.Minute, MaxAttemptsPerHold: 3, MaxRowsPerHold: 10, ExpiryGrace: 2 * time.Minute})
	if err != nil {
		panic(err)
	}
	deps.Payments = checkout.NewPaymentsHandler(payments)
	deps.Webhooks = checkout.NewWebhookHandler(payments, nil, 10)
	deps.Orders = orders.NewHandler(orders.NewService(orders.NewRepository(nil)))
	return deps
}

// roomyReadLimit is a session read cap no test reaches unless it means to.
func roomyReadLimit() auth.SessionReadLimit {
	return auth.SessionReadLimit{Limiter: ratelimit.NewMemory(1000), Rule: ratelimit.Rule{Limit: 10_000, Per: time.Minute}}
}

// testAuth returns the auth service, endpoints and session middleware on
// conn: nil (no database) for the tests that check routing and middleware
// only, or a test transaction for the tests that log a fan in. There is no
// cache Redis, so every session lookup reads Postgres, capped by reads.
func testAuth(conn auth.Conn, reads auth.SessionReadLimit) (*auth.Service, *auth.Handler, *auth.Middleware, *auth.Middleware) {
	repo := auth.NewRepository(conn)
	sessions, err := auth.NewSessions(repo, nil, reads,
		auth.SessionLifetime{Idle: 2 * time.Hour, Absolute: 2 * time.Hour}, []byte(strings.Repeat("t", 32)), time.Now)
	if err != nil {
		panic(err)
	}
	service, err := auth.NewService(repo, sessions, auth.NewPasswordHasher(1), ratelimit.NewMemoryLockout(10), ratelimit.NewMemoryCeiling(10),
		auth.LockoutPolicy{Failures: 5, Duration: 15 * time.Minute, ChallengeFailures: 100, ChallengeWindow: 24 * time.Hour},
		make([]byte, 32), auth.DevChallenges{}, auth.PasswordChangeLimit{Changes: ratelimit.NewMemoryCeiling(10), Checks: ratelimit.NewMemoryCeiling(10), Rule: ratelimit.Rule{Limit: 100, Per: time.Hour}})
	if err != nil {
		panic(err)
	}
	orgSessions, err := auth.NewOrgSessions(repo, nil, reads,
		auth.SessionLifetime{Idle: 2 * time.Hour, Absolute: 2 * time.Hour}, []byte(strings.Repeat("t", 32)), time.Now)
	if err != nil {
		panic(err)
	}
	if err := service.EnableOrganizerLogin(orgSessions); err != nil {
		panic(err)
	}
	return service, auth.NewHandler(service), auth.NewMiddleware(sessions), auth.NewOrgMiddleware(orgSessions)
}

// noMarker is an organizer.SessionMarker with no cache.
type noMarker struct{}

func (noMarker) MarkDeleted(context.Context, [][]byte) {}

// withDB puts auth on a transaction of the test database, rolled back when
// the test ends (skipped without DATABASE_URL), and returns the service, to
// sign fans up, and the transaction.
func withDB(t *testing.T, deps *Deps) (*auth.Service, pgx.Tx) {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	pool, err := database.NewPool(context.Background(), url, database.DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var service *auth.Service
	service, deps.Auth, deps.Sessions, deps.OrgSessions = testAuth(tx, roomyReadLimit())
	return service, tx
}

// signUp signs a new fan up through service and returns them, with their
// session token: tokens are signed, so only auth can make a real one.
func signUp(t *testing.T, service *auth.Service) auth.LoggedIn {
	t.Helper()
	fan, err := service.Signup(context.Background(), auth.SignupInput{
		Email:    "server-" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36) + "@test.invalid",
		Password: "correct horse battery staple", FirstName: "Server", LastName: "Test",
	}, "")
	if err != nil {
		t.Fatalf("Signup: %v", err)
	}
	return fan
}

// withCookie adds the session cookie to req.
func withCookie(req *http.Request, token string) *http.Request {
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: token})
	return req
}

// A logged-in fan has a bucket of their own (RATE_LIMIT_USER), keyed by
// user, and doesn't use up their IP's anonymous one; the access log line
// carries their user_id. This only works with LoadSession before
// ClientLimit and inside LogRequests.
func TestLoggedInRequestsAreLimitedPerUser(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 1, Per: time.Hour}
	deps.RateLimit.User = ratelimit.Rule{Name: "client_user", Limit: 3, Per: time.Hour}
	service, _ := withDB(t, &deps)
	token := signUp(t, service).Token
	logs := captureServerLogs(t)
	h := New(deps)

	send := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil) // every request from 192.0.2.1
		if token != "" {
			withCookie(req, token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for i := range 3 {
		rec := send(token)
		if rec.Code != http.StatusNotFound || rec.Header().Get("X-RateLimit-Limit") != "3" {
			t.Fatalf("logged in, request %d: status %d, X-RateLimit-Limit %q; want 404 and 3 (the user rule)",
				i+1, rec.Code, rec.Header().Get("X-RateLimit-Limit"))
		}
	}
	if rec := send(token); rec.Code != http.StatusTooManyRequests {
		t.Errorf("logged in, 4th request: status %d, want 429", rec.Code)
	}
	// The same IP without the cookie still has its own (anonymous) bucket.
	if rec := send(""); rec.Code != http.StatusNotFound || rec.Header().Get("X-RateLimit-Limit") != "1" {
		t.Errorf("anonymous: status %d, X-RateLimit-Limit %q; want 404 and 1", rec.Code, rec.Header().Get("X-RateLimit-Limit"))
	}

	var line map[string]any
	if err := json.Unmarshal([]byte(strings.SplitN(logs.String(), "\n", 2)[0]), &line); err != nil {
		t.Fatalf("first log line: %v (%s)", err, logs)
	}
	if line["msg"] != "request" || line["user_id"] == nil {
		t.Errorf("first access line %v, want one with user_id", line)
	}
}

// captureServerLogs sends the default logger (the application's real one,
// in JSON) to a buffer until the test ends.
func captureServerLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(logging.New("production", slog.LevelDebug, &buf))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// A cookie that leads to no session doesn't stop a public request: it
// goes on as anonymous, and the cookie is left alone (LoadSession never
// sends Set-Cookie: a late clearing cookie could undo a login). Health
// checks run LoadSession too (no exemption: without a cookie it does
// nothing).
func TestDeadCookieOnAPublicRouteIsLeftAlone(t *testing.T) {
	deps := testDeps(fakePinger{})
	service, _ := withDB(t, &deps)
	h := New(deps)
	dead := signUp(t, service).Token // issued here, then logged out
	if err := service.Logout(context.Background(), dead); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]int{"/healthz": http.StatusOK, "/api/v1/events/42": http.StatusNotFound} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withCookie(httptest.NewRequest(http.MethodGet, path, nil), dead))
		if rec.Code != want {
			t.Errorf("%s: status %d, want %d (the route's own answer)", path, rec.Code, want)
		}
		if got := rec.Header().Values("Set-Cookie"); len(got) != 0 {
			t.Errorf("%s: Set-Cookie %q, want none", path, got)
		}
	}
}

// Over the session read cap (here: no cache Redis, as with REDIS_URL
// unset), the fan is not locked out (decided 2026-11-26, after review):
// public routes answer as anonymous (limited per IP), login and logout
// work, and only protected routes answer 429 rate_limited, through the
// whole chain: with X-Request-ID and the CORS headers. The cap shares the
// per-client limiter (as in main) but not its buckets: the fan's own
// ClientLimit bucket counts only the requests made as them.
func TestSessionReadCapThroughTheWholeChain(t *testing.T) {
	const origin = "http://localhost:5173"
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{origin}
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 500, Per: time.Minute}
	// A day to refill, so the login's password hashing can't refill the
	// fan's bucket before it is checked below.
	deps.RateLimit.User = ratelimit.Rule{Name: "client_user", Limit: 100, Per: 24 * time.Hour}
	_, tx := withDB(t, &deps)
	var service *auth.Service
	service, deps.Auth, deps.Sessions, deps.OrgSessions = testAuth(tx,
		auth.SessionReadLimit{Limiter: deps.Limiter, Rule: ratelimit.Rule{Limit: 2, Per: time.Hour}})
	fan := signUp(t, service)
	logs := captureServerLogs(t)
	h := New(deps)

	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := withCookie(httptest.NewRequest(method, path, strings.NewReader(body)), fan.Token)
		req.Header.Set("Origin", origin)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for i := range 2 {
		if rec := send(http.MethodGet, "/api/v1/events/42", ""); rec.Code != http.StatusNotFound || rec.Header().Get("X-RateLimit-Limit") != "100" {
			t.Fatalf("request %d: status %d, X-RateLimit-Limit %q; want 404 under the user rule",
				i+1, rec.Code, rec.Header().Get("X-RateLimit-Limit"))
		}
	}

	// Over the cap: a public route is served as anonymous (the IP's rule).
	if rec := send(http.MethodGet, "/api/v1/events/42", ""); rec.Code != http.StatusNotFound || rec.Header().Get("X-RateLimit-Limit") != "500" {
		t.Errorf("public route over the cap: status %d, X-RateLimit-Limit %q; want 404 as anonymous (500)",
			rec.Code, rec.Header().Get("X-RateLimit-Limit"))
	}

	// A protected route: 429 rate_limited, with the headers set before it.
	rec := send(http.MethodPost, "/api/v1/auth/logout-all", "")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("protected route over the cap: status %d, want 429", rec.Code)
	}
	assertErrorCode(t, rec, "rate_limited")
	got := rec.Header()
	if got.Get("X-Request-ID") == "" || got.Get("Access-Control-Allow-Origin") != origin || got.Get("Retry-After") == "" {
		t.Errorf("headers %v, want X-Request-ID, Access-Control-Allow-Origin %s and Retry-After", got, origin)
	}
	if v := got.Values("Set-Cookie"); len(v) != 0 {
		t.Errorf("Set-Cookie %v, want none", v)
	}

	// Login and logout still work: the fan is never locked out of them.
	login := send(http.MethodPost, "/api/v1/auth/login", `{"email":"`+fan.User.Email+`","password":"correct horse battery staple"}`)
	if login.Code != http.StatusOK {
		t.Errorf("login over the cap: status %d, body %s; want 200", login.Code, login.Body)
	}
	if logout := send(http.MethodPost, "/api/v1/auth/logout", ""); logout.Code != http.StatusNoContent || len(logout.Header().Values("Set-Cookie")) != 1 {
		t.Errorf("logout over the cap: status %d, Set-Cookie %v; want 204 and the clearing cookie", logout.Code, logout.Header().Values("Set-Cookie"))
	}

	used, err := deps.Limiter.Peek(context.Background(), deps.RateLimit.User, strconv.FormatInt(fan.User.ID, 10))
	if err != nil {
		t.Fatal(err)
	}
	if want := deps.RateLimit.User.Limit - 2; used.Remaining != want {
		t.Errorf("the user's ClientLimit bucket has %d left, want %d: only the 2 requests made as the fan count", used.Remaining, want)
	}
	if text := logs.String(); !strings.Contains(text, "per-user cap") || strings.Contains(text, fan.Token) {
		t.Errorf("log %q, want the cap's warning, without the token", text)
	}
}

// GET and PATCH /me through the whole router (build step 9; until then only
// Postman covered it): 401 without a session (RequireUser's own 503 is in
// TestProtectedRouteDuringASessionOutage), CheckOrigin refuses a PATCH
// without an allowed Origin before the handler,
// a name change keeps the cookie, and a password change sends a new one
// and ends the old session.
func TestMeThroughTheRouter(t *testing.T) {
	const origin = "http://localhost:5173"
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{origin}
	service, _ := withDB(t, &deps)
	fan := signUp(t, service)
	h := New(deps)
	send := func(method, body, token string, withOrigin bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/me", strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if withOrigin {
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req = withCookie(req, token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := send(http.MethodGet, "", "", false); rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /me without a session: status %d, want 401", rec.Code)
	} else {
		assertErrorCode(t, rec, "unauthenticated")
	}
	if rec := send(http.MethodGet, "", fan.Token, false); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"first_name":"Server"`) {
		t.Errorf("GET /me: status %d, body %s; want 200 and the fan", rec.Code, rec.Body)
	}

	if rec := send(http.MethodPatch, `{"first_name":"Ada"}`, fan.Token, false); rec.Code != http.StatusForbidden {
		t.Errorf("PATCH /me without an Origin: status %d, want 403", rec.Code)
	} else {
		assertErrorCode(t, rec, "origin_not_allowed")
	}
	if rec := send(http.MethodPatch, `{"first_name":"Ada"}`, "", true); rec.Code != http.StatusUnauthorized {
		t.Errorf("PATCH /me without a session: status %d, want 401", rec.Code)
	}

	rec := send(http.MethodPatch, `{"first_name":"Ada"}`, fan.Token, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"first_name":"Ada"`) || len(rec.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("a name change: status %d, body %s, Set-Cookie %v; want 200, the new name, no cookie",
			rec.Code, rec.Body, rec.Header().Values("Set-Cookie"))
	}

	rec = send(http.MethodPatch, `{"new_password":"an entirely new passphrase","current_password":"correct horse battery staple"}`, fan.Token, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("a password change: status %d, body %s; want 200", rec.Code, rec.Body)
	}
	var newToken string
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.SessionCookie {
			newToken = c.Value
		}
	}
	if newToken == "" || newToken == fan.Token {
		t.Fatalf("a password change: Set-Cookie %v, want a new session cookie", rec.Header().Values("Set-Cookie"))
	}
	if rec := send(http.MethodGet, "", fan.Token, false); rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /me with the old cookie: status %d, want 401 (ended by the change)", rec.Code)
	}
	if rec := send(http.MethodGet, "", newToken, false); rec.Code != http.StatusOK {
		t.Errorf("GET /me with the new cookie: status %d, want 200", rec.Code)
	}
}

// Logout-all is behind RequireUser: without a session it never reaches
// the handler (401); logout stays public.
func TestLogoutAllNeedsALogin(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{"http://localhost:5173"}
	h := New(deps)
	post := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Origin", "http://localhost:5173")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := post("/api/v1/auth/logout-all")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("logout-all: status %d, want 401", rec.Code)
	}
	assertErrorCode(t, rec, "unauthenticated")
	if rec := post("/api/v1/auth/logout"); rec.Code != http.StatusNoContent {
		t.Errorf("logout: status %d, want 204 (public)", rec.Code)
	}
}

// When the session can't be checked (the database fails), a protected
// route answers 503 with Retry-After, not 401, so the frontend doesn't log
// the fan out over our outage; a public route still works. Only
// RequireUser knows the difference: the handler alone would answer 401.
func TestProtectedRouteDuringASessionOutage(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{"http://localhost:5173"}
	service, tx := withDB(t, &deps)
	token := signUp(t, service).Token // a real session, before the "outage"
	// An error aborts the transaction: every later query in it fails, as
	// with the database down.
	if _, err := tx.Exec(context.Background(), "SELECT 1/0"); err == nil {
		t.Fatal("SELECT 1/0 succeeded")
	}
	captureServerLogs(t)
	h := New(deps)

	req := withCookie(httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout-all", nil), token)
	req.Header.Set("Origin", "http://localhost:5173")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "5" {
		t.Errorf("logout-all: status %d, Retry-After %q; want 503 and 5", rec.Code, rec.Header().Get("Retry-After"))
	}
	assertErrorCode(t, rec, "service_unavailable")
	if got := rec.Header().Get("Set-Cookie"); got != "" {
		t.Errorf("Set-Cookie %q: a cookie that couldn't be checked must be kept", got)
	}

	// /me and the holds are behind RequireUser too: the handlers alone
	// would answer 401 (build step 9; a 401 can't tell the two apart, a 503
	// can).
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/me"},
		{http.MethodPatch, "/api/v1/me"},
		{http.MethodPost, "/api/v1/holds"},
		{http.MethodGet, "/api/v1/holds/1"},
		{http.MethodPatch, "/api/v1/holds/1"},
		{http.MethodDelete, "/api/v1/holds/1"},
	} {
		req := withCookie(httptest.NewRequest(route.method, route.path, strings.NewReader(`{"first_name":"Ada"}`)), token)
		req.Header.Set("Origin", "http://localhost:5173")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: status %d, want 503 (RequireUser)", route.method, route.path, rec.Code)
		}
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, withCookie(httptest.NewRequest(http.MethodGet, "/healthz", nil), token))
	if rec.Code != http.StatusOK {
		t.Errorf("public route: status %d, want 200", rec.Code)
	}
}

// server.New refuses to start without the session middleware.
func TestNewRequiresTheSessionMiddleware(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New without Deps.Sessions didn't panic")
		}
	}()
	deps := testDeps(fakePinger{})
	deps.Sessions = nil
	New(deps)
}

// noEvents is an EventReader with no events at all.
type noEvents struct{}

func (noEvents) EventData(context.Context, int64) (catalog.EventData, error) {
	return catalog.EventData{}, apperr.NotFound("event_not_found", "This event doesn't exist")
}

func (noEvents) EventSales(context.Context, int64) (catalog.EventSales, error) {
	return catalog.EventSales{}, apperr.NotFound("event_not_found", "This event doesn't exist")
}

// noLayouts is a catalog and organizer LayoutReader with no layouts at all.
type noLayouts struct{}

func (noLayouts) Layout(context.Context, int64) (catalog.Layout, error) {
	return catalog.Layout{}, apperr.NotFound("layout_not_found", "This layout doesn't exist")
}

func (noLayouts) LayoutForOrganizer(context.Context, int64) (catalog.Layout, error) {
	return catalog.Layout{}, apperr.NotFound("layout_not_found", "This layout doesn't exist")
}

func TestAPIRoutesAreMounted(t *testing.T) {
	tests := []struct {
		path       string
		wantStatus int
		wantCode   string
	}{
		{"/api/v1/events/42", http.StatusNotFound, "event_not_found"},     // reached the catalog handler
		{"/api/v1/events/abc", http.StatusBadRequest, "invalid_event_id"}, // handler validated the ID
		{"/api/v1/layouts/7", http.StatusNotFound, "layout_not_found"},
		{"/api/v1/layouts/x", http.StatusBadRequest, "invalid_layout_id"},
		{"/api/v1/events/42/sections/1", http.StatusNotFound, "event_not_found"},
		{"/api/v1/events/42/sections/x", http.StatusBadRequest, "invalid_section_id"},
		{"/api/v1/events/42/sections", http.StatusNotFound, "event_not_found"},
		{"/api/v1/events/42/sections?nope=1", http.StatusBadRequest, "invalid_query"},
		{"/api/v1/events/42/tickets", http.StatusNotFound, "event_not_found"},
		{"/api/v1/events/42/tickets?sort=cheapest", http.StatusBadRequest, "invalid_query"},
		{"/api/v1/nope", http.StatusNotFound, "route_not_found"}, // JSON 404 inside /api/v1 too
	}
	for _, tt := range tests {
		rec := do(t, fakePinger{}, http.MethodGet, tt.path)
		if rec.Code != tt.wantStatus {
			t.Errorf("%s: status = %d, want %d", tt.path, rec.Code, tt.wantStatus)
		}
		assertErrorCode(t, rec, tt.wantCode)
	}
}

// do sends a request through the full server and returns the recorded response.
func do(t *testing.T, db Pinger, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	New(testDeps(db)).ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestClientsAreRateLimitedButHealthChecksAreNot(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 2, Per: time.Hour}
	h := New(deps)

	send := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	for i := range 2 {
		if rec := send("/does-not-exist"); rec.Code != http.StatusNotFound {
			t.Fatalf("request %d: status %d, want 404 (allowed)", i+1, rec.Code)
		}
	}
	rec := send("/does-not-exist")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd request: status %d, want 429", rec.Code)
	}
	assertErrorCode(t, rec, "rate_limited")
	if rec.Header().Get("X-Request-ID") == "" {
		t.Error("a 429 should still carry X-Request-ID")
	}

	for range 5 {
		if rec := send("/healthz"); rec.Code != http.StatusOK {
			t.Fatalf("/healthz: status %d, want 200 (exempt)", rec.Code)
		}
	}
}

// One client flooding the server is refused by its own limit, and those
// refusals never take a global token (GlobalLimit runs after ClientLimit,
// decided 2026-11-26): another client still gets in. With the global limit
// first, the flood would have emptied the global bucket for everyone.
func TestOneClientsFloodLeavesTheGlobalBudgetToOthers(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 2, Per: time.Hour}
	deps.RateLimit.Global = ratelimit.Rule{Name: "global", Limit: 5, Per: time.Hour}
	h := New(deps)
	send := func(ip string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
		req.RemoteAddr = ip + ":1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	refused := 0
	for range 50 {
		if rec := send("203.0.113.1"); rec.Code == http.StatusTooManyRequests {
			assertErrorCode(t, rec, "rate_limited") // its own limit, never the global one
			refused++
		}
	}
	if refused != 48 {
		t.Errorf("the flooding client: %d of 50 refused, want 48 (its limit is 2)", refused)
	}
	for _, ip := range []string{"203.0.113.2", "203.0.113.3"} {
		if rec := send(ip); rec.Code != http.StatusNotFound {
			t.Errorf("%s during the flood: status %d, want 404 (admitted)", ip, rec.Code)
		}
	}
	// The global limit still holds for admitted work: 2 + 2 used, 1 left.
	send("203.0.113.4")
	if rec := send("203.0.113.5"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("6th admitted request: status %d, want 429 challenge_required", rec.Code)
	} else {
		assertErrorCode(t, rec, "challenge_required")
	}
}

func TestHealthzIsAlwaysOK(t *testing.T) {
	// Even with the database down, the process itself is alive.
	rec := do(t, fakePinger{err: errors.New("db down")}, http.MethodGet, "/healthz")

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	assertStatusField(t, rec, "ok")
}

func TestReadyzReflectsTheDatabase(t *testing.T) {
	ok := do(t, fakePinger{}, http.MethodGet, "/readyz")
	if ok.Code != http.StatusOK {
		t.Errorf("database up: status = %d, want 200", ok.Code)
	}
	assertStatusField(t, ok, "ok")

	down := do(t, fakePinger{err: errors.New("connection refused")}, http.MethodGet, "/readyz")
	if down.Code != http.StatusServiceUnavailable {
		t.Errorf("database down: status = %d, want 503", down.Code)
	}
	assertStatusField(t, down, "unavailable")
}

func TestReadyzListsEveryDependency(t *testing.T) {
	down := fakePinger{err: errors.New("connection refused")}
	tests := []struct {
		name       string
		db, cache  Pinger
		wantStatus int
		wantChecks map[string]string
	}{
		{"all up", fakePinger{}, fakePinger{}, http.StatusOK,
			map[string]string{"database": "ok", "redis": "ok"}},
		// Redis is only a cache: the API still serves, so still 200.
		{"redis down", fakePinger{}, down, http.StatusOK,
			map[string]string{"database": "ok", "redis": "down"}},
		{"no redis configured", fakePinger{}, nil, http.StatusOK,
			map[string]string{"database": "ok", "redis": "disabled"}},
		{"database down", down, fakePinger{}, http.StatusServiceUnavailable,
			map[string]string{"database": "down", "redis": "ok"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := testDeps(tt.db)
			deps.Cache = tt.cache
			rec := httptest.NewRecorder()
			New(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			var body healthResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("response is not valid JSON: %v", err)
			}
			for dep, want := range tt.wantChecks {
				if body.Checks[dep] != want {
					t.Errorf("checks[%s] = %q, want %q", dep, body.Checks[dep], want)
				}
			}
		})
	}
}

func TestHealthResponsesAreNotCached(t *testing.T) {
	for _, path := range []string{"/healthz", "/readyz"} {
		rec := do(t, fakePinger{}, http.MethodGet, path)
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", path, got)
		}
	}
}

func TestUnknownRouteIsJSON404(t *testing.T) {
	rec := do(t, fakePinger{}, http.MethodGet, "/does-not-exist")

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	assertErrorCode(t, rec, "route_not_found")
}

func TestWrongMethodIsJSON405(t *testing.T) {
	// From an allowed origin: without one, CheckOrigin refuses any POST
	// first (see TestStateChangingRequestsNeedAnAllowedOrigin).
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{"http://localhost:5173"}
	req := httptest.NewRequest(http.MethodPost, "/healthz", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	rec := httptest.NewRecorder()
	New(deps).ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
	assertErrorCode(t, rec, "method_not_allowed")
}

// The Origin check runs for every state-changing request, before routing
// and before the handler: a POST from another site, or with no Origin at
// all, is refused even on an endpoint that would answer it.
func TestStateChangingRequestsNeedAnAllowedOrigin(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{"http://localhost:5173"}
	srv := New(deps)
	for name, origin := range map[string]string{"no Origin": "", "another site": "https://evil.example"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", name, rec.Code)
		}
		assertErrorCode(t, rec, "origin_not_allowed")
	}
}

// The payment webhook (build step 4) is the exception to the Origin check
// and to the per-client and global rate limits (tier 0, 3.4): fakepay's
// server sends no Origin and calls from one IP. Through the whole chain, a
// POST with no Origin and no session, after both limits are used up,
// reaches the handler, which refuses it for its signature (401
// invalid_signature), not 403 or 429. Another path is refused by them.
func TestWebhookSkipsTheOriginCheckAndTheRateLimits(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{"http://localhost:5173"}
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 1, Per: time.Hour}
	deps.RateLimit.Global = ratelimit.Rule{Name: "global", Limit: 1, Per: time.Hour}
	srv := New(deps)
	send := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(`{}`)))
		return rec
	}
	if rec := send(http.MethodPost, "/api/v1/auth/logout"); rec.Code != http.StatusForbidden {
		t.Fatalf("logout without an Origin: %d; want 403", rec.Code)
	}
	if rec := send(http.MethodGet, "/does-not-exist"); rec.Code != http.StatusNotFound {
		t.Fatalf("first GET: %d; want 404 (it uses up both limits)", rec.Code)
	}
	if rec := send(http.MethodGet, "/does-not-exist"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second GET: %d; want 429", rec.Code)
	}
	post := func(path string) *httptest.ResponseRecorder { return send(http.MethodPost, path) }
	for i := range 3 {
		rec := post(webhookPath)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("webhook %d: %d %s; want 401 from the handler (no Origin check, no rate limit)", i+1, rec.Code, rec.Body)
		}
		assertErrorCode(t, rec, "invalid_signature")
	}
}

// readSignal is a request body that never ends (until closed), and says
// when the handler first reads it: the request is then in progress.
type readSignal struct {
	*io.PipeReader
	once    sync.Once
	reading chan struct{}
}

func (r *readSignal) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.reading) })
	return r.PipeReader.Read(p)
}

// The webhook is out of the shared in-progress pool, and its own pool
// (WEBHOOK_MAX_CONCURRENT) is taken only around applying a signed event
// (review of build step 4, item 4; follow-up, item 1; the pool itself is
// tested in checkout's webhook_handler_test.go): webhooks whose bodies
// never end hold no slot, so the fans' routes and further webhooks still
// answer; and with the fans' shared pool full, the webhook still answers.
// A request is kept in progress by a body that never ends; hang returns
// once its handler is reading it, so it is in progress before anything
// else is sent.
func TestWebhookHasItsOwnConcurrencyPool(t *testing.T) {
	const origin = "http://localhost:5173"
	start := func(t *testing.T) (hang func(path, origin string), send func(method, path string) int) {
		deps := testDeps(fakePinger{})
		deps.CORS.AllowedOrigins = []string{origin}
		deps.RateLimit.GlobalConcurrency = 1
		deps.Webhooks = checkout.NewWebhookHandler(nil, nil, 1)
		srv := New(deps)
		var wg sync.WaitGroup
		t.Cleanup(wg.Wait) // after the pipes close (cleanups run last-in first-out)
		hang = func(path, origin string) {
			t.Helper()
			pr, w := io.Pipe()
			t.Cleanup(func() { _ = w.Close() })
			body := &readSignal{PipeReader: pr, reading: make(chan struct{})}
			req := httptest.NewRequest(http.MethodPost, path, body)
			req.Header.Set("Content-Type", "application/json")
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer close(done)
				srv.ServeHTTP(rec, req)
			}()
			select {
			case <-body.reading:
			case <-done:
				t.Fatalf("%s ended without reading its body: %d %s", path, rec.Code, rec.Body)
			case <-time.After(5 * time.Second):
				t.Fatalf("%s never read its body", path)
			}
		}
		send = func(method, path string) int {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(`{}`)))
			return rec.Code
		}
		return hang, send
	}

	t.Run("webhook bodies that never end", func(t *testing.T) {
		hang, send := start(t)
		hang(webhookPath, "")
		hang(webhookPath, "")
		if code := send(http.MethodPost, webhookPath); code != http.StatusUnauthorized {
			t.Errorf("a third webhook: %d; want 401 from its handler (the two reading bodies hold none of its pool of 1)", code)
		}
		if code := send(http.MethodGet, "/does-not-exist"); code != http.StatusNotFound {
			t.Errorf("a fan's request: %d; want 404 (answered: the webhooks hold none of the shared pool of 1)", code)
		}
	})
	t.Run("the shared pool full", func(t *testing.T) {
		hang, send := start(t)
		hang("/api/v1/auth/signup", origin)
		if code := send(http.MethodGet, "/does-not-exist"); code != http.StatusTooManyRequests {
			t.Errorf("a second fan's request: %d; want 429 (the shared pool of 1 is full)", code)
		}
		if code := send(http.MethodPost, webhookPath); code != http.StatusUnauthorized {
			t.Errorf("the webhook: %d; want 401 from its handler (answered: it isn't in the shared pool)", code)
		}
	})
}

func TestEveryResponseHasRequestID(t *testing.T) {
	// The middleware wraps all routes, including the 404 and 405 fallbacks.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/does-not-exist"},
		{http.MethodPost, "/healthz"},
	} {
		rec := do(t, fakePinger{}, tc.method, tc.path)
		if rec.Header().Get("X-Request-ID") == "" {
			t.Errorf("%s %s: no X-Request-ID header", tc.method, tc.path)
		}
	}
}

func TestEveryResponseHasSecurityHeaders(t *testing.T) {
	// The middleware wraps all routes, including the 404 and 405 fallbacks.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/does-not-exist"},
		{http.MethodPost, "/healthz"},
	} {
		rec := do(t, fakePinger{}, tc.method, tc.path)
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s %s: X-Content-Type-Options = %q, want nosniff", tc.method, tc.path, got)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
			t.Errorf("%s %s: HSTS sent with Deps.HSTS off: %q", tc.method, tc.path, got)
		}
	}
}

func TestHSTSFollowsDeps(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.HSTS = true

	rec := httptest.NewRecorder()
	New(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Header().Get("Strict-Transport-Security") == "" {
		t.Error("Deps.HSTS is true but no Strict-Transport-Security header was sent")
	}
}

func TestRateLimitedResponseHasSecurityHeaders(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 1, Per: time.Hour}
	h := New(deps)

	var rec *httptest.ResponseRecorder
	for range 2 {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/does-not-exist", nil))
	}

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd request: status %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("429: X-Content-Type-Options = %q, want nosniff", got)
	}
}

func TestPreflightIsAnsweredAndRateLimited(t *testing.T) {
	const frontend = "http://localhost:3000"
	deps := testDeps(fakePinger{})
	deps.CORS = config.CORSConfig{AllowedOrigins: []string{frontend}, MaxAge: 10 * time.Minute}
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 1, Per: time.Hour}
	h := New(deps)

	preflight := func() *httptest.ResponseRecorder {
		// Not a health path, so it is rate limited.
		req := httptest.NewRequest(http.MethodOptions, "/api/v1/holds", nil)
		req.Header.Set("Origin", frontend)
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	first := preflight()
	if first.Code != http.StatusNoContent {
		t.Fatalf("1st preflight: status %d, want 204", first.Code)
	}
	if got := first.Header().Get("Access-Control-Allow-Origin"); got != frontend {
		t.Errorf("1st preflight: Access-Control-Allow-Origin = %q, want %q", got, frontend)
	}

	// The limit is 1 per hour, so the second preflight is refused. Its 429
	// must still carry CORS headers, or the browser hides it from the page.
	second := preflight()
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd preflight: status %d, want 429 (preflights are rate limited)", second.Code)
	}
	if got := second.Header().Get("Access-Control-Allow-Origin"); got != frontend {
		t.Errorf("429: Access-Control-Allow-Origin = %q, want %q", got, frontend)
	}
}

// slowPinger blocks until its context ends, like a database query that
// never answers, and returns the context's error, as pgx does.
type slowPinger struct{}

func (slowPinger) Ping(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestRequestTimeoutStopsSlowWork(t *testing.T) {
	deps := testDeps(slowPinger{})
	// Shorter than /readyz's own 2s limit, so the request timeout fires first.
	deps.RequestTimeout = 50 * time.Millisecond

	start := time.Now()
	rec := httptest.NewRecorder()
	New(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("request took %s, want it stopped at about 50ms", elapsed)
	}
	// /readyz handles its own errors and answers 503 "unavailable"; what
	// matters here is that the slow work was cut short by the deadline.
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestErrorBodyRequestIDMatchesHeader(t *testing.T) {
	rec := do(t, fakePinger{}, http.MethodGet, "/does-not-exist")

	var body struct {
		Error struct {
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v (%s)", err, rec.Body.String())
	}
	if header := rec.Header().Get("X-Request-ID"); body.Error.RequestID != header {
		t.Errorf("body request_id = %q, header = %q, want the same", body.Error.RequestID, header)
	}
}

func assertStatusField(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v (%s)", err, rec.Body.String())
	}
	if body.Status != want {
		t.Errorf("status field = %q, want %q", body.Status, want)
	}
}

func assertErrorCode(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v (%s)", err, rec.Body.String())
	}
	if body.Error.Code != want {
		t.Errorf("error code = %q, want %q", body.Error.Code, want)
	}
}

// meetingPinger answers only once every pinger sharing its WaitGroup has
// been called: it proves the calls overlap, without measuring time. Called
// one after the other, the first one would wait for the others until its
// context ends, and fail.
type meetingPinger struct{ arrived *sync.WaitGroup }

func (p meetingPinger) Ping(ctx context.Context) error {
	p.arrived.Done()
	everyone := make(chan struct{})
	go func() {
		p.arrived.Wait()
		close(everyone)
	}()
	select {
	case <-everyone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestReadyzChecksDependenciesAtTheSameTime(t *testing.T) {
	var arrived sync.WaitGroup
	arrived.Add(2)
	deps := testDeps(meetingPinger{&arrived})
	deps.Cache = meetingPinger{&arrived}

	rec := httptest.NewRecorder()
	New(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	var body healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	if rec.Code != http.StatusOK || body.Checks["database"] != "ok" || body.Checks["redis"] != "ok" {
		t.Errorf("status %d, checks %v; want both ok (checked at the same time)", rec.Code, body.Checks)
	}
}

// panickyPinger panics, like a nil *cache.Redis inside a non-nil interface.
type panickyPinger struct{}

func (panickyPinger) Ping(context.Context) error { panic("nil client") }

func TestReadyzSurvivesAPanickingCheck(t *testing.T) {
	deps := testDeps(fakePinger{})
	deps.Cache = panickyPinger{}

	// Without its own recover, the goroutine's panic would crash this test
	// binary, just as it would crash the API.
	rec := httptest.NewRecorder()
	New(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	var body healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	if rec.Code != http.StatusOK || body.Checks["redis"] != "down" {
		t.Errorf("status %d, checks %v; want 200 with redis down", rec.Code, body.Checks)
	}
}

// The rate limit Redis is listed too, so a silent fallback to memory shows.
// Like the cache, it has a fallback, so it never decides the status code.
func TestReadyzListsTheRateLimitStore(t *testing.T) {
	down := fakePinger{err: errors.New("connection refused")}
	tests := []struct {
		name  string
		store Pinger
		want  string
	}{
		{"up", fakePinger{}, "ok"},
		{"down", down, "down"},
		{"not configured", nil, "disabled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := testDeps(fakePinger{})
			deps.RateLimitStore = tt.store
			rec := httptest.NewRecorder()
			New(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

			var body healthResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("response is not valid JSON: %v", err)
			}
			if rec.Code != http.StatusOK || body.Checks["redis_limits"] != tt.want {
				t.Errorf("status %d, checks %v; want 200 with redis_limits %q", rec.Code, body.Checks, tt.want)
			}
		})
	}
}

// countingPinger counts its pings, and blocks each one until unblock is
// closed when unblock isn't nil.
type countingPinger struct {
	mu      sync.Mutex
	pings   int
	unblock chan struct{}
}

func (c *countingPinger) Ping(ctx context.Context) error {
	c.mu.Lock()
	c.pings++
	c.mu.Unlock()
	if c.unblock != nil {
		select {
		case <-c.unblock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (c *countingPinger) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pings
}

// /readyz reuses its result for a second: however many calls arrive, the
// database is pinged once per second (decided 2026-11-26, after review).
func TestReadyzReusesItsResultForASecond(t *testing.T) {
	db := &countingPinger{}
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	rd := newReadiness(db, map[string]Pinger{"redis": nil}, readyCacheTTL, func() time.Time { return now })
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		rd.serve(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return rec
	}

	for range 50 {
		if rec := get(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"redis":"disabled"`) {
			t.Fatalf("status %d, body %s; want 200 with every check", rec.Code, rec.Body)
		}
	}
	if n := db.count(); n != 1 {
		t.Errorf("%d pings for 50 calls within a second, want 1", n)
	}
	now = now.Add(readyCacheTTL)
	get()
	if n := db.count(); n != 2 {
		t.Errorf("%d pings after the second was up, want 2", n)
	}
}

// clockPinger is a Pinger whose ping takes took on the clock it moves.
type clockPinger struct {
	pings int
	took  time.Duration
	clock *time.Time
}

func (s *clockPinger) Ping(context.Context) error {
	s.pings++
	*s.clock = s.clock.Add(s.took)
	return nil
}

// The result is fresh for a second from when its check started, not from
// when it ended (found in review, 2026-11-27): a slow check must not make
// the answer older than a second.
func TestReadyzCountsFreshnessFromTheChecksStart(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	db := &clockPinger{took: 900 * time.Millisecond, clock: &now}
	rd := newReadiness(db, nil, readyCacheTTL, func() time.Time { return now })
	get := func() {
		rd.serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/readyz", nil))
	}

	get()
	db.took = 0
	now = now.Add(99 * time.Millisecond) // 999ms since the check started
	get()
	if db.pings != 1 {
		t.Fatalf("999ms after the check started: %d pings, want still 1", db.pings)
	}
	now = now.Add(time.Millisecond) // a second since it started, 100ms since it ended
	get()
	if db.pings != 2 {
		t.Errorf("a second after the check started: %d pings, want 2 (the result is a second old)", db.pings)
	}
}

// Callers arriving while a check runs wait for that same check: one ping
// for all of them. A caller that leaves first gets "unavailable", and its
// leaving doesn't spoil the result the others get.
func TestReadyzSharesOneCheckAndSurvivesALeavingCaller(t *testing.T) {
	db := &countingPinger{unblock: make(chan struct{})}
	rd := newReadiness(db, nil, readyCacheTTL, time.Now)

	leaving, leave := context.WithCancel(context.Background())
	first := make(chan *httptest.ResponseRecorder)
	go func() {
		rec := httptest.NewRecorder()
		rd.serve(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil).WithContext(leaving))
		first <- rec
	}()
	for db.count() == 0 { // the first caller has started the check
		time.Sleep(time.Millisecond)
	}

	var wg sync.WaitGroup
	codes := make(chan int, 20)
	for range 20 {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			rd.serve(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			codes <- rec.Code
		})
	}
	// Let the 20 arrive while the check is still blocked: each would start
	// a check of its own (and ping) if callers didn't share one.
	time.Sleep(100 * time.Millisecond)
	leave()
	if rec := <-first; rec.Code != http.StatusServiceUnavailable {
		t.Errorf("the caller that left: status %d, want 503", rec.Code)
	}
	close(db.unblock)
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Errorf("a waiting caller: status %d, want 200 (the check wasn't cancelled)", code)
		}
	}
	if n := db.count(); n != 1 {
		t.Errorf("%d pings, want 1 shared by every caller", n)
	}
}

// POST /holds and PATCH /holds/{hold_id} share one bucket per user
// (RATE_LIMIT_HOLDS, Step 4 design 4.5, step 1), after RequireUser and on
// top of the per-client limit; GET and DELETE don't count, and another fan
// has a bucket of their own. The bodies and IDs are invalid on purpose:
// the handlers answer 400 before the service, so no hold is needed.
func TestHoldChangesShareAPerUserLimit(t *testing.T) {
	const origin = "http://localhost:5173"
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{origin}
	deps.RateLimit.Holds = ratelimit.Rule{Name: "holds", Limit: 2, Per: time.Minute}
	service, _ := withDB(t, &deps)
	fan, other := signUp(t, service), signUp(t, service)
	h := New(deps)
	send := func(method, path, token string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withCookie(req, token))
		return rec
	}

	for _, r := range []struct{ method, path string }{{http.MethodPost, "/api/v1/holds"}, {http.MethodPatch, "/api/v1/holds/1"}} {
		if rec := send(r.method, r.path, fan.Token); rec.Code != http.StatusBadRequest || rec.Header().Get("X-RateLimit-Limit") != "2" {
			t.Errorf("%s %s within the limit: status %d, X-RateLimit-Limit %q; want 400 and the holds bucket's 2",
				r.method, r.path, rec.Code, rec.Header().Get("X-RateLimit-Limit"))
		}
	}
	for _, r := range []struct{ method, path string }{{http.MethodPost, "/api/v1/holds"}, {http.MethodPatch, "/api/v1/holds/1"}} {
		rec := send(r.method, r.path, fan.Token)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s %s over the limit: status %d, Retry-After %q; want 429 with one", r.method, r.path, rec.Code, rec.Header().Get("Retry-After"))
			continue
		}
		assertErrorCode(t, rec, "rate_limited")
	}
	for _, r := range []struct{ method, path string }{{http.MethodGet, "/api/v1/holds/x"}, {http.MethodDelete, "/api/v1/holds/x"}} {
		if rec := send(r.method, r.path, fan.Token); rec.Code != http.StatusBadRequest || rec.Header().Get("X-RateLimit-Limit") == "2" {
			t.Errorf("%s %s: status %d, X-RateLimit-Limit %q; want 400, not counted in the holds bucket",
				r.method, r.path, rec.Code, rec.Header().Get("X-RateLimit-Limit"))
		}
	}
	if rec := send(http.MethodPost, "/api/v1/holds", other.Token); rec.Code != http.StatusBadRequest {
		t.Errorf("another fan's POST: status %d; want 400, a bucket of their own", rec.Code)
	}
}

// POST /payments has a bucket of its own per user (RATE_LIMIT_PAYMENTS,
// Step 5 design D13, build step 7), after RequireUser; GET /payments/{id}
// doesn't count, and another fan has a bucket of their own. The bodies
// and IDs are invalid on purpose: the handler answers 400 first.
func TestPaymentsHaveAPerUserLimit(t *testing.T) {
	const origin = "http://localhost:5173"
	deps := testDeps(fakePinger{})
	deps.CORS.AllowedOrigins = []string{origin}
	deps.RateLimit.Payments = ratelimit.Rule{Name: "payments", Limit: 2, Per: time.Minute}
	service, _ := withDB(t, &deps)
	fan, other := signUp(t, service), signUp(t, service)
	h := New(deps)
	send := func(method, path, token string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withCookie(req, token))
		return rec
	}
	for i := range 2 {
		if rec := send(http.MethodPost, "/api/v1/payments", fan.Token); rec.Code != http.StatusBadRequest || rec.Header().Get("X-RateLimit-Limit") != "2" {
			t.Errorf("POST %d within the limit: status %d, X-RateLimit-Limit %q; want 400 and the payments bucket's 2",
				i+1, rec.Code, rec.Header().Get("X-RateLimit-Limit"))
		}
	}
	rec := send(http.MethodPost, "/api/v1/payments", fan.Token)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("over the limit: status %d, Retry-After %q; want 429 with one", rec.Code, rec.Header().Get("Retry-After"))
	} else {
		assertErrorCode(t, rec, "rate_limited")
	}
	if rec := send(http.MethodGet, "/api/v1/payments/x", fan.Token); rec.Code != http.StatusBadRequest || rec.Header().Get("X-RateLimit-Limit") == "2" {
		t.Errorf("GET /payments/x: status %d, X-RateLimit-Limit %q; want 400, not counted in the payments bucket",
			rec.Code, rec.Header().Get("X-RateLimit-Limit"))
	}
	if rec := send(http.MethodPost, "/api/v1/payments", other.Token); rec.Code != http.StatusBadRequest {
		t.Errorf("another fan's POST: status %d; want 400, a bucket of their own", rec.Code)
	}
}

// metricSeries returns the http_requests_total series of reg with the
// method, route and status given (0 when none).
func metricSeries(t *testing.T, reg *prometheus.Registry, method, route, status string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "http_requests_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["method"] == method && labels["route"] == route && labels["status"] == status {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// Through the real router (Phase 2 step 3a, review fix 1): a request the
// per-client limit refuses before routing is counted under the route it
// was for; a 404 and a 405 under /api/v1 are counted as unmatched, never
// under their paths.
func TestMetricsLabelRequestsByRoute(t *testing.T) {
	deps := testDeps(fakePinger{})
	reg := prometheus.NewRegistry()
	deps.Metrics = metrics.NewHTTP(reg)
	deps.CORS.AllowedOrigins = []string{"http://localhost:5173"}
	deps.RateLimit.Anonymous = ratelimit.Rule{Name: "client_anonymous", Limit: 3, Per: time.Hour}
	h := New(deps)
	send := func(method, path string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Origin", "http://localhost:5173")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := send(http.MethodGet, "/api/v1/no/such/thing"); code != http.StatusNotFound {
		t.Fatalf("unknown path: %d, want 404", code)
	}
	if code := send(http.MethodPut, "/api/v1/holds"); code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /holds: %d, want 405", code)
	}
	first := send(http.MethodGet, "/api/v1/events/1")
	if code := send(http.MethodGet, "/api/v1/events/1"); code != http.StatusTooManyRequests {
		t.Fatalf("4th request: %d, want 429", code)
	}

	const route = "/api/v1/events/{event_id}"
	for _, c := range []struct {
		method, route, status string
	}{
		{"GET", unmatchedRouteLabel, "404"},
		{"PUT", unmatchedRouteLabel, "405"},
		{"GET", route, strconv.Itoa(first)},
		{"GET", route, "429"},
	} {
		if got := metricSeries(t, reg, c.method, c.route, c.status); got != 1 {
			t.Errorf("http_requests_total{%s %s %s} = %v, want 1", c.method, c.route, c.status, got)
		}
	}
	if got := metricSeries(t, reg, "GET", "/api/v1/no/such/thing", "404"); got != 0 {
		t.Errorf("a series under the raw path: %v", got)
	}
}

// unmatchedRouteLabel is the metrics package's label for a request no route
// matched.
const unmatchedRouteLabel = "unmatched"
