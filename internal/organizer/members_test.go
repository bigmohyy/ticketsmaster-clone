package organizer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

var ctx = context.Background()

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	pool, err := database.NewPool(ctx, url, database.DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// testTx is a transaction rolled back when the test ends.
func testTx(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := testPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	return tx
}

// spyMarker records the session hashes it was asked to mark.
type spyMarker struct {
	mu     sync.Mutex
	hashes [][]byte
}

func (s *spyMarker) MarkDeleted(_ context.Context, hashes [][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hashes = append(s.hashes, hashes...)
}

func (s *spyMarker) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.hashes)
}

// tag makes a name unique. It starts with leakTag, so TestMain's leak
// check can tell this package's categories, subcategories and cities from
// other packages' (they run at the same time on the same database).
func tag() string { return fmt.Sprintf("%s%d%x", leakTag, time.Now().UnixNano(), rand.Uint32()) }

func insertID(t *testing.T, conn Conn, sql string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := conn.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return id
}

// user inserts an account (the hash is never checked here) and returns its
// ID and email.
func user(t *testing.T, conn Conn, name string) (int64, string) {
	t.Helper()
	email := name + "-" + tag() + leakDomain
	id := insertID(t, conn, `INSERT INTO users (email, password_hash, first_name, last_name)
		VALUES ($1, 'x', 'Test', 'Member') RETURNING user_id`, email)
	return id, email
}

func org(t *testing.T, conn Conn) int64 {
	t.Helper()
	return insertID(t, conn, `INSERT INTO organizations (org_name) VALUES ($1) RETURNING org_id`, "Org "+tag())
}

func addMember(t *testing.T, conn Conn, orgID, userID int64, role string) {
	t.Helper()
	if _, err := conn.Exec(ctx, `INSERT INTO organization_members (org_id, user_id, member_role) VALUES ($1, $2, $3)`,
		orgID, userID, role); err != nil {
		t.Fatal(err)
	}
}

// orgSession inserts a valid organizer session for the member and returns
// its token hash.
func orgSession(t *testing.T, conn Conn, orgID, userID int64) []byte {
	t.Helper()
	hash := make([]byte, 32)
	for i := range hash {
		hash[i] = byte(rand.Uint32())
	}
	if _, err := conn.Exec(ctx, `INSERT INTO org_sessions (token_hash, user_id, org_id, created_at, expires_at, absolute_expires_at)
		VALUES ($1, $2, $3, now(), now() + interval '1 hour', now() + interval '1 day')`, hash, userID, orgID); err != nil {
		t.Fatal(err)
	}
	return hash
}

