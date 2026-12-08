package catalog

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// now is the fixed "current time" of these tests.
var now = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

// days returns now shifted by n days (negative = in the past).
func days(n int) time.Time { return now.AddDate(0, 0, n) }

// public and presale build windows for release id, open from start to end.
func public(id int64, start, end time.Time) SaleWindow {
	return SaleWindow{ReleaseID: id, StartsAt: start, EndsAt: end}
}

func presale(id int64, start, end time.Time) SaleWindow {
	return SaleWindow{ReleaseID: id, StartsAt: start, EndsAt: end, IsPresale: true}
}

// stock builds a release with a price in cents and some tickets left.
func stock(id, priceCents, left int64) ReleaseStock {
	return ReleaseStock{ID: id, PriceCents: priceCents, AvailableTickets: left}
}

// heldStock is a release with nothing available and held tickets in holds.
func heldStock(id, held int64) ReleaseStock {
	return ReleaseStock{ID: id, PriceCents: 1000, HeldTickets: held}
}

func TestSaleStatus(t *testing.T) {
	tests := []struct {
		name        string
		eventStatus string
		releases    []ReleaseStock
		windows     []SaleWindow
		want        SaleStatus
	}{
		{
			name:        "cancelled beats everything",
			eventStatus: "cancelled",
			releases:    []ReleaseStock{stock(1, 1000, 5)},
			windows:     []SaleWindow{public(1, days(-1), days(5))},
			want:        SaleCancelled,
		},
		{
			name:     "public window open with tickets left",
			releases: []ReleaseStock{stock(1, 1000, 5)},
			windows:  []SaleWindow{public(1, days(-1), days(5))},
			want:     SaleOnSale,
		},
		{
			name:     "only a presale window is open",
			releases: []ReleaseStock{stock(1, 1000, 5)},
			windows:  []SaleWindow{presale(1, days(-1), days(2)), public(1, days(2), days(5))},
			want:     SalePresale,
		},
		{
			name:     "public open on one release beats presale on another",
			releases: []ReleaseStock{stock(1, 1000, 5), stock(2, 5000, 5)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), presale(2, days(-1), days(5))},
			want:     SaleOnSale,
		},
		{
			name:     "windows open later",
			releases: []ReleaseStock{stock(1, 1000, 5)},
			windows:  []SaleWindow{public(1, days(3), days(10))},
			want:     SaleNotYetOnSale,
		},
		{
			name:     "open window but its release is empty, another opens later",
			releases: []ReleaseStock{stock(1, 1000, 0), stock(2, 2000, 5)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(3), days(10))},
			want:     SaleNotYetOnSale,
		},
		{
			name:     "every window has closed, tickets left",
			releases: []ReleaseStock{stock(1, 1000, 5)},
			windows:  []SaleWindow{public(1, days(-10), days(-1))},
			want:     SaleEnded,
		},
		{
			name:     "nothing left in any release that was for sale",
			releases: []ReleaseStock{stock(1, 1000, 0), stock(2, 2000, 0)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(-1), days(5))},
			want:     SaleSoldOut,
		},
		{
			name: "held-back tickets (no windows) don't stop a sell-out",
			releases: []ReleaseStock{
				stock(1, 1000, 0), // sold out
				stock(2, 1000, 2), // production hold: never on sale
			},
			windows: []SaleWindow{public(1, days(-1), days(5))},
			want:    SaleSoldOut,
		},
		// all_held (decided 2026-12-09, Step 4 design 4.6): nothing
		// available, but held tickets that a hold ending unpaid would free
		// while they can still be bought.
		{
			name:     "nothing available, held tickets in an open public window",
			releases: []ReleaseStock{stock(1, 1000, 0), heldStock(2, 3)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(-1), days(5))},
			want:     SaleAllHeld,
		},
		{
			name:     "nothing available, held tickets in an open presale window",
			releases: []ReleaseStock{heldStock(1, 1)},
			windows:  []SaleWindow{presale(1, days(-1), days(5))},
			want:     SaleAllHeld,
		},
		{
			name:     "nothing available, held tickets only in a release opening later",
			releases: []ReleaseStock{heldStock(1, 1)},
			windows:  []SaleWindow{public(1, days(2), days(5))},
			want:     SaleNotYetOnSale,
		},
		{
			name:     "held tickets in a release whose windows have closed: freed, they can't be bought",
			releases: []ReleaseStock{stock(1, 1000, 0), heldStock(2, 4)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(-10), days(-1))},
			want:     SaleSoldOut,
		},
		{
			name:     "held tickets in a window closing exactly now: every window closed",
			releases: []ReleaseStock{heldStock(1, 1)},
			windows:  []SaleWindow{public(1, days(-5), now)},
			want:     SaleEnded,
		},
		{
			name:     "held tickets in a window opening exactly now",
			releases: []ReleaseStock{heldStock(1, 1)},
			windows:  []SaleWindow{public(1, now, days(5))},
			want:     SaleAllHeld,
		},
		{
			name:     "held tickets in a release with no windows (held back)",
			releases: []ReleaseStock{stock(1, 1000, 0), heldStock(2, 2)},
			windows:  []SaleWindow{public(1, days(-1), days(5))},
			want:     SaleSoldOut,
		},
		// The reviewer's two cases (2026-12-09): what is held now beats
		// what opens later, and leftovers in a closed release never decide.
		{
			name:     "a release opening in 3 days, an open release all held",
			releases: []ReleaseStock{heldStock(1, 5), stock(2, 1000, 3)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(3), days(10))},
			want:     SaleAllHeld,
		},
		{
			name:     "a closed release with leftovers, an open release all held",
			releases: []ReleaseStock{heldStock(1, 5), stock(2, 1000, 3)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(-10), days(-1))},
			want:     SaleAllHeld,
		},
		{
			name:     "a closed release with leftovers, an open release empty",
			releases: []ReleaseStock{stock(1, 1000, 0), stock(2, 1000, 3)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(-10), days(-1))},
			want:     SaleSoldOut,
		},
		{
			name:     "available presale beats held public",
			releases: []ReleaseStock{heldStock(1, 5), stock(2, 1000, 3)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), presale(2, days(-1), days(5))},
			want:     SalePresale,
		},
		{
			name:     "no windows at all",
			releases: []ReleaseStock{stock(1, 1000, 3)},
			want:     SaleEnded,
		},
		{
			name:        "cancelled beats all_held",
			eventStatus: "cancelled",
			releases:    []ReleaseStock{heldStock(1, 1)},
			windows:     []SaleWindow{public(1, days(-1), days(5))},
			want:        SaleCancelled,
		},
		{
			name:     "a window is open at its start and closed at its end",
			releases: []ReleaseStock{stock(1, 1000, 5), stock(2, 1000, 5)},
			windows:  []SaleWindow{public(1, now, days(5)), public(2, days(-5), now)},
			want:     SaleOnSale, // release 1 opens exactly now
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := tt.eventStatus
			if status == "" {
				status = "published"
			}
			if got := saleStatus(status, tt.releases, tt.windows, now); got != tt.want {
				t.Errorf("saleStatus = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPriceRangeCountsOnlyBuyableTickets(t *testing.T) {
	releases := []ReleaseStock{
		stock(1, 45000, 5), // presale open now: counts
		stock(2, 19900, 4), // public open now: counts
		stock(3, 12950, 8), // opens later: counts
		stock(4, 9900, 2),  // no windows (held back): doesn't count
		stock(5, 99900, 0), // open but sold out: doesn't count
		stock(6, 5000, 3),  // windows closed: doesn't count
	}
	windows := []SaleWindow{
		presale(1, days(-2), days(5)),
		public(2, days(-1), days(90)),
		public(3, days(7), days(90)),
		public(5, days(-1), days(90)),
		public(6, days(-10), days(-1)),
	}

	lowest, highest := priceRange(releases, windows, now)

	if lowest == nil || *lowest != 12950 {
		t.Errorf("lowest = %v, want 12950", deref(lowest))
	}
	if highest == nil || *highest != 45000 {
		t.Errorf("highest = %v, want 45000", deref(highest))
	}
}

func TestPriceRangeNilWhenNothingBuyable(t *testing.T) {
	lowest, highest := priceRange(
		[]ReleaseStock{stock(1, 1000, 0)},
		[]SaleWindow{public(1, days(-1), days(5))},
		now,
	)
	if lowest != nil || highest != nil {
		t.Errorf("range = %v..%v, want nil..nil", deref(lowest), deref(highest))
	}
}

func TestSaleDates(t *testing.T) {
	onSale, pre := saleDates([]SaleWindow{
		public(1, days(5), days(90)),
		presale(1, days(-2), days(5)),
		public(2, days(-1), days(90)), // earliest public, already started
		presale(3, days(1), days(4)),
	})
	if onSale == nil || !onSale.Equal(days(-1)) {
		t.Errorf("on_sale_at = %v, want %v", onSale, days(-1))
	}
	if pre == nil || !pre.Equal(days(-2)) {
		t.Errorf("presale_at = %v, want %v", pre, days(-2))
	}

	onSale, pre = saleDates([]SaleWindow{public(1, days(1), days(2))})
	if pre != nil {
		t.Errorf("presale_at = %v, want nil when there is no presale", pre)
	}
	if onSale == nil {
		t.Error("on_sale_at = nil, want the public window's start")
	}
}

// fakeEvents is an EventReader returning fixed data or an error.
type fakeEvents struct {
	data EventData
	err  error
}

func (f fakeEvents) EventData(context.Context, int64) (EventData, error) {
	return f.data, f.err
}

func newTestService(f fakeEvents) *Service {
	return NewService(Sources{Events: f}, func() time.Time { return now })
}

func TestEventPageHidesDrafts(t *testing.T) {
	svc := newTestService(fakeEvents{data: EventData{Event: Event{ID: 2, Status: "draft"}}})

	_, err := svc.EventPage(context.Background(), 2)

	if !apperr.IsKind(err, apperr.KindNotFound) {
		t.Fatalf("err = %v, want NotFound", err)
	}
	// Exactly the same error as a missing event, so drafts can't be detected.
	if !errors.Is(err, errEventNotFound) {
		t.Errorf("err = %v, want errEventNotFound", err)
	}
}

func TestEventPagePassesErrorsThrough(t *testing.T) {
	dbErr := errors.New("connection refused")
	svc := newTestService(fakeEvents{err: dbErr})

	if _, err := svc.EventPage(context.Background(), 1); !errors.Is(err, dbErr) {
		t.Errorf("err = %v, want the repository's error", err)
	}
}

func TestEventPageComputesSaleFields(t *testing.T) {
	svc := newTestService(fakeEvents{data: EventData{
		Event:    Event{ID: 1, Status: "published"},
		Releases: []ReleaseStock{stock(1, 19900, 4)},
		Windows:  []SaleWindow{public(1, days(-1), days(30))},
	}})

	page, err := svc.EventPage(context.Background(), 1)
	if err != nil {
		t.Fatalf("EventPage: %v", err)
	}
	if page.SaleStatus != SaleOnSale {
		t.Errorf("SaleStatus = %q, want on_sale", page.SaleStatus)
	}
	if page.MinPriceCents == nil || *page.MinPriceCents != 19900 {
		t.Errorf("MinPriceCents = %v, want 19900", deref(page.MinPriceCents))
	}
	if page.OnSaleAt == nil || !page.OnSaleAt.Equal(days(-1)) {
		t.Errorf("OnSaleAt = %v, want %v", page.OnSaleAt, days(-1))
	}
}

// An all_held event's price range is its held tickets' in releases with
// a window open now (decided 2026-12-09, after review): not the available
// tickets of a release opening later, nor the held ones of a closed or
// later release. An event that isn't all_held keeps the usual range.
func TestEventPageAllHeldPriceRange(t *testing.T) {
	releases := []ReleaseStock{
		{ID: 1, PriceCents: 45000, HeldTickets: 2}, // presale open now: counts
		{ID: 2, PriceCents: 19900, HeldTickets: 1}, // public open now: counts
		{ID: 3, PriceCents: 9900, HeldTickets: 4},  // window closed: doesn't
		{ID: 4, PriceCents: 99900, HeldTickets: 1}, // opens later: doesn't
		{ID: 5, PriceCents: 5000, HeldTickets: 3},  // no window: doesn't
		stock(6, 12950, 8),                         // available, opens later: doesn't
		{ID: 7, PriceCents: 1000},                  // open now, nothing in it: doesn't
	}
	windows := []SaleWindow{
		presale(1, days(-1), days(5)), public(2, days(-1), days(5)), public(3, days(-10), days(-1)),
		public(4, days(3), days(10)), public(6, days(3), days(10)), public(7, days(-1), days(5)),
	}
	page, err := newTestService(fakeEvents{data: EventData{Event: Event{ID: 1, Status: "published"}, Releases: releases, Windows: windows}}).
		EventPage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if page.SaleStatus != SaleAllHeld || deref(page.MinPriceCents) != int64(19900) || deref(page.MaxPriceCents) != int64(45000) {
		t.Errorf("all_held: %q, %v to %v; want all_held, 19900 to 45000", page.SaleStatus, deref(page.MinPriceCents), deref(page.MaxPriceCents))
	}

	// With a ticket available now, on_sale and the usual range (available
	// tickets now or later), held ones left out.
	releases[6] = stock(7, 1000, 1)
	page, _ = newTestService(fakeEvents{data: EventData{Event: Event{ID: 1, Status: "published"}, Releases: releases, Windows: windows}}).
		EventPage(context.Background(), 1)
	if page.SaleStatus != SaleOnSale || deref(page.MinPriceCents) != int64(1000) || deref(page.MaxPriceCents) != int64(12950) {
		t.Errorf("on_sale: %q, %v to %v; want on_sale, 1000 to 12950", page.SaleStatus, deref(page.MinPriceCents), deref(page.MaxPriceCents))
	}
}

// deref shows a *int64 in failure messages ("nil" or its value).
func deref(p *int64) any {
	if p == nil {
		return "nil"
	}
	return *p
}
