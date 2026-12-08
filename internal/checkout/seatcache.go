package checkout

import (
	"context"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// SeatCache is what checkout needs of the catalog's cached seat statuses
// (catalog.SectionTicketsForgetter, wired in main; decided 2026-12-08): the
// key format stays catalog's, and neither package imports the other.
type SeatCache interface {
	ForgetSectionTickets(ctx context.Context, eventID int64, sectionIDs []int64) error
}

// seatCacheTimeout bounds clearing the sections of one change (one Redis
// call, with the cache's own 200ms limit), which runs apart from the
// request's cancellation.
const seatCacheTimeout = time.Second

// seatForgetter clears the cached seat statuses of the sections a hold
// change touched, after its commit (Step 4 design 4.7): every hold, change,
// release and expiry, the worker's too. Tried once (decided 2026-12-08): a
// failure is logged at most once per 10 s, never fails what already
// committed, and section detail shows the old statuses for at most their
// 60 s TTL. It runs apart from the request's cancellation, within
// seatCacheTimeout, so a fan who has gone doesn't leave a stale seat, and
// its failures are always logged. The cache is only ever a picture: every
// claim is decided in Postgres (4.1).
type seatForgetter struct {
	seats    SeatCache // nil without Redis: nothing to clear
	failures *logging.Throttled
}

func newSeatForgetter(seats SeatCache) seatForgetter {
	return seatForgetter{seats: seats, failures: logging.NewThrottled(logging.ThrottleEvery, time.Now)}
}

// forget clears the sections of the changed tickets of the event. Nothing
// changed sends nothing.
func (f seatForgetter) forget(ctx context.Context, eventID int64, changed ...[]ticketInSection) {
	if f.seats == nil {
		return
	}
	var sections []int64
	for _, tickets := range changed {
		for _, t := range tickets {
			sections = append(sections, t.SectionID)
		}
	}
	if len(sections) == 0 {
		return
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), seatCacheTimeout)
	defer cancel()
	if err := f.seats.ForgetSectionTickets(clearCtx, eventID, sections); err != nil {
		f.failures.Warn(ctx, "seat cache clear failed; section detail may show old statuses for up to 60 s", "event_id", eventID, "error", err)
	}
}
