package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

// Cache stores bytes for a limited time. *cache.Redis implements it.
//
// The interface is declared here, where it is used, rather than in the
// cache package: catalog says what it needs, and tests pass a fake.
type Cache interface {
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// SetMany stores several keys in one round trip.
	SetMany(ctx context.Context, values map[string][]byte, ttl time.Duration) error
	// TTL returns how long key has left; found is false when it is missing.
	TTL(ctx context.Context, key string) (left time.Duration, found bool, err error)
}

// Store is everything the seat map reads. *Repository implements it, and so
// does *CachedStore, which wraps it.
type Store interface {
	LayoutReader
	LayoutSectionReader
	EventSalesReader
	SectionTicketsReader
}

// How long each kind of data stays in the cache. See docs/api-design.md →
// "Caching plan".
const (
	// Layouts almost never change. Once organizers can edit them (step 6),
	// an edit deletes the cached copy at once; the TTL is only the safety
	// net in case that delete fails. (Browsers keep their copy for 1 hour
	// only, see layoutMaxAge: we can delete from Redis, but never from a
	// fan's browser.)
	// The same goes for each section's entry.
	layoutCacheTTL = 24 * time.Hour
	// The event's status, prices and windows change only when the organizer
	// edits the sale, publishes the event or cancels it; each of those will
	// delete the key (step 6). Until then a change can take up to 24h to
	// show on section detail.
	eventSalesCacheTTL = 24 * time.Hour
	// Ticket statuses change with every hold and sale; each change deletes
	// the key (step 4). The short TTL caps the one race invalidation can't
	// prevent: a reader storing what it read just before a writer's delete.
	sectionTicketsCacheTTL = 60 * time.Second
)

// Cache key versions. Bump one whenever its type's fields change, so new
// code never reads entries in the old format: they are never asked for
// again and expire on their own. LayoutSection is part of Layout, so a
// change to it bumps both layout versions. The worker's warm marker has
// both layout versions in its key, so bumping either one also makes the
// old marker invisible, and the new entries are written at once.
const (
	layoutCacheVersion         = "v2" // v2: Layout gained Public
	layoutSectionCacheVersion  = "v1"
	eventSalesCacheVersion     = "v2" // v2: EventSales gained TicketLimit
	sectionTicketsCacheVersion = "v1"
)

// CachedStore is a Store that checks the cache before the database
// (cache-aside). It wraps another Store (the repository) and has the same
// methods, so the service uses it without knowing it is there: the
// decorator pattern.
//
// The cache never makes a request fail: if it is down or holds something
// unreadable, the data is read from the database as if there were no cache.
type CachedStore struct {
	next  Store
	cache Cache
}

// NewCachedStore returns a Store that serves from c when it can, and
// otherwise reads from next and keeps the result in c.
func NewCachedStore(next Store, c Cache) *CachedStore {
	return &CachedStore{next: next, cache: c}
}

// Layout returns a layout, from the cache when it holds one. A layout fans
// may not see is never cached, like a draft's sale setup: it must not stick
// around after its event is published. (Hiding one again, an event going
// back to draft, deletes its keys: build step 5 of step 6.)
func (c *CachedStore) Layout(ctx context.Context, layoutID int64) (Layout, error) {
	return getOrLoad(ctx, c.cache, layoutCacheKey(layoutID), layoutCacheTTL, isPublic,
		func(ctx context.Context) (Layout, error) { return c.next.Layout(ctx, layoutID) })
}

// LayoutSection returns one section of a layout, from the cache when it
// holds it. Each section has its own entry, so section detail reads a few
// kilobytes instead of the whole layout.
func (c *CachedStore) LayoutSection(ctx context.Context, layoutID, sectionID int64) (LayoutSection, error) {
	return getOrLoad(ctx, c.cache, layoutSectionCacheKey(layoutID, sectionID), layoutCacheTTL, always[LayoutSection],
		func(ctx context.Context) (LayoutSection, error) {
			return c.next.LayoutSection(ctx, layoutID, sectionID)
		})
}

// layoutRefreshBelow is how much time a cached layout must have left for
// WarmLayout to skip it. Twelve hours is far longer than any opening rush,
// so a layout that passes the check can't expire during one.
const layoutRefreshBelow = 12 * time.Hour

