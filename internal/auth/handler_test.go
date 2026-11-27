package auth

// The endpoints over HTTP, on the real Postgres (skipped without
// DATABASE_URL): status codes, bodies and the cookie's attributes.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// call sends a JSON body to one of the handler's endpoints, with cookie as
// the session cookie when it isn't "".
func call(h http.HandlerFunc, body, cookie string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: SessionCookie, Value: cookie})
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// sessionCookieOf returns the Set-Cookie for the session, or fails.
func sessionCookieOf(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == SessionCookie {
			return c
		}
	}
	t.Fatalf("no %s cookie in %v", SessionCookie, rec.Header().Values("Set-Cookie"))
	return nil
}

func signupBody(email string) string {
	return `{"email":"` + email + `","password":"` + goodPassword + `","first_name":"Test","last_name":"Fan"}`
}

// Signup answers 201 with the user, and the session only in the cookie,
// with every attribute agreed: HttpOnly, Secure, SameSite=Strict, Path=/,
// no Domain, and kept until the session's 30-day limit.
func TestSignupEndpoint(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	email := uniqueEmail("http")

	rec := call(h.Signup, signupBody("  "+strings.ToUpper(email)+" "), "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	var body struct {
		User map[string]any `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.User["email"] != email {
		t.Errorf("email %v, want it trimmed and lowercased: %s", body.User["email"], email)
	}
	for _, field := range []string{"user_id", "email", "first_name", "last_name", "created_at"} {
		if _, ok := body.User[field]; !ok {
			t.Errorf("the user has no %s: %v", field, body.User)
		}
	}

	c := sessionCookieOf(t, rec)
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" {
		t.Errorf("cookie %+v, want HttpOnly, Secure, SameSite=Strict, Path=/ and no Domain", c)
	}
	if want := int(testLifetime.Absolute.Seconds()); c.MaxAge < want-5 || c.MaxAge > want {
		t.Errorf("Max-Age %d, want about %d (the 30-day limit)", c.MaxAge, want)
	}
	if text := rec.Body.String(); strings.Contains(text, c.Value) || strings.Contains(text, "argon2") || strings.Contains(text, goodPassword) {
		t.Errorf("the body holds the token, the hash or the password: %s", text)
	}
}

// Every problem is reported together, by field; a non-JSON body is 415.
func TestSignupEndpointRefusesBadInput(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)

	rec := call(h.Signup, `{"email":"not-an-email","password":"short","first_name":"","last_name":"Fan"}`, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
	for _, field := range []string{`"email"`, `"password"`, `"first_name"`} {
		if !strings.Contains(rec.Body.String(), field) {
			t.Errorf("no problem reported for %s: %s", field, rec.Body)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(signupBody(uniqueEmail("form"))))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	form := httptest.NewRecorder()
	h.Signup(form, req)
	if form.Code != http.StatusUnsupportedMediaType {
		t.Errorf("a form body: status %d, want 415", form.Code)
	}
}

func TestSignupEndpointTakenEmailIs409(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	email := uniqueEmail("dup")
	call(h.Signup, signupBody(email), "")

	if rec := call(h.Signup, signupBody(email), ""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"email_taken"`) {
		t.Errorf("status %d, body %s; want 409 email_taken", rec.Code, rec.Body)
	}
}

// Login: 200 and a new cookie; a wrong password 401; the 5th failure 429
// with Retry-After.
func TestLoginEndpoint(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	email := uniqueEmail("http-login")
	call(h.Signup, signupBody(email), "")

	rec := call(h.Login, `{"email":"`+email+`","password":"`+goodPassword+`"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	sessionCookieOf(t, rec)

	wrong := `{"email":"` + email + `","password":"a wrong password"}`
	for i := 1; i <= 4; i++ {
		if rec := call(h.Login, wrong, ""); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"invalid_credentials"`) {
			t.Fatalf("failure %d: status %d, body %s", i, rec.Code, rec.Body)
		}
	}
	locked := call(h.Login, wrong, "")
	if locked.Code != http.StatusTooManyRequests || !strings.Contains(locked.Body.String(), `"login_locked"`) {
		t.Fatalf("5th failure: status %d, body %s; want 429 login_locked", locked.Code, locked.Body)
	}
	if retry := locked.Header().Get("Retry-After"); retry == "" || retry == "0" {
		t.Errorf("Retry-After %q, want the seconds left", retry)
	}
}

