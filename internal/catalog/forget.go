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