func sessionsOf(t *testing.T, conn Conn, orgID, userID int64) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM org_sessions WHERE org_id = $1 AND user_id = $2`, orgID, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func code(err error) string {
	if e, ok := apperr.As(err); ok {
		return e.Code
	}
	return ""
}

func TestAddMember(t *testing.T) {
	tx := testTx(t)
	members := NewMembers(NewRepository(tx), &spyMarker{})
	orgID := org(t, tx)
	owner, _ := user(t, tx, "owner")
	addMember(t, tx, orgID, owner, auth.RoleOwner)
	_, email := user(t, tx, "newcomer")

	got, err := members.Add(ctx, orgID, "  "+email+" ", auth.RoleManager)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if got.Email != email || got.Role != auth.RoleManager {
		t.Errorf("Add = %+v", got)
	}
	if _, err := members.Add(ctx, orgID, email, auth.RoleViewer); code(err) != "member_exists" {
		t.Errorf("adding again: err = %v, want member_exists", err)
	}
	// An unknown role is refused by the service itself, not only by the
	// handler's Validate (another caller must not reach the CHECK's 500).
	if _, err := members.Add(ctx, orgID, email, "boss"); code(err) != "validation_failed" {
		t.Errorf("Add with an unknown role: err = %v, want validation_failed", err)
	}
	if _, err := members.ChangeRole(ctx, orgID, owner, "boss"); code(err) != "validation_failed" {
		t.Errorf("ChangeRole to an unknown role: err = %v, want validation_failed", err)
	}
	if _, err := members.Add(ctx, orgID, "nobody-"+tag()+"@test.invalid", auth.RoleViewer); code(err) != "user_not_found" {
		t.Errorf("unknown email: err = %v, want user_not_found", err)
	}
	list, err := members.List(ctx, orgID)
	if err != nil || len(list) != 2 || list[0].UserID != owner {
		t.Errorf("List = %+v, %v; want the owner, then the newcomer", list, err)
	}
	// Another organization's list doesn't show them.
	if list, _ := members.List(ctx, org(t, tx)); len(list) != 0 {
		t.Errorf("another organization lists %d members, want 0", len(list))
	}
}

// Changing a role ends that member's organizer sessions for this
// organization only, and marks them in the cache; setting the same role
// ends nothing.
func TestChangeRoleEndsTheMembersSessions(t *testing.T) {
	tx := testTx(t)
	spy := &spyMarker{}
	members := NewMembers(NewRepository(tx), spy)
	orgID, otherOrg := org(t, tx), org(t, tx)
	owner, _ := user(t, tx, "owner")
	staff, _ := user(t, tx, "staff")
	addMember(t, tx, orgID, owner, auth.RoleOwner)
	addMember(t, tx, orgID, staff, auth.RoleViewer)
	addMember(t, tx, otherOrg, staff, auth.RoleViewer)
	orgSession(t, tx, orgID, staff)
	orgSession(t, tx, orgID, staff)
	orgSession(t, tx, otherOrg, staff)

	if _, err := members.ChangeRole(ctx, orgID, staff, auth.RoleViewer); err != nil || spy.count() != 0 {
		t.Fatalf("same role: err = %v, marked %d; want nothing ended", err, spy.count())
	}
	got, err := members.ChangeRole(ctx, orgID, staff, auth.RoleManager)
	if err != nil || got.Role != auth.RoleManager {
		t.Fatalf("ChangeRole = %+v, %v", got, err)
	}
	if n := sessionsOf(t, tx, orgID, staff); n != 0 {
		t.Errorf("sessions left in this organization = %d, want 0", n)
	}
	if n := sessionsOf(t, tx, otherOrg, staff); n != 1 {
		t.Errorf("sessions in the other organization = %d, want 1 (untouched)", n)
	}
	if spy.count() != 2 {
		t.Errorf("marked %d sessions in the cache, want 2", spy.count())
	}
	if _, err := members.ChangeRole(ctx, orgID, 999_999_999, auth.RoleViewer); code(err) != "member_not_found" {
		t.Errorf("unknown member: err = %v, want member_not_found", err)
	}
}

// An organization keeps at least one owner: the last owner can't be
// demoted or removed; with two, one can.
func TestLastOwnerStays(t *testing.T) {
	tx := testTx(t)
	members := NewMembers(NewRepository(tx), &spyMarker{})
	orgID := org(t, tx)
	first, _ := user(t, tx, "first")
	addMember(t, tx, orgID, first, auth.RoleOwner)

	if _, err := members.ChangeRole(ctx, orgID, first, auth.RoleManager); code(err) != "last_owner" {
		t.Errorf("demoting the last owner: err = %v, want last_owner", err)
	}
	if err := members.Remove(ctx, orgID, first); code(err) != "last_owner" {
		t.Errorf("removing the last owner: err = %v, want last_owner", err)
	}

	second, _ := user(t, tx, "second")
	addMember(t, tx, orgID, second, auth.RoleOwner)
	orgSession(t, tx, orgID, first)
	if err := members.Remove(ctx, orgID, first); err != nil {
		t.Fatalf("removing one of two owners: %v", err)
	}
	if n := sessionsOf(t, tx, orgID, first); n != 0 {
		t.Errorf("the removed member's sessions = %d, want 0", n)
	}
	if err := members.Remove(ctx, orgID, first); code(err) != "member_not_found" {
		t.Errorf("removing again: err = %v, want member_not_found", err)
	}
}

// Two owners demoting each other at the same moment: the organization's
// row lock makes them run one after the other, so exactly one succeeds and
// the other gets last_owner. Without the lock both would see two owners
// and the organization would end with none.
func TestOwnersDemotingEachOtherKeepOne(t *testing.T) {
	pool := testPool(t)
	orgID := org(t, pool)
	a, _ := user(t, pool, "owner-a")
	b, _ := user(t, pool, "owner-b")
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM organization_members WHERE org_id = $1`, orgID)
		_, _ = pool.Exec(ctx, `DELETE FROM organizations WHERE org_id = $1`, orgID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE user_id IN ($1, $2)`, a, b)
	})
	addMember(t, pool, orgID, a, auth.RoleOwner)
	addMember(t, pool, orgID, b, auth.RoleOwner)
	members := NewMembers(NewRepository(pool), &spyMarker{})

	errs := make([]error, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, target := range []int64{a, b} {
		wg.Go(func() {
			<-start
			_, errs[i] = members.ChangeRole(ctx, orgID, target, auth.RoleManager)
		})
	}
	close(start)
	wg.Wait()

	ok, lastOwner := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case code(err) == "last_owner":
			lastOwner++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || lastOwner != 1 {
		t.Errorf("succeeded %d, last_owner %d; want 1 and 1", ok, lastOwner)
	}
	var owners int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM organization_members WHERE org_id = $1 AND member_role = 'owner'`, orgID).Scan(&owners); err != nil {
		t.Fatal(err)
	}
	if owners != 1 {
		t.Errorf("owners left = %d, want 1", owners)
	}
}