// Login never applies the password rules: only that both fields are there.
func TestLoginEndpointChecksOnlyThatBothFieldsAreThere(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)

	if rec := call(h.Login, `{"email":"","password":""}`, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("empty fields: status %d, want 400", rec.Code)
	}
	// A short password is simply wrong (401), never "must be 15 characters".
	rec := call(h.Login, `{"email":"`+uniqueEmail("short")+`","password":"short"}`, "")
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "15") {
		t.Errorf("status %d, body %s; want a plain 401", rec.Code, rec.Body)
	}
}

// Login over HTTP: a non-JSON body is 415; a password over the byte cap is
// 400 (it can't be anyone's); every hashing slot busy is 429 server_busy
// with Retry-After: 1.
func TestLoginEndpointRefusals(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	email := uniqueEmail("http-refusals")
	call(h.Signup, signupBody(email), "")
	login := `{"email":"` + email + `","password":"` + goodPassword + `"}`

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(login))
	req.Header.Set("Content-Type", "text/plain")
	form := httptest.NewRecorder()
	h.Login(form, req)
	if form.Code != http.StatusUnsupportedMediaType || !strings.Contains(form.Body.String(), `"unsupported_media_type"`) {
		t.Errorf("a text body: status %d, body %s; want 415", form.Code, form.Body)
	}

	long := call(h.Login, `{"email":"`+email+`","password":"`+strings.Repeat("a", maxPasswordBytes+1)+`"}`, "")
	if long.Code != http.StatusBadRequest || !strings.Contains(long.Body.String(), `"password"`) {
		t.Errorf("an over-long password: status %d, body %s; want 400 on the password", long.Code, long.Body)
	}

	var releases []func()
	for range 4 { // all of the test hasher's slots
		release, _ := st.hasher.acquire()
		releases = append(releases, release)
	}
	busy := call(h.Login, login, "")
	for _, release := range releases {
		release()
	}
	if busy.Code != http.StatusTooManyRequests || !strings.Contains(busy.Body.String(), `"server_busy"`) {
		t.Errorf("hashing busy: status %d, body %s; want 429 server_busy", busy.Code, busy.Body)
	}
	if retry := busy.Header().Get("Retry-After"); retry != "1" {
		t.Errorf("Retry-After %q, want 1", retry)
	}
}

// A signup field refused by its own rule isn't used by the password's
// own-words check (which normalizes it): the problems are still all
// reported, and a huge name costs nothing more than its length check.
func TestSignupEndpointHugeName(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	huge := strings.Repeat("ﷺ", 300_000) // under the 1 MB body limit
	rec := call(h.Signup, `{"email":"`+uniqueEmail("huge")+`","password":"`+goodPassword+`","first_name":"`+huge+`","last_name":"Fan"}`, "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"first_name"`) || strings.Contains(rec.Body.String(), `"password"`) {
		t.Errorf("status %d, body %.200s; want 400 on first_name only", rec.Code, rec.Body)
	}
}

// Logout answers 204 and an expired cookie, with or without a session.
func TestLogoutEndpoints(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	email := uniqueEmail("http-logout")
	token := sessionCookieOf(t, call(h.Signup, signupBody(email), "")).Value

	for name, cookie := range map[string]string{"no cookie": "", "an unknown cookie": "x", "a session": token} {
		rec := call(h.Logout, "", cookie)
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s: status %d, want 204", name, rec.Code)
		}
		if c := sessionCookieOf(t, rec); c.MaxAge >= 0 || c.Value != "" || !c.Secure || c.Path != "/" {
			t.Errorf("%s: cookie %+v, want it expired, with the same attributes", name, c)
		}
	}

}

