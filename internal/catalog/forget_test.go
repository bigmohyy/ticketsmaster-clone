package catalog

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

// recordingDeleter records each Delete call's keys, or fails with err.
type recordingDeleter struct {
	calls [][]string
	err   error
}

func (d *recordingDeleter) Delete(_ context.Context, keys ...string) error {
	d.calls = append(d.calls, keys)
	return d.err
}

// The section tickets of each section are deleted in one call, each
// section once, in catalog's own key format; no section sends nothing; an
// error is passed on.
func TestForgetSectionTickets(t *testing.T) {
	ctx := context.Background()
	d := &recordingDeleter{}
	f := NewSectionTicketsForgetter(d)

	if err := f.ForgetSectionTickets(ctx, 7, []int64{3, 1, 3, 2, 1}); err != nil {
		t.Fatal(err)
	}
	want := []string{"catalog:section-tickets:v1:7:1", "catalog:section-tickets:v1:7:2", "catalog:section-tickets:v1:7:3"}
	if len(d.calls) != 1 || !slices.Equal(d.calls[0], want) {
		t.Errorf("calls %q; want one with %q", d.calls, want)
	}
	if want[0] != sectionTicketsCacheKey(7, 1) {
		t.Errorf("key %q; want what SectionTickets reads, %q", want[0], sectionTicketsCacheKey(7, 1))
	}

	if err := f.ForgetSectionTickets(ctx, 7, nil); err != nil || len(d.calls) != 1 {
		t.Errorf("no sections: %v, %d calls; want nothing sent", err, len(d.calls))
	}

	d.err = errors.New("redis down")
	if err := f.ForgetSectionTickets(ctx, 7, []int64{1}); !errors.Is(err, d.err) {
		t.Errorf("error %v; want the cache's", err)
	}
}

// On the real cache Redis (skipped without REDIS_URL), end to end through
// the read path: section detail's tickets cached by CachedStore are read
// from the cache until ForgetSectionTickets, then from the database again;
// another section's entry stays. This proves the forgetter deletes the very
// key SectionTickets reads, whatever its format and version.
func TestForgetSectionTicketsOnRedis(t *testing.T) {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set")
	}
	redisCache, err := cache.NewRedis(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = redisCache.Close() })
	ctx := context.Background()
	// Open the connection first (Ping, retried for up to 2 s): under the
	// whole suite with -race, opening it can take longer than a call's
	// 200 ms, and a failed read or write here would only count an extra
	// database read.
	for deadline := time.Now().Add(2 * time.Second); redisCache.Ping(ctx) != nil; {
		if time.Now().After(deadline) {
			t.Fatal("Redis didn't answer within 2 s")
		}
	}
	const eventID = -42 // no real event has it: the keys can't clash with real ones
	t.Cleanup(func() {
		_ = redisCache.Delete(context.Background(), sectionTicketsCacheKey(eventID, 1), sectionTicketsCacheKey(eventID, 2))
	})
	store := &fakeStore{tickets: []SectionTicket{{TicketID: 7, SeatID: 1, ReleaseID: 2, Status: "available"}}}
	cached := NewCachedStore(store, redisCache)
	read := func(section int64) {
		t.Helper()
		if tk, err := cached.SectionTickets(ctx, eventID, section); err != nil || len(tk) != 1 || tk[0].TicketID != 7 {
			t.Fatalf("SectionTickets(%d): %+v, %v", section, tk, err)
		}
	}
	for _, section := range []int64{1, 2, 1, 2} {
		read(section)
	}
	if n := store.calls["SectionTickets"]; n != 2 {
		t.Fatalf("%d database reads for two sections read twice; want 2 (then the cache)", n)
	}

	if err := NewSectionTicketsForgetter(redisCache).ForgetSectionTickets(ctx, eventID, []int64{1}); err != nil {
		t.Fatal(err)
	}
	read(1)
	if n := store.calls["SectionTickets"]; n != 3 {
		t.Errorf("%d database reads after the clear; want 3 (the cleared section read again)", n)
	}
	read(2)
	if n := store.calls["SectionTickets"]; n != 3 {
		t.Errorf("%d database reads; want still 3 (the other section kept)", n)
	}
}

// A changed layout's entry, warm marker and old sections are deleted in
// one call, in catalog's own key formats; an error is passed on.
func TestForgetLayout(t *testing.T) {
	ctx := context.Background()
	d := &recordingDeleter{}
	f := NewLayoutForgetter(d)
	if err := f.ForgetLayout(ctx, 4, []int64{9, 8, 9}); err != nil {
		t.Fatal(err)
	}
	want := []string{layoutCacheKey(4), layoutWarmMarkerKey(4), layoutSectionCacheKey(4, 8), layoutSectionCacheKey(4, 9)}
	if len(d.calls) != 1 || !slices.Equal(d.calls[0], want) {
		t.Errorf("calls %q; want one with %q", d.calls, want)
	}
	// Without sections: the layout and the marker.
	if err := f.ForgetLayout(ctx, 4, nil); err != nil || !slices.Equal(d.calls[1], want[:2]) {
		t.Errorf("no sections: %v, %q", err, d.calls)
	}
	d.err = errors.New("redis down")
	if err := f.ForgetLayout(ctx, 4, nil); !errors.Is(err, d.err) {
		t.Errorf("error %v; want the cache's", err)
	}
}

// A changed event's sale setup is deleted under catalog's own key; an
// error is passed on.
func TestForgetEventSales(t *testing.T) {
	ctx := context.Background()
	d := &recordingDeleter{}
	f := NewEventSalesForgetter(d)
	if err := f.ForgetEventSales(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if want := []string{"catalog:event-sales:v2:7"}; len(d.calls) != 1 || !slices.Equal(d.calls[0], want) {
		t.Errorf("calls %q; want one with %q", d.calls, want)
	}
	d.err = errors.New("redis down")
	if err := f.ForgetEventSales(ctx, 7); !errors.Is(err, d.err) {
		t.Errorf("error %v; want the cache's", err)
	}
}
