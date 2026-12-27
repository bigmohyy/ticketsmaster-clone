package auth

// LoadSession and RequireUser against the real Postgres (skipped without
// DATABASE_URL), each test in a rolled-back transaction.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/metrics"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

const clientIP = "203.0.113.7"

// countingStore counts the session lookups that reach the store.
type countingStore struct {
	sessionStore
	gets int
}

func (c *countingStore) get(ctx context.Context, tokenHash []byte, userID int64, now time.Time) (Session, error) {
	c.gets++
	return c.sessionStore.get(ctx, tokenHash, userID, now)
}

// downStore fails every lookup, like Postgres and Redis both unreachable.
type downStore struct{ sessionStore }

func (downStore) get(context.Context, []byte, int64, time.Time) (Session, error) {
	return Session{}, errors.New("connection refused")
}

// seen is what the handler after LoadSession found in its request.
type seen struct {
	reached      bool
	userID       int64
	loggedIn     bool
	tokenHash    []byte
	lookupFailed bool
	overReadCap  bool
}

// middlewareTest is a service test with the middleware on its sessions.
type middlewareTest struct {
	serviceTest
	mw    *Middleware
	store *countingStore
}

func newMiddlewareTest(t *testing.T) middlewareTest {
	t.Helper()
	st := newServiceTest(t)
	store := &countingStore{sessionStore: st.repo}
	st.sessions.store = store
	return middlewareTest{serviceTest: st, mw: NewMiddleware(st.sessions), store: store}
}

// request returns a GET from clientIP (as RealIP leaves it), with cookie as
// the session cookie when it isn't "".
func request(cookie string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(reqctx.WithClientIP(req.Context(), netip.MustParseAddr(clientIP)))
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: SessionCookie, Value: cookie})
	}
	return req
}

// load sends req through LoadSession and reports what the next handler saw.
func (mt middlewareTest) load(req *http.Request) (*httptest.ResponseRecorder, seen) {
	var s seen
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.reached = true
		s.userID, s.loggedIn = reqctx.UserID(r.Context())
		s.tokenHash, _ = sessionTokenHash(r.Context())
		s.lookupFailed, _ = r.Context().Value(lookupFailedKey).(bool)
		_, s.overReadCap = r.Context().Value(overReadCapKey).(time.Duration)
	})
	rec := httptest.NewRecorder()
	mt.mw.LoadSession(next).ServeHTTP(rec, req)
	return rec, s
}

// assertNoCookie checks that rec sets no cookie: LoadSession never does
// (see its doc: a late clearing cookie could undo a login).
func assertNoCookie(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Values("Set-Cookie"); len(got) != 0 {
		t.Errorf("Set-Cookie %v, want none", got)
	}
}

func TestLoadSessionWithoutACookie(t *testing.T) {
	mt := newMiddlewareTest(t)
	rec, s := mt.load(request(""))

	if !s.reached || s.loggedIn || s.lookupFailed || s.tokenHash != nil {
		t.Errorf("seen %+v, want an anonymous request, unmarked", s)
	}
	assertNoCookie(t, rec)
	if mt.store.gets != 0 {
		t.Errorf("%d lookups, want none", mt.store.gets)
	}
}

// A valid session: the user ID and the token's hash (never the token) are
// in the context, and the cookie is left alone.
func TestLoadSessionWithASession(t *testing.T) {
	mt := newMiddlewareTest(t)
	fan := mt.signup(t, uniqueEmail("mw"))

	rec, s := mt.load(request(fan.Token))
	if !s.reached || !s.loggedIn || s.userID != fan.User.ID {
		t.Fatalf("seen %+v, want user %d", s, fan.User.ID)
	}
	if !bytes.Equal(s.tokenHash, hashToken(fan.Token)) {
		t.Errorf("token hash %x, want the token's SHA-256", s.tokenHash)
	}
	assertNoCookie(t, rec)
}