func TestCreateOrganization(t *testing.T) {
	tx := testTx(t)
	repo := NewRepository(tx)
	ownerID, email := user(t, tx, "founder")
	orgID, err := CreateOrganization(ctx, repo, "  Founded "+tag()+" ", email)
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	m, err := repo.member(ctx, orgID, ownerID)
	if err != nil || m.Role != auth.RoleOwner {
		t.Errorf("the founder = %+v, %v; want an owner", m, err)
	}
	if _, err := CreateOrganization(ctx, repo, "Nobody's "+tag(), "nobody-"+tag()+"@test.invalid"); err == nil {
		t.Error("an unknown owner email: want an error")
	}
	if _, err := CreateOrganization(ctx, repo, "   ", email); err == nil {
		t.Error("a blank name: want an error")
	}
	// A taken name says so (org_name is unique), not a raw database error.
	name := "Twice " + tag()
	if _, err := CreateOrganization(ctx, repo, name, email); err != nil {
		t.Fatal(err)
	}
	_, err = CreateOrganization(ctx, repo, name, email)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("a taken name: err = %v, want \"already exists\"", err)
	}
}

// MakeOwner (cmd/orgadmin add-owner) adds a newcomer as an owner, promotes
// an existing member (ending their organizer sessions for this
// organization, marked in the cache), leaves an owner alone, and names an
// unknown organization or email clearly.
func TestMakeOwner(t *testing.T) {
	tx := testTx(t)
	spy := &spyMarker{}
	members := NewMembers(NewRepository(tx), spy)
	orgID := org(t, tx)
	_, newcomer := user(t, tx, "newcomer")
	staff, staffEmail := user(t, tx, "staff")
	addMember(t, tx, orgID, staff, auth.RoleViewer)
	orgSession(t, tx, orgID, staff)

	got, changed, err := members.MakeOwner(ctx, orgID, " "+newcomer+" ")
	if err != nil || !changed || got.Role != auth.RoleOwner || got.Email != newcomer {
		t.Fatalf("a newcomer: %+v, changed %v, %v; want added as owner", got, changed, err)
	}
	got, changed, err = members.MakeOwner(ctx, orgID, staffEmail)
	if err != nil || !changed || got.Role != auth.RoleOwner {
		t.Fatalf("a viewer: %+v, changed %v, %v; want promoted to owner", got, changed, err)
	}
	if n := sessionsOf(t, tx, orgID, staff); n != 0 || spy.count() != 1 {
		t.Errorf("after the promotion: %d sessions left, %d marked; want 0 and 1", n, spy.count())
	}
	if _, changed, err := members.MakeOwner(ctx, orgID, staffEmail); err != nil || changed {
		t.Errorf("an owner already: changed %v, %v; want no change", changed, err)
	}
	if _, _, err := members.MakeOwner(ctx, 999_999_999, staffEmail); code(err) != "organization_not_found" {
		t.Errorf("an unknown organization: err = %v, want organization_not_found", err)
	}
	if _, _, err := members.MakeOwner(ctx, orgID, "nobody-"+tag()+"@test.invalid"); code(err) != "user_not_found" {
		t.Errorf("an unknown email: err = %v, want user_not_found", err)
	}
}

