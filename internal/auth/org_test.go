package auth

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// A fan token never verifies as an organizer token, nor the reverse,
// though both are signed with the same secret (D2 A: their own tag
// context).
func TestFanAndOrganizerTokensNeverCross(t *testing.T) {
	fan, err := newTokenSignerFor(testTokenSecret, tokenTagContext)
	if err != nil {
		t.Fatal(err)
	}
	org, err := newTokenSignerFor(testTokenSecret, orgTokenTagContext)
	if err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().Add(time.Hour)
	fanToken, _ := fan.newToken(7, expiry)
	orgToken, _ := org.newToken(7, expiry)
	if _, ok := fan.parse(fanToken); !ok {
		t.Fatal("a fan token doesn't verify as a fan token")
	}
	if _, ok := org.parse(orgToken); !ok {
		t.Fatal("an organizer token doesn't verify as an organizer token")
	}
	if _, ok := org.parse(fanToken); ok {
		t.Error("a fan token verifies as an organizer token")
	}
	if _, ok := fan.parse(orgToken); ok {
		t.Error("an organizer token verifies as a fan token")
	}
}

// orgTest is a serviceTest with organizer login enabled on the same
// transaction.
type orgTest struct {
	serviceTest
	orgSessions *Sessions
}

func newOrgTest(t *testing.T) orgTest {
	t.Helper()
	return newOrgTestWithCache(t, nil)
}

