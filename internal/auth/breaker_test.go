package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

// breakerOpenRedis returns a real cache client for a Redis that isn't
// there, whose breaker its first failures have opened: every call returns
// cache.ErrSkipped at once, for the next 5 s.
func breakerOpenRedis(t *testing.T) *cache.Redis {
	t.Helper()
	c, err := cache.NewRedis("redis://localhost:1/0") // nothing listens on port 1
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	for range 3 { // three failures within a second open it
		_, _, _ = c.Get(context.Background(), "x")
	}
	if _, _, err := c.Get(context.Background(), "x"); !errors.Is(err, cache.ErrSkipped) {
		t.Fatalf("the breaker isn't open: %v", err)
	}
	return c
}

// recordingCache passes every call to a real cache, recording it in log
// as fakeSessionCache does.
type recordingCache struct {
	next SessionCache
	log  *[]string
}

func (c recordingCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	*c.log = append(*c.log, "cache.get")
	return c.next.Get(ctx, key)
}

func (c recordingCache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	*c.log = append(*c.log, "cache.set")
	return c.next.Set(ctx, key, value, ttl)
}

func (c recordingCache) SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	*c.log = append(*c.log, "cache.setnx")
	return c.next.SetNX(ctx, key, value, ttl)
}

func (c recordingCache) SetMany(ctx context.Context, values map[string][]byte, ttl time.Duration) error {
	*c.log = append(*c.log, "cache.setmany")
	return c.next.SetMany(ctx, values, ttl)
}

func (c recordingCache) Delete(ctx context.Context, keys ...string) error {
	*c.log = append(*c.log, "cache.delete")
	return c.next.Delete(ctx, keys...)
}

// With the cache's breaker open, sessions behave exactly as with the cache
// failing every call (today's behavior): a lookup reads Postgres and
// writes nothing back, a dead token is refused after a Postgres read each
// time, without a marker; logout and log out everywhere succeed, their
// markers' failure logged (once: throttled, decided 2026-12-08); the
// password change's MarkDeleted too. The same calls are made in the same
// order, and the same lines logged.
func TestSessionsWithTheCacheBreakerOpen(t *testing.T) {
	type outcome struct {
		LookupUser    int64
		DeadErr       error
		DeleteErr     error
		DeleteAllErr  error
		StoreLeft     int
		Calls         []string
		MarkerWarns   int
		ReadFailWarns int
	}
	run := func(t *testing.T, newCache func(log *[]string) SessionCache) outcome {
		logs := captureLogs(t)
		log := &[]string{}
		store := newFakeStore(log)
		s, _ := newTestSessions(store, nil, testLifetime)
		cached := newCachedSessionStore(store, newCache(log))
		s.store, s.markDeleted = cached, cached.markDeleted
		token := newFanSession(t, s, store)
		other := newFanSession(t, s, store)
		dead := unstoredToken(testTokens, 42)
		*log = nil

		var o outcome
		got, err := s.Lookup(ctx, token)
		if err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		o.LookupUser = got.UserID
		_, o.DeadErr = s.Lookup(ctx, dead)
		o.DeleteErr = s.Delete(ctx, token)
		o.DeleteAllErr = logOutEverywhere(s, store, 42)
		s.MarkDeleted(ctx, [][]byte{hashToken(token), hashToken(other)})
		o.StoreLeft = len(store.sessions)
		o.Calls = *log
		o.MarkerWarns = strings.Count(logs.String(), "session cache update after a delete failed")
		o.ReadFailWarns = strings.Count(logs.String(), "session cache read failed")
		return o
	}

	down := errors.New("redis: connection refused")
	want := run(t, func(log *[]string) SessionCache {
		c := newFakeSessionCache(log)
		c.getErr, c.setErr, c.delErr = down, down, down
		return c
	})
	// No time limit here: the markers go to Redis past the breaker (decided
	// 2026-12-08), so they really try the missing Redis; the reads are
	// skipped (TestBreakerSkipsCallsWhileRedisIsDown times those).
	skipping := breakerOpenRedis(t)
	got := run(t, func(log *[]string) SessionCache { return recordingCache{next: skipping, log: log} })

	if !reflect.DeepEqual(got, want) {
		t.Errorf("with the breaker open:\n%+v\nwith the cache failing:\n%+v", got, want)
	}
	if want.LookupUser != 42 || !errors.Is(want.DeadErr, ErrNoSession) || want.DeleteErr != nil || want.StoreLeft != 0 || want.MarkerWarns != 1 {
		t.Errorf("the reference itself: %+v; want the session from Postgres, the dead token refused, logouts done with one (throttled) marker warning", want)
	}
}

// cuttingProxy forwards connections to the Redis in REDIS_URL; cut closes
// every open connection and each new one at once (a Redis that drops its
// clients) until heal. It skips the test without REDIS_URL.
type cuttingProxy struct {
	target string

	mu    sync.Mutex
	conns []net.Conn
	drop  bool
}

func newCuttingProxy(t *testing.T) (*cuttingProxy, string) {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cuttingProxy{target: u.Host}
	t.Cleanup(func() { ln.Close(); p.cut() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(conn)
		}
	}()
	u.Host = ln.Addr().String()
	return p, u.String()
}