// A person in two organizations: a role change or a removal in one leaves
// their membership, role and sessions in the other as they were.
func TestChangesStayInTheirOrganization(t *testing.T) {
	tx := testTx(t)
	members := NewMembers(NewRepository(tx), &spyMarker{})
	orgID, otherOrg := org(t, tx), org(t, tx)
	staff, _ := user(t, tx, "two-orgs")
	addMember(t, tx, orgID, staff, auth.RoleViewer)
	addMember(t, tx, otherOrg, staff, auth.RoleManager)
	orgSession(t, tx, otherOrg, staff)
	unchanged := func(step string) {
		t.Helper()
		m, err := NewRepository(tx).member(ctx, otherOrg, staff)
		if err != nil || m.Role != auth.RoleManager {
			t.Errorf("after %s: the other membership = %+v, %v; want manager", step, m, err)
		}
		if n := sessionsOf(t, tx, otherOrg, staff); n != 1 {
			t.Errorf("after %s: sessions in the other organization = %d, want 1", step, n)
		}
	}
	if _, err := members.ChangeRole(ctx, orgID, staff, auth.RoleOwner); err != nil {
		t.Fatal(err)
	}
	unchanged("the role change")
	owner2, _ := user(t, tx, "owner2")
	addMember(t, tx, orgID, owner2, auth.RoleOwner)
	if err := members.Remove(ctx, orgID, staff); err != nil {
		t.Fatal(err)
	}
	unchanged("the removal")
}

// A removal writes "deleted" markers for the member's sessions in the
// organizer cache (the real organizer Sessions over a fake cache), so a
// session a lookup had cached ends at once, not after the cache's 5
// minutes.
func TestRemovalMarksTheSessionsInTheCache(t *testing.T) {
	tx := testTx(t)
	cache := newMapCache()
	sessions := orgSessions(t, tx, cache)
	members := NewMembers(NewRepository(tx), sessions)
	orgID := org(t, tx)
	owner, _ := user(t, tx, "owner")
	staff, _ := user(t, tx, "staff")
	addMember(t, tx, orgID, owner, auth.RoleOwner)
	addMember(t, tx, orgID, staff, auth.RoleManager)
	token, _, err := sessions.CreateForOrg(ctx, staff, orgID, "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Lookup(ctx, token); err != nil { // cached, as a request would
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(token))
	key := "auth:org-session:v1:" + hex.EncodeToString(sum[:])
	before, ok := cache.get(key)
	if !ok || !strings.HasPrefix(before, "{") {
		t.Fatalf("the session isn't cached under %s: %q", key, before)
	}
	if err := members.Remove(ctx, orgID, staff); err != nil {
		t.Fatal(err)
	}
	if after, _ := cache.get(key); after == before || strings.HasPrefix(after, "{") {
		t.Errorf("cache entry after the removal = %q, want the deleted marker", after)
	}
	if _, err := sessions.Lookup(ctx, token); !errors.Is(err, auth.ErrNoSession) {
		t.Errorf("Lookup after the removal: err = %v, want ErrNoSession", err)
	}
}

