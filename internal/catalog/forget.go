package catalog

import (
	"context"
	"slices"
)

// KeyDeleter deletes cache keys in one round trip (*cache.Redis).
type KeyDeleter interface {
	Delete(ctx context.Context, keys ...string) error
}

// SectionTicketsForgetter deletes cached section tickets (the seat
// statuses section detail shows) once they have changed. Checkout calls it
// after every hold change commits (Step 4 design 4.7), through its own
// interface wired in main (decided 2026-12-08), so the key format and its
// version stay catalog's and neither package imports the other.
type SectionTicketsForgetter struct {
	cache KeyDeleter
}

// NewSectionTicketsForgetter returns a forgetter deleting from c, the cache
// Redis.
func NewSectionTicketsForgetter(c KeyDeleter) *SectionTicketsForgetter {
	return &SectionTicketsForgetter{cache: c}
}

// ForgetSectionTickets deletes the event's cached tickets of each section,
// in one round trip. Duplicate sections are deleted once; none deletes
// nothing and sends nothing.
func (f *SectionTicketsForgetter) ForgetSectionTickets(ctx context.Context, eventID int64, sectionIDs []int64) error {
	ids := slices.Compact(slices.Sorted(slices.Values(sectionIDs)))
	if len(ids) == 0 {
		return nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = sectionTicketsCacheKey(eventID, id)
	}
	return f.cache.Delete(ctx, keys...)
}

// LayoutForgetter deletes a layout's cached entries once the organizer
// changed it (docs/api-design.md 6.5): the whole layout, the worker's warm
// marker and each section's entry. The organizer side calls it after the
// change commits, through its own interface wired in main, like
// SectionTicketsForgetter.
type LayoutForgetter struct {
	cache KeyDeleter
}

// NewLayoutForgetter returns a forgetter deleting from c, the cache Redis.
func NewLayoutForgetter(c KeyDeleter) *LayoutForgetter {
	return &LayoutForgetter{cache: c}
}

// ForgetLayout deletes the layout's entry, its warm marker and the entries
// of sectionIDs (the sections it had before the change), in one round trip.
func (f *LayoutForgetter) ForgetLayout(ctx context.Context, layoutID int64, sectionIDs []int64) error {
	ids := slices.Compact(slices.Sorted(slices.Values(sectionIDs)))
	keys := make([]string, 0, len(ids)+2)
	keys = append(keys, layoutCacheKey(layoutID), layoutWarmMarkerKey(layoutID))
	for _, id := range ids {
		keys = append(keys, layoutSectionCacheKey(layoutID, id))
	}
	return f.cache.Delete(ctx, keys...)
}

// EventSalesForgetter deletes an event's cached sale setup (status, ticket
// limit, prices and windows) once the organizer changed the event
// (docs/api-design.md 6.6), after the change commits, through the
// organizer side's own interface wired in main, like LayoutForgetter.
type EventSalesForgetter struct {
	cache KeyDeleter
}

// NewEventSalesForgetter returns a forgetter deleting from c, the cache
// Redis.
func NewEventSalesForgetter(c KeyDeleter) *EventSalesForgetter {
	return &EventSalesForgetter{cache: c}
}

// ForgetEventSales deletes the event's sale setup entry.
func (f *EventSalesForgetter) ForgetEventSales(ctx context.Context, eventID int64) error {
	return f.cache.Delete(ctx, eventSalesCacheKey(eventID))
}