func (p *cuttingProxy) serve(client net.Conn) {
	p.mu.Lock()
	if p.drop {
		p.mu.Unlock()
		client.Close()
		return
	}
	p.mu.Unlock()
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		client.Close()
		return
	}
	p.mu.Lock()
	p.conns = append(p.conns, client, server)
	p.mu.Unlock()
	go func() { _, _ = io.Copy(server, client); server.Close() }()
	_, _ = io.Copy(client, server)
	client.Close()
}

func (p *cuttingProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
	p.conns, p.drop = nil, true
}

func (p *cuttingProxy) heal() {
	p.mu.Lock()
	p.drop = false
	p.mu.Unlock()
}

// The "deleted" markers and the delete after a slide bypass the cache's
// breaker (decided 2026-12-08, after review: option A). With the breaker
// open (Redis dropped its clients; it is back, but the breaker hasn't
// probed yet): a logout still writes its marker over the cached session,
// and the token is refused at once; a slide still deletes the stale entry.
// Skipped, the cached copy would work again once the breaker closes. Log
// out everywhere and the password change write their markers in one
// SetMany, past the breaker too.
func TestLogoutWithTheCacheBreakerOpen(t *testing.T) {
	proxy, redisURL := newCuttingProxy(t)
	viaProxy, err := cache.NewRedis(redisURL, cache.WithCallTimeout(testRedisCallTimeout))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = viaProxy.Close() })
	direct := realRedisCache(t)
	log := &[]string{}
	store := newFakeStore(log)
	s, clock := newTestSessions(store, nil, testLifetime)
	cached := newCachedSessionStore(store, viaProxy)
	// The program's 200 ms (marker) and 500 ms (slide) bounds are the
	// design; under the full suite's load a dial after the cut can take
	// longer, so the test gives both its Redis budget.
	cached.markTimeout, s.slideTimeout = testRedisCallTimeout, testRedisCallTimeout
	s.store, s.markDeleted = cached, cached.markDeleted
	loggedOut, slid := newFanSession(t, s, store), newFanSession(t, s, store)
	keys := []string{sessionCacheKey(hashToken(loggedOut)), sessionCacheKey(hashToken(slid))}
	t.Cleanup(func() { _ = direct.Delete(context.Background(), keys...) })
	// Both sessions cached, written directly: a Lookup's fill is
	// best-effort, and under the full suite's load it once didn't land
	// within the lookup's 2 s (the flaky tests' round). What a fill writes:
	// the session as JSON.
	for i, token := range []string{loggedOut, slid} {
		session, err := s.Lookup(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(session)
		if err != nil {
			t.Fatal(err)
		}
		if err := direct.Set(ctx, keys[i], b, time.Minute); err != nil {
			t.Fatalf("cache session %d: %v", i, err)
		}
	}

	proxy.cut()
	for range 3 {
		_, _, _ = viaProxy.Get(ctx, "x")
	}
	if _, _, err := viaProxy.Get(ctx, "x"); !errors.Is(err, cache.ErrSkipped) {
		t.Fatalf("the breaker isn't open: %v", err)
	}
	proxy.heal()

	if err := s.Delete(ctx, loggedOut); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if v, _, err := direct.Get(ctx, keys[0]); err != nil || string(v) != deletedMarker {
		t.Errorf("cache entry after the logout: %q, %v; want the marker, written past the breaker", v, err)
	}
	if _, err := s.Lookup(ctx, loggedOut); !errors.Is(err, ErrNoSession) {
		t.Errorf("Lookup after the logout: %v; want the token refused at once", err)
	}

	clock.advance(slideEvery + time.Minute)
	if _, err := s.Lookup(ctx, slid); err != nil {
		t.Fatalf("Lookup due for a slide: %v", err)
	}
	if _, found, err := direct.Get(ctx, keys[1]); err != nil || found {
		t.Errorf("cache entry after the slide: found %v, %v; want deleted past the breaker", found, err)
	}

	// Log out everywhere: the slid session and two more, in one SetMany.
	everywhere := []string{slid, newFanSession(t, s, store), newFanSession(t, s, store)}
	// The password change: MarkDeleted after its commit, two sessions.
	changed := []string{unstoredToken(testTokens, 42), unstoredToken(testTokens, 7)}
	var marked []string
	for _, token := range append(everywhere, changed...) {
		marked = append(marked, sessionCacheKey(hashToken(token)))
	}
	t.Cleanup(func() { _ = direct.Delete(context.Background(), marked...) })
	if err := logOutEverywhere(s, store, 42); err != nil {
		t.Fatalf("log out everywhere: %v", err)
	}
	s.MarkDeleted(ctx, [][]byte{hashToken(changed[0]), hashToken(changed[1])})
	for i, key := range marked {
		if v, _, err := direct.Get(ctx, key); err != nil || string(v) != deletedMarker {
			t.Errorf("cache entry %d after log out everywhere / the password change: %q, %v; want the marker, written past the breaker", i, v, err)
		}
	}
	if _, _, err := viaProxy.Get(ctx, "x"); !errors.Is(err, cache.ErrSkipped) {
		t.Errorf("the breaker after the bypassing calls: %v; want still open", err)
	}
}

