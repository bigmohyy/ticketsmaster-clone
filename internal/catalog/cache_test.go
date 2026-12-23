package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestCachedStoreReadsTheDatabaseOnceThenTheCache(t *testing.T) {
	store := &fakeStore{
		layout:  testLayout(),
		sales:   EventSales{EventID: 1, Status: "published", LayoutID: 1},
		tickets: []SectionTicket{{TicketID: 7, SeatID: 1, ReleaseID: 2, Status: "available"}},
	}
	cached := NewCachedStore(store, newFakeCache())
	ctx := context.Background()

	for i := range 3 {
		if l, err := cached.Layout(ctx, 1); err != nil || l.Name != "Concert - End Stage" {
			t.Fatalf("Layout call %d: %+v, %v", i+1, l, err)
		}
		if s, err := cached.LayoutSection(ctx, 1, 1); err != nil || s.Name != "Floor" {
			t.Fatalf("LayoutSection call %d: %+v, %v", i+1, s, err)
		}
		if s, err := cached.EventSales(ctx, 1); err != nil || s.LayoutID != 1 {
			t.Fatalf("EventSales call %d: %+v, %v", i+1, s, err)
		}
		if tk, err := cached.SectionTickets(ctx, 1, 1); err != nil || len(tk) != 1 || tk[0].TicketID != 7 {
			t.Fatalf("SectionTickets call %d: %+v, %v", i+1, tk, err)
		}
	}
	for _, method := range []string{"Layout", "LayoutSection", "EventSales", "SectionTickets"} {
		if store.calls[method] != 1 {
			t.Errorf("%s read the database %d times, want 1 (then the cache)", method, store.calls[method])
		}
	}
}

func TestCachedStoreKeysAreSeparatePerID(t *testing.T) {
	store := &fakeStore{tickets: []SectionTicket{}}
	cached := NewCachedStore(store, newFakeCache())

	_, _ = cached.SectionTickets(context.Background(), 1, 1)
	_, _ = cached.SectionTickets(context.Background(), 1, 2) // another section
	_, _ = cached.SectionTickets(context.Background(), 2, 1) // another event

	if store.calls["SectionTickets"] != 3 {
		t.Errorf("database read %d times, want 3 (one per event and section)", store.calls["SectionTickets"])
	}
}

func TestCachedStoreSurvivesTheCacheBeingDown(t *testing.T) {
	down := errors.New("redis: connection refused")
	store := &fakeStore{layout: testLayout()}
	c := &fakeCache{data: map[string][]byte{}, getErr: down, setErr: down}
	cached := NewCachedStore(store, c)

	for range 2 {
		if _, err := cached.Layout(context.Background(), 1); err != nil {
			t.Fatalf("a cache outage made the request fail: %v", err)
		}
	}
	if store.calls["Layout"] != 2 {
		t.Errorf("database read %d times, want 2 (no cache to help)", store.calls["Layout"])
	}
	// The read failed, so Redis is down: writing would only add another
	// timeout to the request.
	if c.setCalls != 0 {
		t.Errorf("Set called %d times after the read failed, want 0", c.setCalls)
	}
}

// A write can still fail on its own (the read worked): that is only logged,
// and still logged now that skipped calls aren't (the breaker reports
// those).
func TestCachedStoreSurvivesAFailedWrite(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	c := &fakeCache{data: map[string][]byte{}, setErr: errors.New("redis: OOM")}
	cached := NewCachedStore(&fakeStore{layout: testLayout()}, c)

	if _, err := cached.Layout(context.Background(), 1); err != nil {
		t.Fatalf("a failed cache write made the request fail: %v", err)
	}
	if !strings.Contains(logs.String(), "cache write failed") || !strings.Contains(logs.String(), "redis: OOM") {
		t.Errorf("log %q; want the write failure", logs.String())
	}
	if c.setCalls != 1 {
		t.Errorf("Set called %d times, want 1 (the read worked, so it tries)", c.setCalls)
	}
}

func TestCachedStoreIgnoresAnUnreadableEntry(t *testing.T) {
	c := newFakeCache()
	c.data[layoutCacheKey(1)] = []byte("not json")
	cached := NewCachedStore(&fakeStore{layout: testLayout()}, c)

	got, err := cached.Layout(context.Background(), 1)
	if err != nil || got.Name != "Concert - End Stage" {
		t.Fatalf("got %+v, %v; want the layout from the database", got, err)
	}
	// The bad entry was replaced with a good one.
	var stored Layout
	if err := json.Unmarshal(c.data[layoutCacheKey(1)], &stored); err != nil || stored.ID != 1 {
		t.Errorf("cache still holds %q", c.data[layoutCacheKey(1)])
	}
}

