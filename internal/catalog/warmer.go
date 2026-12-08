package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

// UpcomingSale is an event with a sale window opening soon, and the layout
// its seat map uses.
type UpcomingSale struct {
	EventID  int64
	LayoutID int64
}

// SaleScheduleReader finds events whose sale opens soon. *Repository
// implements it.
type SaleScheduleReader interface {
	EventsOpeningSoon(ctx context.Context, from, to time.Time) ([]UpcomingSale, error)
}

// CacheRefresher reloads cache entries from the database. *CachedStore
// implements it.
type CacheRefresher interface {
	WarmLayout(ctx context.Context, layoutID int64) (reloaded bool, err error)
	RefreshEventSales(ctx context.Context, eventID int64) error
}

// warmLookback also covers windows that opened a little while ago, so a
// sale that opened while the worker was restarting is still warmed.
const warmLookback = 5 * time.Minute

// Warmer fills the cache before sales open (cache warming, also called
// refresh-ahead). When a popular sale opens, thousands of fans ask for the
// same seat map in the same second; if the cache is empty then, every one
// of them misses and goes to Postgres at once.
//
// It warms what every seat map request reads: the layout (and its
// sections) and the event's sale setup. Section tickets are not warmed:
// they live 60s and change with every hold, so a warm copy would be gone
// or wrong by the time the sale opens.
//
// For now it warms every published event opening soon. Phase 3 narrows it
// to high-demand events only.
type Warmer struct {
	events SaleScheduleReader
	cache  CacheRefresher
	now    func() time.Time
	lead   time.Duration
}

// NewWarmer returns a Warmer that warms events with a sale window opening
// within lead from now.
func NewWarmer(events SaleScheduleReader, cache CacheRefresher, now func() time.Time, lead time.Duration) *Warmer {
	return &Warmer{events: events, cache: cache, now: now, lead: lead}
}

// WarmResult says what one warming run did.
type WarmResult struct {
	Events       int // events with a sale opening soon
	EventSales   int // events whose sale setup was refreshed
	Layouts      int // distinct layouts reloaded
	LayoutsFresh int // distinct layouts skipped: still cached for long enough
	Failed       int // refreshes that failed (sale setups and layouts)
}

// attempted is how many refreshes the run tried.
func (r WarmResult) attempted() int {
	return r.EventSales + r.Layouts + r.LayoutsFresh + r.Failed
}

// WarmUpcoming refreshes the cached sale setup and layout of every event
// whose sale opens soon. A layout shared by several events is checked
// once, and reloaded only when it is about to expire (WarmLayout).
//
// One refresh failing doesn't stop the others. The run returns an error
// when it can't find the events, when every refresh failed (Redis is
// probably down: the job then logs at ERROR, not as a quiet success), and
// when ctx ends (shutdown): it stops at once instead of failing every
// remaining refresh one by one.
func (w *Warmer) WarmUpcoming(ctx context.Context) (WarmResult, error) {
	now := w.now()
	sales, err := w.events.EventsOpeningSoon(ctx, now.Add(-warmLookback), now.Add(w.lead))
	if err != nil {
		return WarmResult{}, fmt.Errorf("warm cache: %w", err)
	}

	result := WarmResult{Events: len(sales)}
	seen := make(map[int64]bool, len(sales))
	for _, s := range sales {
		if err := w.cache.RefreshEventSales(ctx, s.EventID); err != nil {
			if ctx.Err() != nil {
				return result, fmt.Errorf("warm cache: %w", ctx.Err())
			}
			result.Failed++
			if !errors.Is(err, cache.ErrSkipped) { // the breaker logs the outage
				slog.WarnContext(ctx, "warm event sales failed", "event_id", s.EventID, "error", err)
			}
		} else {
			result.EventSales++
		}

		if seen[s.LayoutID] {
			continue
		}
		seen[s.LayoutID] = true

		reloaded, err := w.cache.WarmLayout(ctx, s.LayoutID)
		switch {
		case err != nil && ctx.Err() != nil:
			return result, fmt.Errorf("warm cache: %w", ctx.Err())
		case err != nil:
			result.Failed++
			if !errors.Is(err, cache.ErrSkipped) { // the breaker logs the outage
				slog.WarnContext(ctx, "warm layout failed", "layout_id", s.LayoutID, "event_id", s.EventID, "error", err)
			}
		case reloaded:
			result.Layouts++
		default:
			result.LayoutsFresh++
		}
	}

	if result.Failed > 0 && result.Failed == result.attempted() {
		return result, fmt.Errorf("warm cache: all %d refreshes failed", result.Failed)
	}
	return result, nil
}
