package catalog

import (
	"context"
	"errors"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// HoldTerms is how a hold created now for an event would be: whether the
// event is in rush, and so how long the hold would last (Step 4 design
// 4.2). The event page shows it, for the frontend's timer and the Phase 4
// waiting room.
type HoldTerms struct {
	Rush     bool
	Duration time.Duration
}

// HoldTermsReader says how a hold created now for an event would be:
// checkout's rule (checkout.Service.HoldTerms), wired in main, so catalog
// never imports checkout.
type HoldTermsReader interface {
	HoldTerms(ctx context.Context, eventID int64) (rush bool, length time.Duration, err error)
}

// holdTermsReader is an EventReader that adds the hold terms to another
// EventReader's data.
type holdTermsReader struct {
	next     EventReader
	terms    HoldTermsReader
	failures *logging.Throttled
}

// WithHoldTerms returns an EventReader that adds the hold terms to next's
// data. It goes under the EventMicroCache (decided 2026-12-05), so the
// terms are computed in its load: at most a second old, about one Redis
// read and one query a second per event, and never kept longer.
//
// A draft's, a cancelled or a postponed event's data gets no lookup: the
// page refuses a draft, and a cancelled or postponed event takes no holds
// (6.8), so its terms are zero (rush
// false, hold_duration_seconds 0). When the lookup fails, the page is
// still served, its terms unknown (null), and the failure is logged at
// most once per 10 s (decided 2026-12-08): the terms are a hint for the
// frontend's timer, never worth failing the event page for. Every failure
// is logged except a cancelled load (every waiting request left: nothing
// failed). A lookup still running at the load's deadline (5 s,
// eventLoadTimeout) fails with it and is logged like any other: the page
// is served with null terms, kept for the micro-cache's second like any
// load, instead of the 503 timeout a load past its deadline gives.
func WithHoldTerms(next EventReader, terms HoldTermsReader) EventReader {
	return holdTermsReader{next: next, terms: terms, failures: logging.NewThrottled(logging.ThrottleEvery, time.Now)}
}

// EventData returns next's data with the hold terms (nil when unknown).
func (r holdTermsReader) EventData(ctx context.Context, eventID int64) (EventData, error) {
	data, err := r.next.EventData(ctx, eventID)
	if err != nil || data.Event.Status == "draft" {
		return data, err
	}
	if data.Event.Status == eventCancelled || data.Event.Status == eventPostponed {
		data.HoldTerms = &HoldTerms{}
		return data, nil
	}
	rush, length, err := r.terms.HoldTerms(ctx, eventID)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(ctx.Err(), context.Canceled) { // not a cancelled load
			r.failures.Warn(ctx, "hold terms lookup failed; the event page goes out without them", "event_id", eventID, "error", err)
		}
		return data, nil
	}
	data.HoldTerms = &HoldTerms{Rush: rush, Duration: length}
	return data, nil
}