func TestCachedStoreDoesNotCacheNotFound(t *testing.T) {
	c := newFakeCache()
	cached := NewCachedStore(&fakeStore{layoutErr: errLayoutNotFound, salesErr: errEventNotFound}, c)

	if _, err := cached.Layout(context.Background(), 9); !errors.Is(err, errLayoutNotFound) {
		t.Fatalf("Layout err = %v, want errLayoutNotFound", err)
	}
	if _, err := cached.EventSales(context.Background(), 9); !errors.Is(err, errEventNotFound) {
		t.Fatalf("EventSales err = %v, want errEventNotFound", err)
	}
	if len(c.data) != 0 {
		t.Errorf("cache holds %d entries, want none", len(c.data))
	}
}

func TestRefreshLayoutOverwritesTheCachedLayout(t *testing.T) {
	c := newFakeCache()
	c.data[layoutCacheKey(1)] = []byte(`{"ID":1,"Name":"old name"}`)
	cached := NewCachedStore(&fakeStore{layout: testLayout()}, c)

	if err := cached.RefreshLayout(context.Background(), 1); err != nil {
		t.Fatalf("RefreshLayout: %v", err)
	}
	got, err := cached.Layout(context.Background(), 1)
	if err != nil || got.Name != "Concert - End Stage" {
		t.Errorf("after RefreshLayout: %q, %v; want the database's version", got.Name, err)
	}
}

func TestRefreshLayoutAlsoStoresEachSection(t *testing.T) {
	c := newFakeCache()
	store := &fakeStore{layout: testLayout()}
	cached := NewCachedStore(store, c)

	if err := cached.RefreshLayout(context.Background(), 1); err != nil {
		t.Fatalf("RefreshLayout: %v", err)
	}
	got, err := cached.LayoutSection(context.Background(), 1, 1)
	if err != nil || got.Name != "Floor" || len(got.Rows) != 2 {
		t.Fatalf("LayoutSection = %+v, %v; want Floor with 2 rows", got, err)
	}
	if store.calls["LayoutSection"] != 0 {
		t.Error("the section was read from the database; RefreshLayout should have cached it")
	}
	if c.setManyCalls != 1 {
		t.Errorf("RefreshLayout used %d SetMany calls, want 1 round trip for everything", c.setManyCalls)
	}
}

// A draft is "not found" to fans; caching it would keep it not found for
// 24h after the event is published.
func TestCachedStoreNeverCachesADraft(t *testing.T) {
	c := newFakeCache()
	store := &fakeStore{sales: EventSales{EventID: 2, Status: "draft", LayoutID: 1}}
	cached := NewCachedStore(store, c)

	for range 2 {
		if _, err := cached.EventSales(context.Background(), 2); err != nil {
			t.Fatalf("EventSales: %v", err)
		}
	}
	if err := cached.RefreshEventSales(context.Background(), 2); err != nil {
		t.Fatalf("RefreshEventSales: %v", err)
	}
	if len(c.data) != 0 {
		t.Errorf("cache holds %v, want nothing for a draft", c.data)
	}
	if store.calls["EventSales"] != 3 {
		t.Errorf("database read %d times, want 3 (a draft always comes from the database)", store.calls["EventSales"])
	}

	// Once published, the next read sees it, and it is cached from then on.
	store.sales.Status = "published"
	got, _ := cached.EventSales(context.Background(), 2)
	if got.Status != "published" || len(c.data) != 1 {
		t.Errorf("after publishing: status %q, %d cached entries; want published, 1", got.Status, len(c.data))
	}
}

func TestRefreshEventSalesOverwritesTheCachedEntry(t *testing.T) {
	c := newFakeCache()
	c.data[eventSalesCacheKey(1)] = []byte(`{"EventID":1,"Status":"draft"}`)
	cached := NewCachedStore(&fakeStore{sales: EventSales{EventID: 1, Status: "published", LayoutID: 1}}, c)

	if err := cached.RefreshEventSales(context.Background(), 1); err != nil {
		t.Fatalf("RefreshEventSales: %v", err)
	}
	got, err := cached.EventSales(context.Background(), 1)
	if err != nil || got.Status != "published" {
		t.Errorf("after RefreshEventSales: %q, %v; want the database's version", got.Status, err)
	}
}

func TestRefreshFailsWhenTheDatabaseDoes(t *testing.T) {
	down := errors.New("connection refused")
	cached := NewCachedStore(&fakeStore{layoutErr: down, salesErr: down}, newFakeCache())

	if err := cached.RefreshLayout(context.Background(), 1); !errors.Is(err, down) {
		t.Errorf("RefreshLayout err = %v, want %v", err, down)
	}
	if err := cached.RefreshEventSales(context.Background(), 1); !errors.Is(err, down) {
		t.Errorf("RefreshEventSales err = %v, want %v", err, down)
	}
}