// Logout-all reads the fan from the context (RequireUser has let the
// request through): every session of theirs ends, 204 and an expired
// cookie. Without a user in the context (a route mounted without
// RequireUser), it refuses with 401 itself.
func TestLogoutAllEndpoint(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	email := uniqueEmail("http-logout-all")
	fan := st.signup(t, email)
	other, _ := st.svc.Login(ctx, LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.7"})

	if rec := call(h.LogoutAll, "", fan.Token); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"unauthenticated"`) {
		t.Errorf("no user in the context, even with a cookie: status %d, body %s; want 401", rec.Code, rec.Body)
	}

	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req = req.WithContext(reqctx.WithUserID(req.Context(), fan.User.ID))
	rec := httptest.NewRecorder()
	h.LogoutAll(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status %d, body %s; want 204", rec.Code, rec.Body)
	}
	if c := sessionCookieOf(t, rec); c.MaxAge >= 0 || c.Value != "" {
		t.Errorf("cookie %+v, want it expired", c)
	}
	for name, token := range map[string]string{"this device": fan.Token, "another device": other.Token} {
		if _, err := st.sessions.Lookup(ctx, token); !errors.Is(err, ErrNoSession) {
			t.Errorf("%s: %v, want logged out", name, err)
		}
	}
}

// The cookie's Max-Age follows the session's absolute limit, also when the
// session is older (a login always starts a new one, but the arithmetic
// must hold for any session).
func TestSessionCookieMaxAge(t *testing.T) {
	h := &Handler{now: func() time.Time { return t0 }}
	rec := httptest.NewRecorder()
	h.setSessionCookie(rec, LoggedIn{Token: "t", Session: Session{AbsoluteExpiresAt: t0.Add(90 * time.Minute)}})
	if c := sessionCookieOf(t, rec); c.MaxAge != 5400 {
		t.Errorf("Max-Age %d, want 5400 (90 minutes)", c.MaxAge)
	}
}

// An unknown email and a wrong password for a real one get the same
// answer over HTTP: status, headers and body (all but the request ID).
// The ceiling counts only real accounts now (2026-11-27), and that must
// not show under the ceiling.
func TestLoginEndpointUnknownEmailLooksLikeAWrongPassword(t *testing.T) {
	st := newServiceTest(t)
	h := NewHandler(st.svc)
	realEmail := uniqueEmail("real")
	st.signup(t, realEmail)

	send := func(email, password string) *httptest.ResponseRecorder {
		body := `{"email":"` + email + `","password":"` + password + `"}`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(reqctx.WithClientIP(req.Context(), netip.MustParseAddr("203.0.113.7")))
		rec := httptest.NewRecorder()
		h.Login(rec, req)
		return rec
	}
	wrong := send(realEmail, "a wrong password, long enough")
	unknown := send(uniqueEmail("nobody"), "a wrong password, long enough")

	if wrong.Code != http.StatusUnauthorized || unknown.Code != wrong.Code {
		t.Errorf("status: wrong password %d, unknown email %d; want 401 both", wrong.Code, unknown.Code)
	}
	if w, u := wrong.Body.String(), unknown.Body.String(); w != u {
		t.Errorf("bodies differ:\n wrong password %s\n unknown email  %s", w, u)
	}
	if w, u := wrong.Header(), unknown.Header(); len(w) != len(u) {
		t.Errorf("headers differ: %v vs %v", w, u)
	} else {
		for k, v := range w {
			if strings.Join(u[k], ",") != strings.Join(v, ",") {
				t.Errorf("header %s: %q vs %q", k, v, u[k])
			}
		}
	}
}

// Login over HTTP with the challenge ceiling: over it, 429
// login_challenge_required without Retry-After; the same login with
// challenge_token logs in, and the verifier gets the token and the
// client's address; a challenge_token over 2048 bytes is 400.
func TestLoginEndpointChallenge(t *testing.T) {
	spy := &spyChallenges{ok: true}
	st := newCeilingTest(t, spy)
	h := NewHandler(st.svc)
	email := uniqueEmail("endpoint")
	st.signup(t, email)
	st.failFromManyIPs(t, email, 3)

	send := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(reqctx.WithClientIP(req.Context(), netip.MustParseAddr("203.0.113.7")))
		rec := httptest.NewRecorder()
		h.Login(rec, req)
		return rec
	}
	login := `{"email":"` + email + `","password":"` + goodPassword + `"`

	rec := send(login + `}`)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"login_challenge_required"`) {
		t.Fatalf("no challenge: status %d, body %s; want 429 login_challenge_required", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After %q, want none", got)
	}

	if rec := send(login + `,"challenge_token":"` + strings.Repeat("x", 2049) + `"}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), `"challenge_token"`) {
		t.Errorf("an over-long token: status %d, body %s; want 400 naming challenge_token", rec.Code, rec.Body)
	}
	if rec := send(login + `,"challenge_token":"solved"}`); rec.Code != http.StatusOK {
		t.Fatalf("with the challenge: status %d, body %s; want 200", rec.Code, rec.Body)
	}
	if len(spy.calls) != 1 || spy.calls[0] != "solved@203.0.113.7" {
		t.Errorf("verifier calls %v, want the token and the client's address", spy.calls)
	}
}
