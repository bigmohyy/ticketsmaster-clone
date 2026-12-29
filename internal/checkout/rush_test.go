package checkout

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

// fakeRushCache is a RushCache in memory, or failing every call with err,
// or every Get with getErr and every Set with setErr. Its first setFails Set
// calls fail. Like the real one, it refuses a context that has ended.
type fakeRushCache struct {
	err, getErr, setErr error
	setFails            int

	mu      sync.Mutex
	members map[string]map[string]bool // counter key → distinct members
	flags   map[string]time.Duration   // flag key → its time left (no clock: as last set)
	keys    []string                   // the counter keys added to, in order
	sets    int                        // Set calls, failed ones included
}

func newFakeRushCache() *fakeRushCache {
	return &fakeRushCache{members: map[string]map[string]bool{}, flags: map[string]time.Duration{}}
}

func (c *fakeRushCache) CountDistinct(ctx context.Context, key, member string, _ time.Duration, flagKey string) (int64, time.Duration, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, false, err
	}
	if c.err != nil {
		return 0, 0, false, c.err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.members[key] == nil {
		c.members[key] = map[string]bool{}
	}
	c.members[key][member] = true
	c.keys = append(c.keys, key)
	left, found := c.flags[flagKey]
	return int64(len(c.members[key])), left, found, nil
}

