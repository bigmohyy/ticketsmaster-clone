package catalog

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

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

// On the real cache Redis (skipped without REDIS_URL): what CachedStore
// cached for a section is gone after ForgetSectionTickets, so the next read
// goes to the database; another section's entry stays.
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
	const eventID = -42 // no real event has it: the keys can't clash with real ones
	forgotten, kept := sectionTicketsCacheKey(eventID, 1), sectionTicketsCacheKey(eventID, 2)
	t.Cleanup(func() { _ = redisCache.Delete(context.Background(), forgotten, kept) })
	for _, key := range []string{forgotten, kept} {
		if err := redisCache.Set(ctx, key, []byte("[]"), sectionTicketsCacheTTL); err != nil {
			t.Fatal(err)
		}
	}

	if err := NewSectionTicketsForgetter(redisCache).ForgetSectionTickets(ctx, eventID, []int64{1}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := redisCache.Get(ctx, forgotten); err != nil || found {
		t.Errorf("forgotten section: found %v, %v; want gone", found, err)
	}
	if _, found, err := redisCache.Get(ctx, kept); err != nil || !found {
		t.Errorf("other section: found %v, %v; want kept", found, err)
	}
}