// A token this server didn't issue is no session at all: no lookup (it
// costs one HMAC), and the cookie is left alone. That covers malformed
// ones and, through the tag, made-up ones of the right shape.
func TestLoadSessionTokenNotIssuedHere(t *testing.T) {
	mt := newMiddlewareTest(t)
	other, err := newTokenSigner([]byte(strings.Repeat("o", minTokenSecret)))
	if err != nil {
		t.Fatal(err)
	}
	otherServers := unstoredToken(other, 42)
	tokens := map[string]string{
		"too short":                  "x",
		"not base64url":              strings.Repeat("!", tokenLen),
		"too long":                   strings.Repeat("a", tokenLen+1),
		"the right shape, made up":   strings.Repeat("a", tokenLen),
		"a wrong tag":                flipLastTagBit(t, mt.sessions.tokens),
		"signed with another key":    otherServers,
		"the old 43-character form":  strings.Repeat("a", 43),
		"a v1 token (64 characters)": v1Token(bytes.Repeat([]byte{7}, tokenRandomBytes)),
	}
	for name, token := range tokens {
		rec, s := mt.load(request(token))
		if !s.reached || s.loggedIn || s.lookupFailed {
			t.Errorf("%s: seen %+v, want an anonymous request", name, s)
		}
		assertNoCookie(t, rec)
	}
	if mt.store.gets != 0 {
		t.Errorf("%d lookups, want none for tokens not issued here", mt.store.gets)
	}
}

// flipLastTagBit returns an issued token with one bit of its tag changed.
func flipLastTagBit(t *testing.T, tokens tokenSigner) string {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(unstoredToken(tokens, 42))
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 1
	return base64.RawURLEncoding.EncodeToString(b)
}

// The review's case: someone on a shared IP (a campus, a carrier NAT) sends
// a flood of made-up cookies. None reaches the store, and a fan with a valid
// session on the same IP is still logged in.
func TestMadeUpCookiesDontAffectNeighbours(t *testing.T) {
	mt := newMiddlewareTest(t)
	fan := mt.signup(t, uniqueEmail("neighbour"))
	for range 1000 {
		if _, s := mt.load(request(strings.Repeat("a", tokenLen))); !s.reached {
			t.Fatal("a made-up cookie was refused instead of treated as anonymous")
		}
	}
	if mt.store.gets != 0 {
		t.Fatalf("%d lookups for made-up cookies, want none", mt.store.gets)
	}
	if _, s := mt.load(request(fan.Token)); !s.loggedIn || s.userID != fan.User.ID {
		t.Errorf("the neighbour's fan: seen %+v, want logged in", s)
	}
}

// A token this server issued that leads to no session (never stored,
// logged out, or expired): one lookup, the cookie left alone, and the
// request goes on as anonymous.
func TestLoadSessionDeadToken(t *testing.T) {
	tokens := map[string]func(t *testing.T, mt middlewareTest) string{
		"issued, never stored": func(_ *testing.T, mt middlewareTest) string { return unstoredToken(mt.sessions.tokens, 42) },
		"logged out": func(t *testing.T, mt middlewareTest) string {
			fan := mt.signup(t, uniqueEmail("gone"))
			if err := mt.svc.Logout(ctx, fan.Token); err != nil {
				t.Fatal(err)
			}
			return fan.Token
		},
		"expired": func(t *testing.T, mt middlewareTest) string {
			fan := mt.signup(t, uniqueEmail("expired"))
			later := time.Now().Add(testLifetime.Idle + time.Minute)
			mt.sessions.now = func() time.Time { return later }
			return fan.Token
		},
	}
	for name, makeToken := range tokens {
		t.Run(name, func(t *testing.T) {
			mt := newMiddlewareTest(t)
			token := makeToken(t, mt)
			gets := mt.store.gets

			rec, s := mt.load(request(token))
			if !s.reached || s.loggedIn || s.lookupFailed {
				t.Errorf("seen %+v, want an anonymous request, unmarked", s)
			}
			assertNoCookie(t, rec)
			if n := mt.store.gets - gets; n != 1 {
				t.Errorf("%d lookups, want 1", n)
			}
		})
	}
}