func (c *fakeRushCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if c.err != nil {
		return nil, false, c.err
	}
	if c.getErr != nil {
		return nil, false, c.getErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, found := c.flags[key]
	return []byte("1"), found, nil
}

func (c *fakeRushCache) Set(ctx context.Context, key string, _ []byte, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.err != nil {
		return c.err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sets++
	if c.setErr != nil {
		return c.setErr
	}
	if c.setFails > 0 {
		c.setFails--
		return errors.New("redis write failed")
	}
	c.flags[key] = ttl
	return nil
}

// count is how many distinct fans the counter key holds.
func (c *fakeRushCache) count(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.members[key])
}

// newRushService is a holds service on conn with rushCache (never a nil
// pointer in an interface: pass nil itself for none) and rate as the rush
// rate.
func newRushService(t *testing.T, conn Conn, rushCache RushCache, rate int) *Service {
	t.Helper()
	policy := testPolicy
	policy.RushRate = rate
	s, err := NewService(NewRepository(conn), rushCache, nil, newPresaleStore(), policy)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// captureLogs sends the default logger to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &logs
}

// createdMinute is the Unix minute of the hold's created_at.
func createdMinute(t *testing.T, conn Conn, holdID int64) int64 {
	t.Helper()
	var created time.Time
	if err := conn.QueryRow(context.Background(), `SELECT created_at FROM holds WHERE hold_id = $1`, holdID).Scan(&created); err != nil {
		t.Fatal(err)
	}
	return created.Unix() / 60
}

// openWindowAgo adds a window to the fixture's release, opened ago before
// now() (Postgres's clock; negative: not yet) and closing at closes from
// now() (negative: already closed), a presale when code isn't "". The rush
// tests' period is testPolicy's minute.
func (f fixture) openWindowAgo(t *testing.T, conn Conn, ago, closes time.Duration, code string) {
	t.Helper()
	var presale *string
	if code != "" {
		presale = &code
	}
	exec(t, conn, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
		VALUES ($1, $5, now() - $2::bigint * interval '1 millisecond', now() + $3::bigint * interval '1 millisecond', $4)`,
		f.releaseID, ago.Milliseconds(), closes.Milliseconds(), presale, f.eventID)
}

// NewService's checks of the policy: a rush hold at most as long as a
// normal one (equal is fine), both more than 0, a rate of at least 1, a
// period of more than 0; an anti-spinning limit of at least 1 hold per at
// least 1s; a valid presale lockout rule, and its store.
func TestNewServiceChecksThePolicy(t *testing.T) {
	ok := testPolicy
	ok.Duration, ok.RushDuration, ok.RushRate, ok.RushPeriod = 10*time.Minute, 10*time.Minute, 1, time.Hour
	if _, err := NewService(NewRepository(nil), nil, nil, newPresaleStore(), ok); err != nil {
		t.Errorf("rush as long as normal: %v; want accepted", err)
	}
	for name, change := range map[string]func(*HoldPolicy){
		"rush longer than normal": func(p *HoldPolicy) { p.RushDuration = p.Duration + time.Second },
		"no rush length":          func(p *HoldPolicy) { p.RushDuration = 0 },
		"no normal length":        func(p *HoldPolicy) { p.Duration = 0 },
		"no rate":                 func(p *HoldPolicy) { p.RushRate = 0 },
		"no period":               func(p *HoldPolicy) { p.RushPeriod = 0 },
		"no spin limit":           func(p *HoldPolicy) { p.SpinLimit.Limit = 0 },
		"a spin period under 1s":  func(p *HoldPolicy) { p.SpinLimit.Per = 999 * time.Millisecond },
		"no presale failures":     func(p *HoldPolicy) { p.PresaleFailures = 0 },
		"a presale window of 0":   func(p *HoldPolicy) { p.PresaleWindow = 0 },
	} {
		p := ok
		change(&p)
		if _, err := NewService(NewRepository(nil), nil, nil, newPresaleStore(), p); err == nil {
			t.Errorf("%s: accepted; want an error", name)
		}
	}
	if _, err := NewService(NewRepository(nil), nil, nil, nil, ok); err == nil {
		t.Error("no presale store: accepted; want an error")
	}
}

// The time rule (EventInRushPeriod), case by case, each on an event whose
// own window opened an hour ago (out of the minute's period): a window of
// the event opened less than the period ago, by Postgres's clock (the
// transaction's now(), so the edges are exact).
func TestEventInRushPeriod(t *testing.T) {
	const period = time.Minute
	tests := []struct {
		name  string
		setup func(t *testing.T, tx Conn, f fixture)
		want  bool
	}{
		{"only the window an hour ago", func(*testing.T, Conn, fixture) {}, false},
		{"a window opening exactly now()", func(t *testing.T, tx Conn, f fixture) {
			f.openWindowAgo(t, tx, 0, time.Hour, "")
		}, true},
		{"a window opened exactly the period ago", func(t *testing.T, tx Conn, f fixture) {
			f.openWindowAgo(t, tx, period, time.Hour, "")
		}, false},
		{"a window opened just inside the period", func(t *testing.T, tx Conn, f fixture) {
			f.openWindowAgo(t, tx, period-time.Millisecond, time.Hour, "")
		}, true},
		{"a closed presale window opened within the period", func(t *testing.T, tx Conn, f fixture) {
			f.openWindowAgo(t, tx, 30*time.Second, -time.Second, "FANS")
		}, true},
		{"a window not open yet", func(t *testing.T, tx Conn, f fixture) {
			f.openWindowAgo(t, tx, -time.Second, time.Hour, "")
		}, false},
		{"a window just opened on another event", func(t *testing.T, tx Conn, _ fixture) {
			newFixture(t, tx, 1).openWindowAgo(t, tx, time.Second, time.Hour, "")
		}, false},
		// D10 (docs/api-design.md 6.6): a high demand event is in its rush
		// period all the time, its windows whatever they are.
		{"a high demand event", func(t *testing.T, tx Conn, f fixture) {
			if _, err := tx.Exec(context.Background(), `UPDATE events SET high_demand = true WHERE event_id = $1`, f.eventID); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"another event in high demand", func(t *testing.T, tx Conn, _ fixture) {
			other := newFixture(t, tx, 1)
			if _, err := tx.Exec(context.Background(), `UPDATE events SET high_demand = true WHERE event_id = $1`, other.eventID); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			f := newFixture(t, tx, 1)
			tc.setup(t, tx, f)
			got, err := NewRepository(tx).eventInRushPeriod(context.Background(), f.eventID, period)
			if err != nil || got != tc.want {
				t.Errorf("in rush = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// A hold created while the time rule holds is a rush hold: the rush
// length, fixed in Postgres, and rush on POST, GET and PATCH alike. An
// event outside its rush period gets the normal length.
func TestCreateHoldInRushByTime(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	s := newTestService(t, tx) // no cache: the time rule alone
	length := func(holdID int64) time.Duration {
		t.Helper()
		var ms int64
		if err := tx.QueryRow(ctx, `SELECT (extract(epoch FROM expires_at - now()) * 1000)::bigint FROM holds WHERE hold_id = $1`, holdID).Scan(&ms); err != nil {
			t.Fatal(err)
		}
		return time.Duration(ms) * time.Millisecond
	}

	busy := newFixture(t, tx, 2)
	busy.openWindowAgo(t, tx, 10*time.Second, time.Hour, "")
	fan := busy.user(t, tx, "fan")
	hold, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: busy.eventID, TicketIDs: busy.tickets[:1]})
	if err != nil || !hold.Rush || length(hold.ID) != testRushDuration {
		t.Fatalf("POST in rush: %+v, %v; want rush, %s", hold, err, testRushDuration)
	}
	if got, err := s.GetHold(ctx, fan, hold.ID); err != nil || !got.Rush {
		t.Errorf("GET: rush %v, %v; want rush", got.Rush, err)
	}
	if got, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: hold.ID, Add: busy.tickets[1:]}); err != nil || !got.Rush || !got.ExpiresAt.Equal(hold.ExpiresAt) {
		t.Errorf("PATCH: %+v, %v; want rush, the expiry unchanged", got, err)
	}

	calm := newFixture(t, tx, 1)
	other := calm.user(t, tx, "fan")
	hold, err = s.CreateHold(ctx, CreateHoldInput{UserID: other, EventID: calm.eventID, TicketIDs: calm.tickets})
	if err != nil || hold.Rush || length(hold.ID) != testDuration {
		t.Errorf("POST outside rush: %+v, %v; want not rush, %s", hold, err, testDuration)
	}
}

// Demand sets the flag (decided 2026-12-06): only a hold that committed
// counts, each fan once a minute, the minute of the hold's created_at
// (checkout:holdrate:v1:<event>-<unix minute>; decided 2026-12-08); when
// the distinct fans reach RushRate, the flag is written
// (checkout:rush:v1:<event>, 30 minutes). The hold that brought them there
// was decided before, so the next one is the first rush hold. A flag with
// more than 29 minutes left isn't written again; the event page sees it,
// another event doesn't.
func TestRushFlagFromDemand(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 4)
	f2 := newFixture(t, tx, 1) // another event: its own fans, no flag
	c := newFakeRushCache()
	s := newRushService(t, tx, c, 3)
	post := func(fan int64, ticket int, wantRush bool) Hold {
		t.Helper()
		hold, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[ticket : ticket+1]})
		if err != nil || hold.Rush != wantRush {
			t.Fatalf("hold of ticket %d: rush %v, %v; want %v", ticket, hold.Rush, err, wantRush)
		}
		return hold
	}
	ann, bob, cat, dan := f.user(t, tx, "ann"), f.user(t, tx, "bob"), f.user(t, tx, "cat"), f.user(t, tx, "dan")

	first := post(ann, 0, false)
	key := holdRateKey(f.eventID, createdMinute(t, tx, first.ID))
	if want := "checkout:holdrate:v1:" + itoa(f.eventID) + "-" + itoa(createdMinute(t, tx, first.ID)); key != want || c.keys[0] != want {
		t.Fatalf("counter key %q (used %q); want %q, the minute of the hold's created_at", key, c.keys[0], want)
	}
	if want := "checkout:rush:v1:" + itoa(f.eventID); rushFlagKey(f.eventID) != want {
		t.Fatalf("flag key %q; want %q", rushFlagKey(f.eventID), want)
	}
	if err := s.ReleaseHold(ctx, ann, first.ID); err != nil {
		t.Fatal(err)
	}
	post(ann, 0, false) // the same fan again: still one
	if n := c.count(key); n != 1 {
		t.Errorf("one fan, two holds: %d counted; want 1", n)
	}
	if _, err := s.CreateHold(ctx, CreateHoldInput{UserID: bob, EventID: f.eventID, TicketIDs: f.tickets[:1]}); err == nil {
		t.Fatal("bob took ann's ticket")
	}
	if n := c.count(key); n != 1 {
		t.Errorf("after a POST that failed: %d counted; want 1 (only committed holds count)", n)
	}
	post(bob, 1, false)
	post(cat, 2, false) // the third fan: writes the flag, decided before it
	if left, ok := c.flags[rushFlagKey(f.eventID)]; !ok || left != rushFlagTTL || c.sets != 1 {
		t.Errorf("flags %v, %d sets; want the flag written once, for %s", c.flags, c.sets, rushFlagTTL)
	}
	post(dan, 3, true) // the first rush hold; the flag has 30 minutes left
	if c.sets != 1 {
		t.Errorf("%d sets with 30 minutes left; want 1 (not written again)", c.sets)
	}

	if rush, length, err := s.HoldTerms(ctx, f.eventID); err != nil || !rush || length != testRushDuration {
		t.Errorf("event page: %v, %s, %v; want rush, %s", rush, length, err, testRushDuration)
	}
	hold, err := s.CreateHold(ctx, CreateHoldInput{UserID: f2.user(t, tx, "fan"), EventID: f2.eventID, TicketIDs: f2.tickets})
	if err != nil || hold.Rush {
		t.Errorf("another event: rush %v, %v; want not", hold.Rush, err)
	}
	if rush, length, err := s.HoldTerms(ctx, f2.eventID); err != nil || rush || length != testDuration {
		t.Errorf("another event's page: %v, %s, %v; want not rush, %s", rush, length, err, testDuration)
	}
}

// The flag is written again only when it has less than 29 minutes left
// (decided 2026-12-08) or more than its 30 minutes (no expiry: healed), and
// a failed write is retried by the next hold (decided 2026-12-06): the flag
// is written whenever the fans are at or above RushRate and it is missing,
// short, or without an expiry. The numbers are the decided ones, literally,
// and the rewrite threshold is at least a minute below the expiry, so a busy
// event rewrites its flag at most about once a minute.
func TestRushFlagRewrite(t *testing.T) {
	if rushFlagTTL != 30*time.Minute || rushFlagRewriteBelow != 29*time.Minute || rushFlagTTL-rushFlagRewriteBelow < time.Minute {
		t.Fatalf("flag for %s, rewritten under %s; want 30 m and 29 m, at least a minute apart", rushFlagTTL, rushFlagRewriteBelow)
	}
	logs := captureLogs(t)
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 7)
	c := newFakeRushCache()
	c.setFails = 1
	s := newRushService(t, tx, c, 1)
	flag := rushFlagKey(f.eventID)
	post := func(i int, wantRush bool) {
		t.Helper()
		hold, err := s.CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "fan"+itoa(int64(i))), EventID: f.eventID, TicketIDs: f.tickets[i : i+1]})
		if err != nil || hold.Rush != wantRush {
			t.Fatalf("hold %d: rush %v, %v; want %v", i+1, hold.Rush, err, wantRush)
		}
	}

	post(0, false) // at the rate, the write fails
	if _, ok := c.flags[flag]; ok || c.sets != 1 || !strings.Contains(logs.String(), "rush flag write failed") {
		t.Fatalf("after a failed write: flag %v, %d sets, log %q; want none, 1, warned", ok, c.sets, logs.String())
	}
	post(1, false) // the next hold retries
	if _, ok := c.flags[flag]; !ok || c.sets != 2 {
		t.Fatalf("after the retry: flag %v, %d sets; want written by the second", ok, c.sets)
	}
	for i, tc := range []struct {
		left    time.Duration
		rewrite bool
	}{
		{29*time.Minute + time.Second, false},
		{30 * time.Minute, false},
		{29*time.Minute - time.Second, true},
		{30*time.Minute + time.Second, true},
		{time.Duration(math.MaxInt64), true}, // CountDistinct's "no expiry"
	} {
		c.flags[flag] = tc.left
		sets := c.sets
		post(2+i, true)
		if wrote := c.sets > sets; wrote != tc.rewrite || (wrote && c.flags[flag] != rushFlagTTL) {
			t.Errorf("with %s left: written %v, %s left now; want written %v", tc.left, wrote, c.flags[flag], tc.rewrite)
		}
	}
}

// Counting a committed hold runs apart from the request's cancellation (a
// fan who left still counts), so its failures are always warned, the
// request ended or not (decided 2026-12-08); only a failed flag read isn't,
// once the request itself has ended.
func TestRushCountOutlivesTheRequest(t *testing.T) {
	logs := captureLogs(t)
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	c := newFakeRushCache()
	s := newRushService(t, tx, c, 100)
	gone, cancel := context.WithCancel(context.Background())
	cancel()

	s.countForRush(gone, f.eventID, 42, time.Unix(1_800_000_000, 0))
	if n := c.count(holdRateKey(f.eventID, 30_000_000)); n != 1 {
		t.Errorf("counted %d after the request ended; want 1", n)
	}

	if _, err := newRushService(t, tx, &fakeRushCache{err: errors.New("redis down")}, 100).inRush(gone, f.eventID); err == nil {
		t.Error("inRush on an ended request: nil error; want the time rule's query to fail")
	}
	if logs.Len() != 0 {
		t.Errorf("log %q; want nothing for a flag read of a request that ended", logs.String())
	}

	failing := newRushService(t, tx, &fakeRushCache{err: errors.New("redis down")}, 100)
	failing.countForRush(gone, f.eventID, 42, time.Now())
	writeFails := newRushService(t, tx, &fakeRushCache{setErr: errors.New("redis down"), members: map[string]map[string]bool{}, flags: map[string]time.Duration{}}, 1)
	writeFails.countForRush(gone, f.eventID, 42, time.Now())
	if text := logs.String(); !strings.Contains(text, "rush count failed") || !strings.Contains(text, "rush flag write failed") {
		t.Errorf("log %q; want the count's and the flag write's failures warned after the request ended", text)
	}
}

// Each kind of failure has its own throttle: with the flag's read and
// write failing and the count working, three holds within 10 s give one
// warning for the read and one for the write (sharing a throttle, the
// second kind would be skipped).
func TestRushFailuresThrottledPerKind(t *testing.T) {
	logs := captureLogs(t)
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	c := newFakeRushCache()
	c.getErr, c.setErr = errors.New("redis read failed"), errors.New("redis write failed")
	s := newRushService(t, tx, c, 1)
	for i := range 3 {
		if _, err := s.CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "fan"+itoa(int64(i))), EventID: f.eventID, TicketIDs: f.tickets[i : i+1]}); err != nil {
			t.Fatal(err)
		}
	}
	text := logs.String()
	if c.sets != 3 || strings.Count(text, "level=WARN") != 2 || strings.Count(text, "rush flag read failed") != 1 || strings.Count(text, "rush flag write failed") != 1 {
		t.Errorf("%d writes tried, log %q; want 3, one warning for the reads and one for the writes", c.sets, text)
	}
}

// createHold returns the hold's created_at as Postgres stored it: the
// minute rush counts in (decided 2026-12-08) is Postgres's, not the API's.
func TestCreateHoldReturnsCreatedAt(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	id, _, createdAt, err := NewRepository(tx).createHold(ctx, f.user(t, tx, "fan"), f.eventID, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	var stored time.Time
	if err := tx.QueryRow(ctx, `SELECT created_at FROM holds WHERE hold_id = $1`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !createdAt.Equal(stored) {
		t.Errorf("created_at %s returned, %s stored; want the same", createdAt, stored)
	}
}

// Without Redis, or with Redis failing, the time rule decides alone: POST
// still works, the event page too, and each kind of failure (the flag's
// read, the count) is logged on its own, at most once per 10 s.
func TestRushWithoutRedis(t *testing.T) {
	logs := captureLogs(t)
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	failing := newRushService(t, tx, &fakeRushCache{err: errors.New("redis down")}, 1)

	for i := range 2 {
		hold, err := failing.CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "fan"+itoa(int64(i))), EventID: f.eventID, TicketIDs: f.tickets[i : i+1]})
		if err != nil || hold.Rush {
			t.Fatalf("POST %d with Redis failing: rush %v, %v; want a normal hold", i+1, hold.Rush, err)
		}
	}
	if rush, length, err := failing.HoldTerms(ctx, f.eventID); err != nil || rush || length != testDuration {
		t.Errorf("event page with Redis failing: %v, %s, %v; want not rush", rush, length, err)
	}
	text := logs.String()
	if n := strings.Count(text, "level=WARN"); n != 2 || strings.Count(text, "rush flag read failed") != 1 || strings.Count(text, "rush count failed") != 1 {
		t.Errorf("log %q; want one warning for each kind (3 reads and 2 counts failed within 10 s)", text)
	}

	// The time rule still applies, with or without a failing Redis.
	f.openWindowAgo(t, tx, time.Second, time.Hour, "")
	for name, s := range map[string]*Service{"Redis failing": failing, "no Redis": newTestService(t, tx)} {
		if rush, length, err := s.HoldTerms(ctx, f.eventID); err != nil || !rush || length != testRushDuration {
			t.Errorf("%s, a window just opened: %v, %s, %v; want rush", name, rush, length, err)
		}
	}
	hold, err := failing.CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "late"), EventID: f.eventID, TicketIDs: f.tickets[2:]})
	if err != nil || !hold.Rush {
		t.Errorf("POST with Redis failing, a window just opened: rush %v, %v; want rush", hold.Rush, err)
	}
}

// The same on the real cache Redis (skipped without REDIS_URL): with a
// rush rate of 2, the second fan's committed hold writes the flag, the
// third's hold is a rush hold, and the event page says rush.
func TestRushOnRedis(t *testing.T) {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set")
	}
	// 2 s a call: under the whole suite a call can pass the programs' 200 ms,
	// and a failed count would write no flag (the flaky tests' round).
	redisCache, err := cache.NewRedis(url, cache.WithCallTimeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = redisCache.Close() })

	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	s := newRushService(t, tx, redisCache, 2)

	for i, want := range []bool{false, false, true} {
		hold, err := s.CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "fan"+itoa(int64(i))), EventID: f.eventID, TicketIDs: f.tickets[i : i+1]})
		if err != nil || hold.Rush != want {
			t.Fatalf("hold %d: rush %v, %v; want %v", i+1, hold.Rush, err, want)
		}
		if i == 0 {
			key := holdRateKey(f.eventID, createdMinute(t, tx, hold.ID))
			t.Cleanup(func() { _ = redisCache.Delete(context.Background(), rushFlagKey(f.eventID), key) })
		}
	}
	if left, found, err := redisCache.TTL(ctx, rushFlagKey(f.eventID)); err != nil || !found || left <= rushFlagTTL-time.Minute {
		t.Errorf("flag TTL %s, found %v, %v; want about %s", left, found, err, rushFlagTTL)
	}
	if rush, _, err := s.HoldTerms(ctx, f.eventID); err != nil || !rush {
		t.Errorf("event page: rush %v, %v; want rush", rush, err)
	}
}

// itoa formats an ID for keys and names.
func itoa(n int64) string {
	return strconv.FormatInt(n, 10)
}