func TestCacheKeys(t *testing.T) {
	tests := map[string]string{
		layoutCacheKey(1):            "catalog:layout:v2:1",
		layoutSectionCacheKey(1, 2):  "catalog:layout-section:v1:1:2",
		layoutWarmMarkerKey(1):       "catalog:layout-warm:v2-v1:1",
		eventSalesCacheKey(1):        "catalog:event-sales:v2:1",
		sectionTicketsCacheKey(1, 2): "catalog:section-tickets:v1:1:2",
	}
	for got, want := range tests {
		if got != want {
			t.Errorf("key = %q, want %q", got, want)
		}
	}
}

func TestWarmLayoutReloadsOnlyWhenAboutToExpire(t *testing.T) {
	tests := []struct {
		name         string
		marker       bool          // the worker's marker is cached
		left         time.Duration // time left on the marker
		fanLayout    bool          // a fan's request cached the layout (24h), without its sections
		wantReloaded bool
	}{
		{"nothing cached", false, 0, false, true},
		{"marker with little time left", true, time.Hour, false, true},
		{"marker with long enough left", true, 20 * time.Hour, false, false},
		// The bug the marker fixes: the layout key alone looks fresh, but
		// the sections were never cached.
		{"a fan cached the layout, no marker", false, 0, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeCache()
			if tt.marker {
				c.data[layoutWarmMarkerKey(1)] = []byte("1")
				c.setTTL(layoutWarmMarkerKey(1), tt.left)
			}
			if tt.fanLayout {
				c.data[layoutCacheKey(1)] = []byte(`{"ID":1}`)
				c.setTTL(layoutCacheKey(1), 24*time.Hour)
			}
			store := &fakeStore{layout: testLayout()}

			reloaded, err := NewCachedStore(store, c).WarmLayout(context.Background(), 1)
			if err != nil {
				t.Fatal(err)
			}
			if reloaded != tt.wantReloaded || (store.calls["Layout"] == 1) != tt.wantReloaded {
				t.Errorf("reloaded = %v, database reads = %d; want reloaded = %v", reloaded, store.calls["Layout"], tt.wantReloaded)
			}
		})
	}
}

// RefreshLayout writes the marker after the layout and every section, with
// the same lifetime, so a fresh marker proves all of them were written.
func TestRefreshLayoutWritesTheMarker(t *testing.T) {
	c := newFakeCache()
	if err := NewCachedStore(&fakeStore{layout: testLayout()}, c).RefreshLayout(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{layoutWarmMarkerKey(1), layoutCacheKey(1), layoutSectionCacheKey(1, 1)} {
		if _, ok := c.data[key]; !ok {
			t.Errorf("%s was not written", key)
		}
		if c.ttls[key] != layoutCacheTTL {
			t.Errorf("%s lives %s, want %s like the others", key, c.ttls[key], layoutCacheTTL)
		}
	}
	if c.setManyCalls != 1 || c.setCalls != 1 {
		t.Errorf("%d SetMany and %d Set calls, want 1 of each: the entries, then the marker", c.setManyCalls, c.setCalls)
	}
}

// SetMany is not all-or-nothing. When it fails, some sections may be
// missing, so the marker must not be written: the worker would then skip
// the layout for 12 hours with sections missing.
func TestRefreshLayoutWritesNoMarkerAfterAFailedWrite(t *testing.T) {
	c := newFakeCache()
	c.setManyErr = errors.New("redis: i/o timeout")

	err := NewCachedStore(&fakeStore{layout: testLayout()}, c).RefreshLayout(context.Background(), 1)
	if !errors.Is(err, c.setManyErr) {
		t.Errorf("RefreshLayout err = %v, want the SetMany error", err)
	}
	if _, ok := c.data[layoutWarmMarkerKey(1)]; ok {
		t.Error("the marker was written although the entries may not all have been")
	}
}

// A layout fans can't see is never cached (it must not stay hidden once
// its event is published), and RefreshLayout doesn't warm it.
func TestCachedStoreNeverCachesAHiddenLayout(t *testing.T) {
	hidden := testLayout()
	hidden.Public = false
	store := &fakeStore{layout: hidden}
	c := newFakeCache()
	cached := NewCachedStore(store, c)
	for range 2 {
		if _, err := cached.Layout(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	if store.calls["Layout"] != 2 || len(c.data) != 0 {
		t.Errorf("database reads %d, cache %v; want 2 reads and nothing cached", store.calls["Layout"], c.data)
	}
	if err := cached.RefreshLayout(context.Background(), 1); err != nil || len(c.data) != 0 {
		t.Errorf("RefreshLayout: %v, cache %v; want nothing written", err, c.data)
	}
}