// A token past its own absolute expiry is refused by the clock alone: no
// lookup, anonymous, the cookie left alone.
func TestLoadSessionTokenPastItsOwnExpiry(t *testing.T) {
	mt := newMiddlewareTest(t)
	fan := mt.signup(t, uniqueEmail("ended"))
	at := fan.Session.AbsoluteExpiresAt
	mt.sessions.now = func() time.Time { return at }
	gets := mt.store.gets

	rec, s := mt.load(request(fan.Token))
	if !s.reached || s.loggedIn || s.lookupFailed {
		t.Errorf("seen %+v, want an anonymous request, unmarked", s)
	}
	assertNoCookie(t, rec)
	if n := mt.store.gets - gets; n != 0 {
		t.Errorf("%d lookups, want none", n)
	}
}

// A lookup that fails (the database and the cache down) is not a dead
// cookie: the request goes on as anonymous, marked for RequireUser's 503,
// the cookie is kept, and the warning never holds the token. During an
// outage every such request fails alike, so the warning is written once per
// 10 s, with the count of the ones left out.
func TestLoadSessionLookupError(t *testing.T) {
	logs := captureLogs(t)
	mt := newMiddlewareTest(t)
	fan := mt.signup(t, uniqueEmail("down"))
	mt.sessions.store = downStore{mt.repo}
	clock := time.Now()
	mt.mw.lookupFailures = logging.NewThrottled(logging.ThrottleEvery, func() time.Time { return clock })

	rec, s := mt.load(request(fan.Token))
	if !s.reached || s.loggedIn || !s.lookupFailed {
		t.Errorf("seen %+v, want an anonymous request marked lookup failed", s)
	}
	assertNoCookie(t, rec)
	if text := logs.String(); !strings.Contains(text, "session lookup failed") || strings.Contains(text, fan.Token) {
		t.Errorf("log %q, want the warning, without the token", text)
	}

	for range 5 {
		mt.load(request(fan.Token))
	}
	if n := strings.Count(logs.String(), "session lookup failed"); n != 1 {
		t.Errorf("%d warnings for 6 failures within 10 s, want 1", n)
	}
	clock = clock.Add(logging.ThrottleEvery)
	mt.load(request(fan.Token))
	if text := logs.String(); strings.Count(text, "session lookup failed") != 2 || !strings.Contains(text, "skipped=5") {
		t.Errorf("log %q, want a second warning after 10 s, with skipped=5", text)
	}
}

// Sliding still happens: LoadSession goes through Sessions.Lookup, which
// pushes an expiry last pushed over an hour ago.
func TestLoadSessionSlides(t *testing.T) {
	mt := newMiddlewareTest(t)
	fan := mt.signup(t, uniqueEmail("slide"))
	later := time.Now().Add(2 * time.Hour)
	mt.sessions.now = func() time.Time { return later }

	if _, s := mt.load(request(fan.Token)); !s.loggedIn {
		t.Fatalf("seen %+v, want logged in", s)
	}
	got, err := mt.repo.get(ctx, hashToken(fan.Token), fan.User.ID, later)
	if err != nil {
		t.Fatal(err)
	}
	if want := later.Add(testLifetime.Idle); got.ExpiresAt.Sub(want).Abs() > time.Second {
		t.Errorf("expires at %s, want about %s (slid from the later clock)", got.ExpiresAt, want)
	}
}