// A login racing a removal never leaves a session behind: the removal
// locks the member's row first, so a login creating a session meanwhile
// waits for it (CreateOrgSession's FOR SHARE), then finds no membership.
// Without the lock the login's session would be created after the
// removal's delete listed the sessions, unmarked in the cache.
func TestRemovalRacingALogin(t *testing.T) {
	pool := testPool(t)
	orgID := org(t, pool)
	owner, _ := user(t, pool, "owner")
	staff, _ := user(t, pool, "staff")
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM org_sessions WHERE org_id = $1`, orgID)
		_, _ = pool.Exec(ctx, `DELETE FROM organization_members WHERE org_id = $1`, orgID)
		_, _ = pool.Exec(ctx, `DELETE FROM organizations WHERE org_id = $1`, orgID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE user_id IN ($1, $2)`, owner, staff)
	})
	addMember(t, pool, orgID, owner, auth.RoleOwner)
	addMember(t, pool, orgID, staff, auth.RoleManager)
	cache := newMapCache()
	sessions := orgSessions(t, pool, cache)
	members := NewMembers(NewRepository(pool), sessions)

	var token string
	var loginErr error
	done := make(chan struct{})
	members.setHooks(testHooks{afterLock: func() {
		go func() {
			defer close(done)
			token, _, loginErr = sessions.CreateForOrg(ctx, staff, orgID, "x") // the users' hash is "x"
		}()
		// The login must be waiting on the member's row lock before the
		// removal goes on.
		deadline := time.Now().Add(5 * time.Second)
		for {
			var waiting int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE wait_event_type = 'Lock' AND query LIKE '%INSERT%org_sessions%' AND query NOT LIKE '%pg_stat_activity%'`).Scan(&waiting); err != nil {
				t.Error(err)
				return
			}
			if waiting > 0 {
				return
			}
			select {
			case <-done:
				t.Error("the login finished while the removal held the member's lock; want it to wait")
				return
			default:
			}
			if time.Now().After(deadline) {
				t.Error("the login never waited for the removal's lock")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}})
	if err := members.Remove(ctx, orgID, staff); err != nil {
		t.Fatal(err)
	}
	<-done
	if loginErr == nil {
		t.Error("the login racing the removal succeeded; want it refused (no membership)")
	}
	if n := sessionsOf(t, pool, orgID, staff); n != 0 {
		t.Errorf("sessions of the removed member = %d, want 0", n)
	}
	if token != "" {
		if _, err := sessions.Lookup(ctx, token); !errors.Is(err, auth.ErrNoSession) {
			t.Errorf("the racing login's session: err = %v, want ErrNoSession", err)
		}
	}
}

// orgSessions returns the real organizer sessions over conn and cache.
func orgSessions(t *testing.T, conn Conn, cache auth.SessionCache) *auth.Sessions {
	t.Helper()
	s, err := auth.NewOrgSessions(auth.NewRepository(conn), cache,
		auth.SessionReadLimit{Limiter: ratelimit.NewMemory(100), Rule: ratelimit.Rule{Limit: 1000, Per: time.Minute}},
		auth.SessionLifetime{Idle: 2 * time.Hour, Absolute: 24 * time.Hour}, []byte(strings.Repeat("t", 32)), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// mapCache is an auth.SessionCache in memory, enough to see the markers.
type mapCache struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMapCache() *mapCache { return &mapCache{data: map[string][]byte{}} }

func (c *mapCache) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[key]
	return string(v), ok
}

func (c *mapCache) Get(_ context.Context, key string) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[key]
	return v, ok, nil
}

func (c *mapCache) Set(_ context.Context, key string, value []byte, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = value
	return nil
}

func (c *mapCache) SetNX(_ context.Context, key string, value []byte, _ time.Duration) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.data[key]; ok {
		return false, nil
	}
	c.data[key] = value
	return true, nil
}

func (c *mapCache) SetMany(_ context.Context, values map[string][]byte, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range values {
		c.data[k] = v
	}
	return nil
}

func (c *mapCache) Delete(_ context.Context, keys ...string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		delete(c.data, k)
	}
	return nil
}