// WarmLayout makes sure a layout and all its sections are cached for at
// least layoutRefreshBelow more. It reloads them (RefreshLayout) only when
// the worker's marker is missing or has less time left, so the worker,
// which runs every minute for each sale opening soon, doesn't re-read a
// whole stadium from Postgres every time. reloaded says whether it did.
//
// It checks the marker, not the layout's own key (decided 2026-11-22): a
// fan's GET /layouts caches the layout without its sections, so a fresh
// layout key doesn't mean the sections are cached. Only RefreshLayout
// writes the marker, right after the layout and every section were all
// written, so a fresh marker does. If Redis evicted one section later
// (LFU), the first request needing it reloads it; if it evicted the
// marker, everything is reloaded, the safe direction. If the TTL can't be
// read, it reloads too, except when the cache's breaker skipped the read
// (cache.ErrSkipped, decided 2026-12-08): the writes would be skipped too,
// so reading a whole stadium from Postgres would be wasted; it returns the
// error at once.
func (c *CachedStore) WarmLayout(ctx context.Context, layoutID int64) (reloaded bool, err error) {
	left, found, err := c.cache.TTL(ctx, layoutWarmMarkerKey(layoutID))
	if errors.Is(err, cache.ErrSkipped) {
		return false, err
	}
	if err == nil && found && left >= layoutRefreshBelow {
		return false, nil
	}
	return true, c.RefreshLayout(ctx, layoutID)
}

// RefreshLayout reloads a layout from the database into the cache: the
// whole layout and each of its sections, whether or not they are cached
// already, which also restarts their TTL. The worker calls it before a sale
// opens (cache warming), so the opening rush starts with a warm cache and
// the entries can't expire in the middle of it.
//
// The entries are written in one round trip (SetMany): a stadium has about
// 150 sections, and this runs every minute before a sale.
//
// Then, only if all of them were written, the worker's marker (see
// WarmLayout): SetMany is not all-or-nothing, and a marker saved next to
// half the sections would make the worker skip this layout for 12 hours.
// The marker is written a moment after the others, so it outlives them by
// that moment; WarmLayout reloads 12 hours early, so that never matters.
func (c *CachedStore) RefreshLayout(ctx context.Context, layoutID int64) error {
	layout, err := c.next.Layout(ctx, layoutID)
	if err != nil {
		return err
	}
	if !layout.Public {
		return nil // never cached (see Layout); the worker warms published events only anyway
	}
	values := make(map[string][]byte, len(layout.Sections)+1)
	if values[layoutCacheKey(layoutID)], err = encode(layoutCacheKey(layoutID), layout); err != nil {
		return err
	}
	for _, section := range layout.Sections {
		key := layoutSectionCacheKey(layoutID, section.ID)
		if values[key], err = encode(key, section); err != nil {
			return err
		}
	}
	if err := c.cache.SetMany(ctx, values, layoutCacheTTL); err != nil {
		return err
	}
	// Its value doesn't matter, only that it exists and how long it has left.
	return c.cache.Set(ctx, layoutWarmMarkerKey(layoutID), []byte("1"), layoutCacheTTL)
}

// EventSales returns an event's sale setup, from the cache when it holds it.
//
// A draft is never cached: fans get "not found" for it, and like any
// not-found it must not stick around after the event is published. Drafts
// are rarely asked for, so always reading them from Postgres costs little.
func (c *CachedStore) EventSales(ctx context.Context, eventID int64) (EventSales, error) {
	return getOrLoad(ctx, c.cache, eventSalesCacheKey(eventID), eventSalesCacheTTL, notDraft,
		func(ctx context.Context) (EventSales, error) { return c.next.EventSales(ctx, eventID) })
}

// isPublic says whether a layout may be cached: only one fans may see.
func isPublic(l Layout) bool { return l.Public }

// notDraft says whether an event's sale setup may be cached.
func notDraft(s EventSales) bool { return s.Status != "draft" }

// RefreshEventSales reloads an event's sale setup into the cache, like
// RefreshLayout. Every section, summary and ticket list request reads it
// first, so it must not expire during the opening rush either.
func (c *CachedStore) RefreshEventSales(ctx context.Context, eventID int64) error {
	sales, err := c.next.EventSales(ctx, eventID)
	if err != nil {
		return err
	}
	if !notDraft(sales) {
		return nil // never cached, see EventSales
	}
	return put(ctx, c.cache, eventSalesCacheKey(eventID), sales, eventSalesCacheTTL)
}