// RequireUser: a user passes; a failed lookup is 503 with Retry-After; no
// session is 401 unauthenticated, the code and message of
// errUnauthenticated.
func TestRequireUser(t *testing.T) {
	mt := newMiddlewareTest(t)
	reached := false
	h := mt.mw.RequireUser(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	send := func(req *http.Request) *httptest.ResponseRecorder {
		reached = false
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	req := request("")
	if rec := send(req.WithContext(reqctx.WithUserID(req.Context(), 42))); !reached || rec.Code != http.StatusOK {
		t.Errorf("logged in: status %d, reached %v; want passed on", rec.Code, reached)
	}

	failed := send(req.WithContext(context.WithValue(req.Context(), lookupFailedKey, true)))
	if reached || failed.Code != http.StatusServiceUnavailable || !strings.Contains(failed.Body.String(), `"service_unavailable"`) {
		t.Errorf("lookup failed: status %d, reached %v, body %s; want 503 service_unavailable", failed.Code, reached, failed.Body)
	}
	if retry := failed.Header().Get("Retry-After"); retry != "5" {
		t.Errorf("lookup failed: Retry-After %q, want 5", retry)
	}

	over := send(req.WithContext(context.WithValue(req.Context(), overReadCapKey, 42*time.Second)))
	if reached || over.Code != http.StatusTooManyRequests || !strings.Contains(over.Body.String(), `"rate_limited"`) {
		t.Errorf("over the read cap: status %d, reached %v, body %s; want 429 rate_limited", over.Code, reached, over.Body)
	}
	if retry := over.Header().Get("Retry-After"); retry != "42" {
		t.Errorf("over the read cap: Retry-After %q, want 42", retry)
	}

	anonymous := send(req)
	if reached || anonymous.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: status %d, reached %v; want 401", anonymous.Code, reached)
	}
	e, _ := apperr.As(errUnauthenticated)
	if body := anonymous.Body.String(); !strings.Contains(body, `"code":"`+e.Code+`"`) || !strings.Contains(body, `"message":"`+e.Message+`"`) {
		t.Errorf("anonymous: body %s, want errUnauthenticated's code %q and message %q", body, e.Code, e.Message)
	}
}

// The whole chain on a protected route: no cookie, a dead cookie (left
// alone) and a failed lookup each stop at RequireUser with their own
// answer.
func TestLoadSessionThenRequireUser(t *testing.T) {
	mt := newMiddlewareTest(t)
	fan := mt.signup(t, uniqueEmail("chain"))
	h := mt.mw.LoadSession(mt.mw.RequireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
	send := func(cookie string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, request(cookie))
		return rec
	}

	if rec := send(fan.Token); rec.Code != http.StatusNoContent {
		t.Errorf("a session: status %d, want 204", rec.Code)
	}
	if rec := send(""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no cookie: status %d, want 401", rec.Code)
	}
	dead := unstoredToken(mt.sessions.tokens, 42)
	rec := send(dead)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("a dead cookie: status %d, want 401", rec.Code)
	}
	assertNoCookie(t, rec)

	captureLogs(t)
	mt.sessions.store = downStore{mt.repo}
	if rec := send(fan.Token); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("lookup failed: status %d, want 503", rec.Code)
	}
}

// A login from a browser with a dead cookie gets exactly one Set-Cookie:
// the new session's. LoadSession adds nothing.
func TestLoginWithADeadCookieEndsWithTheNewSession(t *testing.T) {
	mt := newMiddlewareTest(t)
	email := uniqueEmail("relogin")
	mt.signup(t, email)
	dead := unstoredToken(mt.sessions.tokens, 42)

	rec := mt.login(t, email, dead)
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("Set-Cookie %v, want one", rec.Header().Values("Set-Cookie"))
	}
	if cookies[0].MaxAge <= 0 || !authentic(mt.sessions.tokens, cookies[0].Value) {
		t.Errorf("cookie %+v, want the new session", cookies[0])
	}
	if _, err := mt.sessions.Lookup(ctx, cookies[0].Value); err != nil {
		t.Errorf("the new session: %v", err)
	}
}

// login sends a login for email through LoadSession, with cookie as the
// session cookie when it isn't "", and checks it answered 200.
func (mt middlewareTest) login(t *testing.T, email, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"email":"` + email + `","password":"` + goodPassword + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req = req.WithContext(reqctx.WithClientIP(req.Context(), netip.MustParseAddr(clientIP)))
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: SessionCookie, Value: cookie})
	}
	rec := httptest.NewRecorder()
	mt.mw.LoadSession(http.HandlerFunc(NewHandler(mt.svc).Login)).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login: status %d, body %s", rec.Code, rec.Body)
	}
	return rec
}

