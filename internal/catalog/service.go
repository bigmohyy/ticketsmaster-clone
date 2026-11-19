package catalog

import (
	"context"
	"time"
)

// EventReader loads event data. *Repository implements it; tests pass a fake,
// so the business rules can be tested without a database.
type EventReader interface {
	EventData(ctx context.Context, eventID int64) (EventData, error)
}

// Service applies the catalog's business rules. It knows nothing about HTTP
// or SQL: plain values in, results or apperr errors out.
type Service struct {
	events EventReader
	now    func() time.Time
}

// NewService returns a Service reading from events. now tells the current
// time; main passes time.Now, tests pass a fixed time.
func NewService(events EventReader, now func() time.Time) *Service {
	return &Service{events: events, now: now}
}

// EventPage returns the event as a fan sees it. Drafts are private to their
// organizer, so a draft returns the same not-found error as a missing event:
// a fan can't even tell that it exists.
func (s *Service) EventPage(ctx context.Context, eventID int64) (EventPage, error) {
	data, err := s.events.EventData(ctx, eventID)
	if err != nil {
		return EventPage{}, err
	}
	if data.Event.Status == "draft" {
		return EventPage{}, errEventNotFound
	}

	// Read the clock once, so the price range and the status describe the
	// same moment.
	now := s.now()

	page := EventPage{
		Event:      data.Event,
		Performers: data.Performers,
		Matches:    data.Matches,
	}
	page.OnSaleAt, page.PresaleAt = saleDates(data.Windows)
	page.MinPriceCents, page.MaxPriceCents = priceRange(data.Releases, data.Windows, now)
	page.SaleStatus = saleStatus(data.Event.Status, data.Releases, data.Windows, now)
	return page, nil
}

// saleDates returns the start of the earliest public window and of the
// earliest presale window, past or future. Either is nil if there is none.
func saleDates(windows []SaleWindow) (onSaleAt, presaleAt *time.Time) {
	for _, w := range windows {
		start := w.StartsAt // a new variable each time round, so &start is safe to keep
		if w.IsPresale {
			if presaleAt == nil || start.Before(*presaleAt) {
				presaleAt = &start
			}
		} else {
			if onSaleAt == nil || start.Before(*onSaleAt) {
				onSaleAt = &start
			}
		}
	}
	return onSaleAt, presaleAt
}

// windowState says where a set of windows stands at one moment.
type windowState struct {
	publicOpen  bool // a public window is open now
	presaleOpen bool // a presale window is open now
	later       bool // a window opens later
	any         bool // the release has at least one window, at any time
}

// windowsByRelease groups the windows' state per release at time now.
// A window is open from StartsAt (included) to EndsAt (excluded).
func windowsByRelease(windows []SaleWindow, now time.Time) map[int64]windowState {
	states := make(map[int64]windowState)
	for _, w := range windows {
		st := states[w.ReleaseID]
		st.any = true
		switch {
		case now.Before(w.StartsAt):
			st.later = true
		case now.Before(w.EndsAt): // started, not ended: open now
			if w.IsPresale {
				st.presaleOpen = true
			} else {
				st.publicOpen = true
			}
		}
		states[w.ReleaseID] = st
	}
	return states
}

// priceRange returns the lowest and highest price, in cents, of the tickets
// a fan can still buy: available tickets in releases with a window open now
// or later. Both are nil if there are none.
func priceRange(releases []ReleaseStock, windows []SaleWindow, now time.Time) (lowest, highest *int64) {
	states := windowsByRelease(windows, now)
	for _, r := range releases {
		st := states[r.ID]
		buyable := r.AvailableTickets > 0 && (st.publicOpen || st.presaleOpen || st.later)
		if !buyable {
			continue
		}
		price := r.PriceCents
		if lowest == nil || price < *lowest {
			lowest = &price
		}
		if highest == nil || price > *highest {
			highest = &price
		}
	}
	return lowest, highest
}

// saleStatus decides the event's sale status at time now. The statuses are
// checked in order of precedence (see the SaleStatus constants); only
// releases that still have available tickets can make an event on sale.
//
// Releases with no windows at all (seats held back, like a production hold)
// are never for sale, so their tickets don't stop an event being sold out.
func saleStatus(eventStatus string, releases []ReleaseStock, windows []SaleWindow, now time.Time) SaleStatus {
	if eventStatus == "cancelled" {
		return SaleCancelled
	}

	states := windowsByRelease(windows, now)
	var anyLeft, publicOpen, presaleOpen, later bool
	for _, r := range releases {
		st := states[r.ID]
		if !st.any || r.AvailableTickets == 0 {
			continue // never for sale, or nothing left in it
		}
		anyLeft = true
		publicOpen = publicOpen || st.publicOpen
		presaleOpen = presaleOpen || st.presaleOpen
		later = later || st.later
	}

	switch {
	case !anyLeft:
		return SaleSoldOut
	case publicOpen:
		return SaleOnSale
	case presaleOpen:
		return SalePresale
	case later:
		return SaleNotYetOnSale
	default:
		return SaleEnded
	}
}
