package catalog

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

// sentCounter counts the commands a client sends to Redis (skipped calls
// never reach a hook).
type sentCounter struct{ sent atomic.Int64 }

func (h *sentCounter) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *sentCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.sent.Add(1)
		return next(ctx, cmd)
	}
}

func (h *sentCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.sent.Add(1)
		return next(ctx, cmds)
	}
}

// breakerOpenRedis returns a real cache client for a Redis that isn't
// there, whose breaker its first failures have opened: every call returns
// cache.ErrSkipped at once, for the next 5 s.
func breakerOpenRedis(t *testing.T) *cache.Redis {
	t.Helper()
	// A frozen breaker clock: the three failures below must land within
	// its 1 s window, which a loaded machine stretched past (the flaky
	// tests' round, 2026-12-29); frozen, it also never cools down.
	frozen := time.Now()
	c, err := cache.NewRedis("redis://localhost:1/0", // nothing listens on port 1
		cache.WithBreakerClock(func() time.Time { return frozen }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	for range 3 { // three failures within a second open it
		_, _, _ = c.Get(ctx, "x")
	}
	if _, _, err := c.Get(ctx, "x"); !errors.Is(err, cache.ErrSkipped) {
		t.Fatalf("the breaker isn't open: %v", err)
	}
	return c
}

// With the cache's breaker open, every catalog use of the cache behaves as
// with the cache failing (today's behavior, a fake failing every call):
// reads come from the database, each time; refreshes and clears report
// their failure. Two differences, both decided: a skipped call isn't
// logged per call (the breaker reports the outage), and WarmLayout doesn't
// reload a layout after a skipped TTL read.
func TestCatalogWithTheCacheBreakerOpen(t *testing.T) {
	down := errors.New("redis: connection refused")
	type outcome struct {
		Layout        Layout
		Section       LayoutSection
		Sales         EventSales
		Tickets       []SectionTicket
		Reads         map[string]int
		WarmReloaded  bool
		WarmFailed    bool
		ForgetFailed  bool
		WarnedPerCall bool
	}
	run := func(t *testing.T, c Cache, deleter KeyDeleter) outcome {
		var logs bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer slog.SetDefault(old)

		store := &fakeStore{
			layout:  testLayout(),
			sales:   EventSales{EventID: 1, Status: "published", LayoutID: 1},
			tickets: []SectionTicket{{TicketID: 7, SeatID: 1, ReleaseID: 2, Status: "available"}},
		}
		cached := NewCachedStore(store, c)
		ctx := context.Background()
		var o outcome
		var err error
		for range 2 {
			if o.Layout, err = cached.Layout(ctx, 1); err != nil {
				t.Fatalf("Layout: %v", err)
			}
			if o.Section, err = cached.LayoutSection(ctx, 1, 1); err != nil {
				t.Fatalf("LayoutSection: %v", err)
			}
			if o.Sales, err = cached.EventSales(ctx, 1); err != nil {
				t.Fatalf("EventSales: %v", err)
			}
			if o.Tickets, err = cached.SectionTickets(ctx, 1, 1); err != nil {
				t.Fatalf("SectionTickets: %v", err)
			}
		}
		o.WarmReloaded, err = cached.WarmLayout(ctx, 1)
		o.WarmFailed = err != nil
		o.ForgetFailed = NewSectionTicketsForgetter(deleter).ForgetSectionTickets(ctx, 1, []int64{1, 2}) != nil
		o.Reads = store.calls
		o.WarnedPerCall = strings.Contains(logs.String(), "cache read failed")
		return o
	}

	failing := &fakeCache{data: map[string][]byte{}, getErr: down, setErr: down}
	want := run(t, failing, failingDeleter{down})
	skipping := breakerOpenRedis(t)
	// Skipped means never sent: counted, not timed (a 100 ms bound failed
	// on a machine running the whole suite, the flaky tests' round).
	sent := &sentCounter{}
	skipping.AddHook(sent)
	got := run(t, skipping, skipping)
	if n := sent.sent.Load(); n != 0 {
		t.Errorf("%d commands sent to Redis with the breaker open; want none", n)
	}

	if !want.WarnedPerCall || got.WarnedPerCall {
		t.Errorf("per-call warnings: failing %v, skipped %v; want only the failing ones", want.WarnedPerCall, got.WarnedPerCall)
	}
	want.WarnedPerCall, got.WarnedPerCall = false, false
	// The one decided difference (2026-12-08): WarmLayout stops at a skipped
	// TTL read, where a failed one reloads the layout from the database.
	if !want.WarmReloaded || got.WarmReloaded || want.Reads["Layout"] != got.Reads["Layout"]+1 {
		t.Errorf("WarmLayout: failing reloaded %v (%d layout reads), skipped %v (%d); want only the failing one to reload",
			want.WarmReloaded, want.Reads["Layout"], got.WarmReloaded, got.Reads["Layout"])
	}
	got.WarmReloaded, got.Reads["Layout"] = want.WarmReloaded, want.Reads["Layout"]
	if !reflect.DeepEqual(got, want) {
		t.Errorf("with the breaker open:\n%+v\nwith the cache failing:\n%+v", got, want)
	}
	if want.Reads["Layout"] < 2 || !want.WarmReloaded || !want.WarmFailed || !want.ForgetFailed {
		t.Errorf("the reference itself: %+v; want every read from the database, the refresh and clear failed", want)
	}
}

type failingDeleter struct{ err error }

func (d failingDeleter) Delete(context.Context, ...string) error { return d.err }

// Cache warming with the breaker open fails as with the cache failing (the
// same counts), but stops at the skipped TTL read instead of reading the
// whole layout from Postgres for writes that would be skipped too (decided
// 2026-12-08), and logs nothing per skipped call (the breaker reports the
// outage). Real failures are still logged.
func TestWarmingWithTheCacheBreakerOpen(t *testing.T) {
	run := func(t *testing.T, c Cache) (WarmResult, int, string) {
		var logs bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer slog.SetDefault(old)
		store := &fakeStore{layout: testLayout(), sales: EventSales{EventID: 1, Status: "published", LayoutID: 1}}
		w := NewWarmer(&fakeSchedule{sales: []UpcomingSale{{1, 1}}}, NewCachedStore(store, c), func() time.Time { return now }, 15*time.Minute)
		result, err := w.WarmUpcoming(context.Background())
		if err == nil {
			t.Error("WarmUpcoming with every refresh failing: no error")
		}
		return result, store.calls["Layout"], logs.String()
	}

	down := errors.New("redis: connection refused")
	failing, failingReads, failingLog := run(t, &fakeCache{data: map[string][]byte{}, getErr: down, setErr: down})
	skipping, skippingReads, skippingLog := run(t, breakerOpenRedis(t))
	if failing != skipping || failing.Failed != 2 {
		t.Errorf("results: failing %+v, skipped %+v; want the same, both refreshes failed", failing, skipping)
	}
	if failingReads != 1 || skippingReads != 0 {
		t.Errorf("layout reads from the database: failing %d, skipped %d; want 1 (it tries), 0 (it stops at the skipped TTL read)", failingReads, skippingReads)
	}
	for _, line := range []string{"warm event sales failed", "warm layout failed"} {
		if !strings.Contains(failingLog, line) || strings.Contains(skippingLog, line) {
			t.Errorf("%q: logged on failure %v, when skipped %v; want only on failure", line, strings.Contains(failingLog, line), strings.Contains(skippingLog, line))
		}
	}
}