// skippingDeletes is a SessionCache whose Delete the breaker skips (and,
// with failDeletes, fails for real), its Get answering value.
type skippingDeletes struct {
	SessionCache
	value       []byte
	failDeletes bool
}

func (c skippingDeletes) Get(context.Context, string) ([]byte, bool, error) {
	return c.value, true, nil
}
func (c skippingDeletes) Delete(context.Context, ...string) error {
	if c.failDeletes {
		return errors.New("redis: connection reset")
	}
	return fmt.Errorf("redis delete 1 keys: %w", cache.ErrSkipped)
}
func (c skippingDeletes) SetNX(context.Context, string, []byte, time.Duration) (bool, error) {
	return true, nil
}

// The delete of an unreadable entry isn't logged when the breaker skipped
// it (the breaker reports the outage), only when it really failed.
func TestUnreadableEntryDeleteSkippedIsNotLogged(t *testing.T) {
	for _, failDeletes := range []bool{false, true} {
		logs := captureLogs(t)
		store := newFakeStore(&[]string{})
		s, _ := newTestSessions(store, nil, testLifetime)
		cached := newCachedSessionStore(store, skippingDeletes{value: []byte("not json"), failDeletes: failDeletes})
		s.store, s.markDeleted = cached, cached.markDeleted
		token := newFanSession(t, s, store)
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		if logged := strings.Contains(logs.String(), "delete of an unreadable entry failed"); logged != failDeletes {
			t.Errorf("delete failing for real %v: logged %v; want %v", failDeletes, logged, failDeletes)
		}
	}
}

// stuckRedis returns a cache client for a local server that accepts
// connections and never answers (a stuck Redis), whose breaker is open.
func stuckRedis(t *testing.T) *cache.Redis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(io.Discard, conn) }()
		}
	}()
	c, err := cache.NewRedis("redis://" + ln.Addr().String() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	for range 3 {
		_, _, _ = c.Get(context.Background(), "x")
	}
	if _, _, err := c.Get(context.Background(), "x"); !errors.Is(err, cache.ErrSkipped) {
		t.Fatalf("the breaker isn't open: %v", err)
	}
	return c
}

// The calls past the breaker keep their 200 ms limit against a stuck Redis:
// the single marker (Set), the several markers of log out everywhere and
// the password change (SetMany, whose own limit is 2 s), and the delete
// after a slide. Each tries Redis (not skipped) and gives up at 200 ms.
func TestBypassingCallsKeepTheirTimeLimit(t *testing.T) {
	stuck := stuckRedis(t)
	store := newFakeStore(&[]string{})
	s, clock := newTestSessions(store, nil, testLifetime)
	cached := newCachedSessionStore(store, stuck)
	s.store, s.markDeleted = cached, cached.markDeleted
	captureLogs(t)

	timed := func(name string, f func()) {
		t.Helper()
		start := time.Now()
		f()
		if took := time.Since(start); took < 150*time.Millisecond || took > time.Second {
			t.Errorf("%s with the breaker open, Redis stuck: took %s; want about 200 ms (tried, then its limit)", name, took)
		}
	}
	timed("one marker", func() { s.MarkDeleted(ctx, [][]byte{hashToken(unstoredToken(testTokens, 42))}) })
	timed("several markers", func() {
		s.MarkDeleted(ctx, [][]byte{hashToken(unstoredToken(testTokens, 42)), hashToken(unstoredToken(testTokens, 7))})
	})
	token := newFanSession(t, s, store)
	clock.advance(slideEvery + time.Minute)
	timed("the delete after a slide", func() {
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatalf("Lookup due for a slide: %v", err)
		}
	})
}

// The failures of the calls past the breaker are logged at most every 10 s
// (decided 2026-12-08): during an outage they fail on every slide, logout
// and password change.
func TestBypassedCallFailuresAreThrottled(t *testing.T) {
	logs := captureLogs(t)
	log := &[]string{}
	store := newFakeStore(log)
	fake := newFakeSessionCache(log)
	down := errors.New("redis: connection refused")
	fake.setErr, fake.delErr = down, down
	s, clock := newTestSessions(store, fake, testLifetime)
	var tokens []string
	for range 3 {
		tokens = append(tokens, newFanSession(t, s, store))
	}
	clock.advance(slideEvery + time.Minute)
	for _, token := range tokens {
		if _, err := s.Lookup(ctx, token); err != nil {
			t.Fatalf("Lookup due for a slide: %v", err)
		}
	}
	for _, token := range tokens {
		if err := s.Delete(ctx, token); err != nil {
			t.Fatalf("logout: %v", err)
		}
	}
	s.MarkDeleted(ctx, [][]byte{hashToken(tokens[0]), hashToken(tokens[1])})
	for line, want := range map[string]int{"session cache delete after a slide failed": 1, "session cache update after a delete failed": 1} {
		if got := strings.Count(logs.String(), line); got != want {
			t.Errorf("%q logged %d times for 3 (or 4) failures; want %d", line, got, want)
		}
	}
}
