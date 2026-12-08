package auth

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

// breakerOpenRedis returns a real cache client for a Redis that isn't
// there, whose breaker its first failure has opened: every call returns
// cache.ErrSkipped at once, for the next 5 s.
func breakerOpenRedis(t *testing.T) *cache.Redis {
	t.Helper()
	c, err := cache.NewRedis("redis://localhost:1/0") // nothing listens on port 1
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_, _, _ = c.Get(context.Background(), "x")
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
// markers' failure logged; the password change's MarkDeleted too. The same
// calls are made in the same order, and the same lines logged.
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
		o.DeleteAllErr = s.DeleteAll(ctx, 42)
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
	skipping := breakerOpenRedis(t)
	start := time.Now()
	got := run(t, func(log *[]string) SessionCache { return recordingCache{next: skipping, log: log} })
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("the session calls with the breaker open took %s; want no waiting", took)
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("with the breaker open:\n%+v\nwith the cache failing:\n%+v", got, want)
	}
	if want.LookupUser != 42 || !errors.Is(want.DeadErr, ErrNoSession) || want.DeleteErr != nil || want.StoreLeft != 0 || want.MarkerWarns != 3 {
		t.Errorf("the reference itself: %+v; want the session from Postgres, the dead token refused, logouts done with 3 marker warnings", want)
	}
}