// The review's race: a request sent with the old cookie (a seat-map poll)
// is still in flight while the fan logs in again, which ends the old
// session. That request finds no session, and must not send a clearing
// Set-Cookie: arriving after the login's response, it would delete the new
// cookie and log the fan out right after logging in.
func TestInFlightRequestCantUndoARelogin(t *testing.T) {
	mt := newMiddlewareTest(t)
	email := uniqueEmail("race")
	old := mt.signup(t, email).Token

	newToken := sessionCookieOf(t, mt.login(t, email, old)).Value
	rec, s := mt.load(request(old)) // the poll, answered after the login
	if !s.reached || s.loggedIn || s.lookupFailed {
		t.Errorf("the poll: seen %+v, want an anonymous request", s)
	}
	assertNoCookie(t, rec)
	if _, s := mt.load(request(newToken)); !s.loggedIn {
		t.Errorf("the new cookie: seen %+v, want logged in", s)
	}
}

// Past the read cap (only reachable while the cache doesn't answer),
// LoadSession reads nothing, logs the user_id (never the token), and lets
// the request go on as anonymous, marked for RequireUser's 429: public
// routes, login and logout keep working for the fan (decided 2026-11-26,
// after review).
func TestLoadSessionOverTheReadCap(t *testing.T) {
	logs := captureLogs(t)
	mt := newMiddlewareTest(t)
	fan := mt.signup(t, uniqueEmail("cap"))
	limited, err := newReadLimitedStore(mt.store, SessionReadLimit{Limiter: ratelimit.NewMemory(10), Rule: ratelimit.Rule{Limit: 2, Per: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	mt.sessions.store = limited
	gets := mt.store.gets

	for i := range 2 {
		if _, s := mt.load(request(fan.Token)); !s.loggedIn {
			t.Fatalf("request %d: seen %+v, want logged in", i+1, s)
		}
	}
	rec, s := mt.load(request(fan.Token))
	if !s.reached || s.loggedIn || s.lookupFailed || !s.overReadCap {
		t.Errorf("over the cap: seen %+v, want an anonymous request marked over the read cap", s)
	}
	assertNoCookie(t, rec)
	if n := mt.store.gets - gets; n != 2 {
		t.Errorf("%d Postgres reads, want 2", n)
	}
	text := logs.String()
	if !strings.Contains(text, "per-user cap") || !strings.Contains(text, "user_id="+strconv.FormatInt(fan.User.ID, 10)) || strings.Contains(text, fan.Token) {
		t.Errorf("log %q, want the warning with the fan's user_id, without the token", text)
	}

	// On a protected route, RequireUser answers 429 with the cap's
	// Retry-After, never 401 (which would log the fan out); behind the
	// metrics middleware (as the API wires it), the refusal is counted
	// under the cap's rule.
	reg := prometheus.NewRegistry()
	rec = httptest.NewRecorder()
	metrics.NewHTTP(reg).Middleware(mt.mw.LoadSession(mt.mw.RequireUser(http.NotFoundHandler()))).ServeHTTP(rec, request(fan.Token))
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"rate_limited"`) {
		t.Errorf("protected route: status %d, body %s; want 429 rate_limited", rec.Code, rec.Body)
	}
	if retry := rec.Header().Get("Retry-After"); retry == "" || retry == "0" {
		t.Errorf("Retry-After %q, want the seconds until the next read", retry)
	}
	refusals := map[string]float64{}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "rate_limit_refusals_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "rule" {
					refusals[l.GetValue()] += m.GetCounter().GetValue()
				}
			}
		}
	}
	if want := map[string]float64{sessionReadsRule: 1}; !maps.Equal(refusals, want) {
		t.Errorf("rate_limit_refusals_total by rule = %v, want %v", refusals, want)
	}
}