// newOrgTestWithCache is newOrgTest with both kinds of session cached in
// cache (nil: none), to see the markers a change writes.
func newOrgTestWithCache(t *testing.T, cache SessionCache) orgTest {
	t.Helper()
	st := newServiceTest(t)
	if cache != nil {
		fan, err := NewSessions(st.repo, cache, testReadLimit(), testLifetime, testTokenSecret, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		st.sessions, st.svc.sessions = fan, fan
	}
	sessions, err := NewOrgSessions(st.repo, cache, testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.svc.EnableOrganizerLogin(sessions); err != nil {
		t.Fatal(err)
	}
	return orgTest{serviceTest: st, orgSessions: sessions}
}

// org creates an organization and returns its ID.
func (ot orgTest) org(t *testing.T, name string) int64 {
	t.Helper()
	id, err := ot.queries.CreateOrganization(ctx, name+"-"+uniqueEmail("org"))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (ot orgTest) member(t *testing.T, orgID, userID int64, role string) {
	t.Helper()
	if _, err := ot.queries.AddMember(ctx, db.AddMemberParams{OrgID: orgID, UserID: userID, MemberRole: role}); err != nil {
		t.Fatal(err)
	}
}

func (ot orgTest) orgLogin(email string, orgID int64) (OrgLoggedIn, error) {
	return ot.svc.OrgLogin(ctx, OrgLoginInput{
		LoginInput: LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.9"}, OrgID: orgID,
	})
}

// The organizer login picks the organization (M3): none → 403
// not_an_organizer; one → it; several without org_id → 409
// organization_required with the list; org_id of another → 403
// not_a_member; org_id of one of theirs → that one, with the role.
func TestOrgLoginChoosesTheOrganization(t *testing.T) {
	ot := newOrgTest(t)
	email := uniqueEmail("staff")
	fan := ot.signup(t, email)

	if _, err := ot.orgLogin(email, 0); errCode(err) != "not_an_organizer" {
		t.Fatalf("no membership: err = %v, want not_an_organizer", err)
	}

	first := ot.org(t, "First")
	ot.member(t, first, fan.User.ID, RoleManager)
	got, err := ot.orgLogin(email, 0)
	if err != nil {
		t.Fatalf("one membership: %v", err)
	}
	if got.Organization.OrgID != first || got.Organization.Role != RoleManager || got.Session.OrgID != first || got.Token == "" {
		t.Errorf("one membership: got %+v", got)
	}

	second := ot.org(t, "Second")
	ot.member(t, second, fan.User.ID, RoleViewer)
	_, err = ot.orgLogin(email, 0)
	e, ok := apperr.As(err)
	if !ok || e.Code != "organization_required" {
		t.Fatalf("two memberships, no org_id: err = %v, want organization_required", err)
	}
	if orgs, _ := e.Details["organizations"].([]map[string]any); len(orgs) != 2 {
		t.Errorf("organization_required lists %v, want both organizations", e.Details["organizations"])
	}

	other := ot.org(t, "Other")
	if _, err := ot.orgLogin(email, other); errCode(err) != "not_a_member" {
		t.Errorf("org_id of another organization: err = %v, want not_a_member", err)
	}

	got, err = ot.orgLogin(email, second)
	if err != nil {
		t.Fatalf("org_id given: %v", err)
	}
	if got.Organization.OrgID != second || got.Organization.Role != RoleViewer {
		t.Errorf("org_id given: got %+v, want the second organization as viewer", got.Organization)
	}

	// The session finds its organization and role.
	s, err := ot.orgSessions.Lookup(ctx, got.Token)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if s.UserID != fan.User.ID || s.OrgID != second || s.Role != RoleViewer {
		t.Errorf("Lookup = %+v", s)
	}
	// And it is not a fan session.
	if _, err := ot.sessions.Lookup(ctx, got.Token); !errors.Is(err, ErrNoSession) {
		t.Errorf("the organizer token as a fan session: err = %v, want ErrNoSession", err)
	}
}

// One password, one budget of guesses (D4): wrong passwords on the fan
// login and on the organizer login count together, so 3 + 2 lock the
// email + IP, and both logins answer login_locked.
func TestOrgLoginSharesTheLockoutWithFanLogin(t *testing.T) {
	ot := newOrgTest(t)
	email := uniqueEmail("guessed")
	fan := ot.signup(t, email)
	ot.member(t, ot.org(t, "Guarded"), fan.User.ID, RoleOwner)
	wrong := LoginInput{Email: email, Password: "not the password at all", Client: "203.0.113.9"}

	for i := 0; i < 3; i++ {
		if _, err := ot.svc.Login(ctx, wrong); errCode(err) != "invalid_credentials" {
			t.Fatalf("fan failure %d: err = %v", i+1, err)
		}
	}
	if _, err := ot.svc.OrgLogin(ctx, OrgLoginInput{LoginInput: wrong}); errCode(err) != "invalid_credentials" {
		t.Fatalf("organizer failure 1: err = %v", err)
	}
	if _, err := ot.svc.OrgLogin(ctx, OrgLoginInput{LoginInput: wrong}); errCode(err) != "login_locked" {
		t.Fatalf("the 5th failure (on the organizer login): err = %v, want login_locked", err)
	}
	if _, err := ot.orgLogin(email, 0); errCode(err) != "login_locked" {
		t.Errorf("organizer login with the right password while locked: err = %v, want login_locked", err)
	}
	right := wrong
	right.Password = goodPassword
	if _, err := ot.svc.Login(ctx, right); errCode(err) != "login_locked" {
		t.Errorf("fan login with the right password while locked: err = %v, want login_locked", err)
	}
}

// A right password whose organization choice is refused (not a member, or
// several without org_id) gives its attempt back: it isn't a guess.
func TestOrgLoginRefusalsAreRefunded(t *testing.T) {
	ot := newOrgTest(t)
	email := uniqueEmail("nomember")
	ot.signup(t, email)
	for i := 0; i < 6; i++ {
		if _, err := ot.orgLogin(email, 0); errCode(err) != "not_an_organizer" {
			t.Fatalf("try %d: err = %v, want not_an_organizer (never locked)", i+1, err)
		}
	}
	if n := ot.attemptsSoFar(t, email, "203.0.113.9"); n != 0 {
		t.Errorf("attempts counted = %d, want 0", n)
	}
}

// A session is only created while the person is still a member: a login
// that chose an organization just as the membership ended gets 401
// (CreateOrgSession finds no membership).
func TestOrgSessionNeedsTheMembership(t *testing.T) {
	ot := newOrgTest(t)
	fan := ot.signup(t, uniqueEmail("gone"))
	orgID := ot.org(t, "Left")
	hash, err := ot.repo.passwordHash(ctx, fan.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The organization has members, just not this person: the check is
	// this person's membership, not that the organization has any.
	ot.member(t, orgID, ot.signup(t, uniqueEmail("stays")).User.ID, RoleOwner)
	if _, _, err := ot.orgSessions.CreateForOrg(ctx, fan.User.ID, orgID, hash); !errors.Is(err, errPasswordChanged) {
		t.Errorf("CreateForOrg without a membership: err = %v, want errPasswordChanged", err)
	}
	if _, _, err := ot.orgSessions.Create(ctx, fan.User.ID, hash); err == nil {
		t.Error("Create on organizer sessions: want an error (it needs the organization)")
	}
	if _, _, err := ot.sessions.CreateForOrg(ctx, fan.User.ID, orgID, hash); err == nil {
		t.Error("CreateForOrg on fan sessions: want an error")
	}

	// With the membership, the session carries the role the insert read
	// (CreateOrgSession's RETURNING), not one the caller passes.
	ot.member(t, orgID, fan.User.ID, RoleViewer)
	_, session, err := ot.orgSessions.CreateForOrg(ctx, fan.User.ID, orgID, hash)
	if err != nil {
		t.Fatal(err)
	}
	if session.Role != RoleViewer || session.OrgID != orgID {
		t.Errorf("CreateForOrg's session = %+v, want the viewer role in organization %d", session, orgID)
	}
}

// Ending the membership ends its sessions (the foreign key's cascade, even
// without the code's own delete).
func TestRemovedMembersSessionsEnd(t *testing.T) {
	ot := newOrgTest(t)
	email := uniqueEmail("removed")
	fan := ot.signup(t, email)
	orgID := ot.org(t, "Removing")
	ot.member(t, orgID, fan.User.ID, RoleManager)
	got, err := ot.orgLogin(email, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ot.queries.DeleteMember(ctx, db.DeleteMemberParams{OrgID: orgID, UserID: fan.User.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := ot.orgSessions.Lookup(ctx, got.Token); !errors.Is(err, ErrNoSession) {
		t.Errorf("Lookup after the removal: err = %v, want ErrNoSession", err)
	}
}

// A password change and log out everywhere end the person's organizer
// sessions too (one account, one password).
func TestPasswordChangeAndLogoutAllEndOrganizerSessions(t *testing.T) {
	for name, end := range map[string]func(ot orgTest, userID int64) error{
		"log out everywhere": func(ot orgTest, userID int64) error { return ot.svc.LogoutAll(ctx, userID) },
		"password change": func(ot orgTest, userID int64) error {
			cur, next := goodPassword, "violet harbor lantern quietly"
			_, err := ot.svc.UpdateMe(ctx, userID, UpdateMeInput{CurrentPassword: &cur, NewPassword: &next})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ot := newOrgTest(t)
			email := uniqueEmail("ending")
			fan := ot.signup(t, email)
			ot.member(t, ot.org(t, "A"), fan.User.ID, RoleOwner)
			ot.member(t, ot.org(t, "B"), fan.User.ID, RoleViewer)
			var tokens []string
			for _, ms := range mustMemberships(t, ot, fan.User.ID) {
				got, err := ot.orgLogin(email, ms.OrgID)
				if err != nil {
					t.Fatal(err)
				}
				tokens = append(tokens, got.Token)
			}
			if err := end(ot, fan.User.ID); err != nil {
				t.Fatal(err)
			}
			for i, tok := range tokens {
				if _, err := ot.orgSessions.Lookup(ctx, tok); !errors.Is(err, ErrNoSession) {
					t.Errorf("organizer session %d still valid: err = %v", i, err)
				}
			}
		})
	}
}

func mustMemberships(t *testing.T, ot orgTest, userID int64) []Membership {
	t.Helper()
	ms, err := ot.repo.memberships(ctx, userID)
	if err != nil || len(ms) == 0 {
		t.Fatalf("memberships = %v, %v", ms, err)
	}
	return ms
}

// org_id must be a positive integer when given.
func TestOrgLoginRequestValidate(t *testing.T) {
	zero, neg, one := int64(0), int64(-3), int64(1)
	for name, tt := range map[string]struct {
		id      *int64
		wantErr bool
	}{"absent": {nil, false}, "one": {&one, false}, "zero": {&zero, true}, "negative": {&neg, true}} {
		t.Run(name, func(t *testing.T) {
			r := orgLoginRequest{loginRequest: loginRequest{Email: "a@b.example", Password: "x"}, OrgID: tt.id}
			err := r.Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Validate = %v, want error %v", err, tt.wantErr)
			}
			if err != nil {
				if e, _ := apperr.As(err); e == nil || !strings.Contains(e.Fields["org_id"], "positive") {
					t.Errorf("Validate = %v, want an org_id field problem", err)
				}
			}
		})
	}
}

// Log out everywhere deletes both kinds of session in one transaction: when
// the organizer delete fails, the fan sessions stay too (nothing half
// done), and trying again ends both. On committed data (the pool, cleaned
// up after): inside a test's own rolled-back transaction, a delete made
// outside LogoutAll's transaction would roll back with it and look atomic.
func TestLogoutAllIsOneTransaction(t *testing.T) {
	pool := testPool(t)
	repo := NewRepository(pool)
	sessions, err := NewSessions(repo, nil, testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	orgSessions, err := NewOrgSessions(repo, nil, testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(repo, sessions, newPasswordHasher(cheapParams, 4), ratelimit.NewMemoryLockout(100),
		ratelimit.NewMemoryCeiling(100), testPolicy, []byte(strings.Repeat("k", 32)), DevChallenges{}, testChangeLimit())
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.EnableOrganizerLogin(orgSessions); err != nil {
		t.Fatal(err)
	}
	email := uniqueEmail("everywhere")
	fan, err := svc.Signup(ctx, SignupInput{Email: email, Password: goodPassword, FirstName: "Test", LastName: "Fan"}, "")
	if err != nil {
		t.Fatal(err)
	}
	q := db.New(pool)
	orgID, err := q.CreateOrganization(ctx, "Everywhere-"+email)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM org_sessions WHERE user_id = $1`, fan.User.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, fan.User.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM organization_members WHERE org_id = $1`, orgID)
		_, _ = pool.Exec(ctx, `DELETE FROM organizations WHERE org_id = $1`, orgID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE user_id = $1`, fan.User.ID)
	})
	if _, err := q.AddMember(ctx, db.AddMemberParams{OrgID: orgID, UserID: fan.User.ID, MemberRole: RoleOwner}); err != nil {
		t.Fatal(err)
	}
	org, err := svc.OrgLogin(ctx, OrgLoginInput{LoginInput: LoginInput{Email: email, Password: goodPassword, Client: "203.0.113.9"}})
	if err != nil {
		t.Fatal(err)
	}

	svc.setHooks(testHooks{beforeOrgSessionsDelete: func() error { return errHook }})
	if err := svc.LogoutAll(ctx, fan.User.ID); !errors.Is(err, errHook) {
		t.Fatalf("LogoutAll with the organizer delete failing: err = %v, want errHook", err)
	}
	if _, err := sessions.Lookup(ctx, fan.Token); err != nil {
		t.Errorf("the fan session after the failed logout: %v, want still valid (rolled back)", err)
	}
	if _, err := orgSessions.Lookup(ctx, org.Token); err != nil {
		t.Errorf("the organizer session after the failed logout: %v, want still valid", err)
	}

	svc.setHooks(testHooks{})
	if err := svc.LogoutAll(ctx, fan.User.ID); err != nil {
		t.Fatalf("LogoutAll again: %v", err)
	}
	if _, err := sessions.Lookup(ctx, fan.Token); !errors.Is(err, ErrNoSession) {
		t.Errorf("the fan session after the retry: err = %v, want ErrNoSession", err)
	}
	if _, err := orgSessions.Lookup(ctx, org.Token); !errors.Is(err, ErrNoSession) {
		t.Errorf("the organizer session after the retry: err = %v, want ErrNoSession", err)
	}
}

// A password change and log out everywhere write "deleted" markers under
// the organizer prefix for the organizer sessions they end, so a cached
// organizer session can't outlive them.
func TestEndingOrganizerSessionsMarksThemInTheCache(t *testing.T) {
	for name, end := range map[string]func(ot orgTest, userID int64) error{
		"log out everywhere": func(ot orgTest, userID int64) error { return ot.svc.LogoutAll(ctx, userID) },
		"password change": func(ot orgTest, userID int64) error {
			cur, next := goodPassword, "violet harbor lantern quietly"
			_, err := ot.svc.UpdateMe(ctx, userID, UpdateMeInput{CurrentPassword: &cur, NewPassword: &next})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var log []string
			cache := newFakeSessionCache(&log)
			ot := newOrgTestWithCache(t, cache)
			email := uniqueEmail("marked")
			fan := ot.signup(t, email)
			ot.member(t, ot.org(t, "Marked"), fan.User.ID, RoleManager)
			org, err := ot.orgLogin(email, 0)
			if err != nil {
				t.Fatal(err)
			}
			// Cached by a lookup, as a request would.
			if _, err := ot.orgSessions.Lookup(ctx, org.Token); err != nil {
				t.Fatal(err)
			}
			key := orgSessionCacheKeyPrefix + hex.EncodeToString(hashToken(org.Token))
			if _, ok := cache.data[key]; !ok {
				t.Fatalf("the organizer session isn't cached under %s", key)
			}
			if err := end(ot, fan.User.ID); err != nil {
				t.Fatal(err)
			}
			if got := string(cache.data[key]); got != deletedMarker {
				t.Errorf("cache entry after %s = %q, want the deleted marker", name, got)
			}
			if _, err := ot.orgSessions.Lookup(ctx, org.Token); !errors.Is(err, ErrNoSession) {
				t.Errorf("Lookup after %s: err = %v, want ErrNoSession", name, err)
			}
		})
	}
}

// Logging in again on the organizer side ends the session the browser had
// (OldToken), as the fan login does.
func TestOrgLoginAgainEndsTheOldSession(t *testing.T) {
	ot := newOrgTest(t)
	email := uniqueEmail("again")
	fan := ot.signup(t, email)
	ot.member(t, ot.org(t, "Again"), fan.User.ID, RoleOwner)
	first, err := ot.orgLogin(email, 0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ot.svc.OrgLogin(ctx, OrgLoginInput{LoginInput: LoginInput{
		Email: email, Password: goodPassword, Client: "203.0.113.9", OldToken: first.Token,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ot.orgSessions.Lookup(ctx, first.Token); !errors.Is(err, ErrNoSession) {
		t.Errorf("the old organizer session: err = %v, want ErrNoSession", err)
	}
	if _, err := ot.orgSessions.Lookup(ctx, second.Token); err != nil {
		t.Errorf("the new organizer session: %v", err)
	}
}

// NewOrgSessions signs with the organizer context and NewSessions with the
// fan one: the wiring, not only the signer, keeps the two apart.
func TestNewOrgSessionsUsesTheOrganizerTokenContext(t *testing.T) {
	st := newServiceTest(t)
	org, err := NewOrgSessions(st.repo, nil, testReadLimit(), testLifetime, testTokenSecret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if org.tokens.context != orgTokenTagContext {
		t.Errorf("organizer sessions sign with %q, want %q", org.tokens.context, orgTokenTagContext)
	}
	if st.sessions.tokens.context != tokenTagContext {
		t.Errorf("fan sessions sign with %q, want %q", st.sessions.tokens.context, tokenTagContext)
	}
}

// A cached entry of the wrong kind is unreadable (decodeCachedSession), so
// the lookup falls back to Postgres: an organizer entry without an
// organization or with a role the code doesn't know, or a fan entry that
// has either.
func TestCachedSessionKinds(t *testing.T) {
	exp := `"expires_at":"2030-01-01T00:00:00Z","absolute_expires_at":"2030-01-02T00:00:00Z"`
	for name, tt := range map[string]struct {
		entry string
		org   bool
		ok    bool
	}{
		"organizer":                {`{"user_id":1,"org_id":2,"role":"manager",` + exp + `}`, true, true},
		"organizer without org":    {`{"user_id":1,"role":"owner",` + exp + `}`, true, false},
		"organizer with org_id 0":  {`{"user_id":1,"org_id":0,"role":"owner",` + exp + `}`, true, false},
		"organizer, negative org":  {`{"user_id":1,"org_id":-2,"role":"owner",` + exp + `}`, true, false},
		"organizer, unknown role":  {`{"user_id":1,"org_id":2,"role":"admin",` + exp + `}`, true, false},
		"organizer without role":   {`{"user_id":1,"org_id":2,` + exp + `}`, true, false},
		"fan":                      {`{"user_id":1,` + exp + `}`, false, true},
		"fan with an organization": {`{"user_id":1,"org_id":2,` + exp + `}`, false, false},
		"fan with a role":          {`{"user_id":1,"role":"owner",` + exp + `}`, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := decodeCachedSession([]byte(tt.entry), tt.org); ok != tt.ok {
				t.Errorf("readable = %v, want %v", ok, tt.ok)
			}
		})
	}
}