// SectionTickets returns the event's tickets in a section, from the cache
// when it holds them.
func (c *CachedStore) SectionTickets(ctx context.Context, eventID, sectionID int64) ([]SectionTicket, error) {
	return getOrLoad(ctx, c.cache, sectionTicketsCacheKey(eventID, sectionID), sectionTicketsCacheTTL, always[[]SectionTicket],
		func(ctx context.Context) ([]SectionTicket, error) {
			return c.next.SectionTickets(ctx, eventID, sectionID)
		})
}

// getOrLoad is cache-aside for any type: return the cached value at key, or
// call load, store what it returns for ttl (when cacheable says it may be
// cached), and return it.
//
// Errors from load, "not found" included, are returned as they are and never
// cached. Cache errors are only logged: the value is loaded as if there were
// no cache. A call the cache's breaker skipped (cache.ErrSkipped: Redis
// failed less than 5 s ago) is handled the same, but not logged here: the
// breaker logs the outage, with how many calls it skipped, at most every
// 10 s, and one line per skipped call would flood the log at full request
// speed.
func getOrLoad[T any](ctx context.Context, c Cache, key string, ttl time.Duration,
	cacheable func(T) bool, load func(context.Context) (T, error)) (T, error) {
	// 1. Try the cache.
	b, found, err := c.Get(ctx, key)
	readFailed := err != nil
	if readFailed {
		if !errors.Is(err, cache.ErrSkipped) {
			slog.WarnContext(ctx, "cache read failed, using the database", "key", key, "error", err)
		}
	} else if found {
		var v T
		if err := json.Unmarshal(b, &v); err == nil {
			return v, nil
		}
		slog.WarnContext(ctx, "cache entry unreadable, using the database", "key", key)
	}

	// 2. A miss: load from the database.
	v, err := load(ctx)
	if err != nil {
		var zero T
		return zero, err
	}

	// 3. Keep it for next time. A failure here only means the next request
	// misses too. If the read just failed, Redis is most likely down, and
	// trying to write would only make the fan wait another timeout.
	if readFailed || !cacheable(v) {
		return v, nil
	}
	if err := put(ctx, c, key, v, ttl); err != nil && !errors.Is(err, cache.ErrSkipped) {
		slog.WarnContext(ctx, "cache write failed", "key", key, "error", err)
	}
	return v, nil
}

// always is the cacheable test for values that are always cached.
func always[T any](T) bool { return true }

// put stores v at key as JSON.
func put[T any](ctx context.Context, c Cache, key string, v T, ttl time.Duration) error {
	b, err := encode(key, v)
	if err != nil {
		return err
	}
	return c.Set(ctx, key, b, ttl)
}

// encode turns v into the JSON stored at key.
func encode[T any](key string, v T) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode cache entry %s: %w", key, err)
	}
	return b, nil
}

// Cache keys are "feature:thing:version:ids". The "catalog:" prefix keeps
// them apart from other features' keys.

// layoutCacheKey is e.g. "catalog:layout:v1:1".
func layoutCacheKey(layoutID int64) string {
	return "catalog:layout:" + layoutCacheVersion + ":" + strconv.FormatInt(layoutID, 10)
}

// layoutWarmMarkerKey is e.g. "catalog:layout-warm:v1-v1:1": written only
// by the worker, once it has cached layout 1 and all its sections. Its
// version is the layout's and the section's together (see the versions).
func layoutWarmMarkerKey(layoutID int64) string {
	return "catalog:layout-warm:" + layoutCacheVersion + "-" + layoutSectionCacheVersion + ":" +
		strconv.FormatInt(layoutID, 10)
}

// layoutSectionCacheKey is e.g. "catalog:layout-section:v1:1:2" (layout 1,
// section 2).
func layoutSectionCacheKey(layoutID, sectionID int64) string {
	return "catalog:layout-section:" + layoutSectionCacheVersion + ":" +
		strconv.FormatInt(layoutID, 10) + ":" + strconv.FormatInt(sectionID, 10)
}

// eventSalesCacheKey is e.g. "catalog:event-sales:v2:1".
func eventSalesCacheKey(eventID int64) string {
	return "catalog:event-sales:" + eventSalesCacheVersion + ":" + strconv.FormatInt(eventID, 10)
}

// sectionTicketsCacheKey is e.g. "catalog:section-tickets:v1:1:2" (event 1,
// section 2).
func sectionTicketsCacheKey(eventID, sectionID int64) string {
	return "catalog:section-tickets:" + sectionTicketsCacheVersion + ":" +
		strconv.FormatInt(eventID, 10) + ":" + strconv.FormatInt(sectionID, 10)
}
