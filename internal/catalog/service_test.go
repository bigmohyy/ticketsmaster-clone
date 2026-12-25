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

// stock builds a release with a price in cents and some tickets left, and
// no others (left 0: a release with no tickets at all yet).
func stock(id, priceCents, left int64) ReleaseStock {
	return ReleaseStock{ID: id, PriceCents: priceCents, AvailableTickets: left, TotalTickets: left}
}

// heldStock is a release with nothing available and held tickets in holds.
func heldStock(id, held int64) ReleaseStock {
	return ReleaseStock{ID: id, PriceCents: 1000, HeldTickets: held, TotalTickets: held}
}

// soldStock is a release whose tickets are all sold.
func soldStock(id, sold int64) ReleaseStock {
	return ReleaseStock{ID: id, PriceCents: 1000, TotalTickets: sold}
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
			releases: []ReleaseStock{soldStock(1, 4), soldStock(2, 2)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(-1), days(5))},
			want:     SaleSoldOut,
		},
		{
			// The third review of build step 7 (2026-12-10): no tickets yet
			// counts toward not_yet_on_sale, open now or later.
			name:     "an open window whose release has no tickets at all yet",
			releases: []ReleaseStock{stock(1, 1000, 0)},
			windows:  []SaleWindow{public(1, days(-1), days(5))},
			want:     SaleNotYetOnSale,
		},
		{
			name:     "a sold-out open release, and an open one with no tickets yet",
			releases: []ReleaseStock{soldStock(1, 4), stock(2, 1000, 0)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), presale(2, days(-1), days(5))},
			want:     SaleNotYetOnSale,
		},
		// The third review (2026-12-10): rules 5, 6 and 8 by what is sold.
		{
			name:     "the presale sold everything, the public sale opens later",
			releases: []ReleaseStock{soldStock(1, 4)},
			windows:  []SaleWindow{presale(1, days(-1), days(2)), public(1, days(5), days(10))},
			want:     SaleSoldOut,
		},
		{
			name:     "a later window whose release has every ticket sold",
			releases: []ReleaseStock{soldStock(1, 4)},
			windows:  []SaleWindow{public(1, days(5), days(10))},
			want:     SaleSoldOut,
		},
		{
			name:     "a later window whose release has no tickets yet",
			releases: []ReleaseStock{stock(1, 1000, 0)},
			windows:  []SaleWindow{public(1, days(5), days(10))},
			want:     SaleNotYetOnSale,
		},
		{
			name:     "a release sold out now, another with no tickets yet opening later",
			releases: []ReleaseStock{soldStock(1, 4), stock(2, 1000, 0)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(3), days(10))},
			want:     SaleNotYetOnSale,
		},
		{
			name:     "every window has closed, everything sold",
			releases: []ReleaseStock{soldStock(1, 4)},
			windows:  []SaleWindow{public(1, days(-10), days(-1))},
			want:     SaleEnded,
		},
		{
			name: "held-back tickets (no windows) don't stop a sell-out",
			releases: []ReleaseStock{
				soldStock(1, 4),   // sold out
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
			releases: []ReleaseStock{soldStock(1, 4), heldStock(2, 4)},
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
			releases: []ReleaseStock{soldStock(1, 4), heldStock(2, 2)},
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
			releases: []ReleaseStock{soldStock(1, 2), stock(2, 1000, 3)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(-10), days(-1))},
			want:     SaleSoldOut,
		},
		{
			name:     "available presale beats held public",
			releases: []ReleaseStock{heldStock(1, 5), stock(2, 1000, 3)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), presale(2, days(-1), days(5))},
			want:     SalePresale,
		},
		// An event published with no sale windows at all (decided 2026-12-09,
		// second review): its sale isn't scheduled yet, not over.
		{
			name:     "no windows at all",
			releases: []ReleaseStock{stock(1, 1000, 3)},
			want:     SaleNotYetOnSale,
		},
		{
			name: "no windows and no releases",
			want: SaleNotYetOnSale,
		},
		{
			name:     "a held-back release and a closed one: the sale is over",
			releases: []ReleaseStock{stock(1, 1000, 3), stock(2, 1000, 3)},
			windows:  []SaleWindow{public(2, days(-10), days(-1))},
			want:     SaleEnded,
		},
		{
			name:        "postponed beats everything but cancelled (6.8)",
			eventStatus: "postponed",
			releases:    []ReleaseStock{stock(1, 1000, 5)},
			windows:     []SaleWindow{public(1, days(-1), days(5))},
			want:        SalePostponed,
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

// The price range follows the sale status (decided 2026-12-09, second
// review): it covers the tickets the status is about, and nothing else.
// Each case also checks that saleStatus gives the status it is priced for.
func TestPriceRangeFollowsTheStatus(t *testing.T) {
	held := func(id, price, n int64) ReleaseStock {
		return ReleaseStock{ID: id, PriceCents: price, HeldTickets: n, TotalTickets: n}
	}
	tests := []struct {
		name     string
		releases []ReleaseStock
		windows  []SaleWindow
		status   SaleStatus
		min, max any // an int64, or "nil"
	}{
		{
			name: "on_sale: available tickets in public windows open now only",
			releases: []ReleaseStock{
				stock(1, 19900, 4), // public open: counts
				stock(2, 24900, 2), // public open: counts
				stock(3, 45000, 5), // presale open: doesn't
				stock(4, 9900, 8),  // opens later: doesn't
				held(5, 1000, 3),   // public open, only held: doesn't
				stock(6, 5000, 3),  // closed: doesn't
				stock(7, 500, 2),   // no window: doesn't
			},
			windows: []SaleWindow{
				public(1, days(-1), days(5)), public(2, days(-1), days(5)), presale(3, days(-1), days(5)),
				public(4, days(3), days(9)), public(5, days(-1), days(5)), public(6, days(-9), days(-1)),
			},
			status: SaleOnSale, min: int64(19900), max: int64(24900),
		},
		{
			name: "presale: available tickets in releases with presale windows open",
			releases: []ReleaseStock{
				stock(1, 45000, 5), // presale open: counts
				stock(2, 30000, 1), // presale open: counts
				stock(3, 9900, 8),  // opens later: doesn't
				held(4, 1000, 2),   // presale open, only held: doesn't
				held(5, 800, 2),    // public and presale open, only held: doesn't
			},
			windows: []SaleWindow{
				presale(1, days(-1), days(5)), presale(2, days(-1), days(5)), public(3, days(3), days(9)),
				presale(4, days(-1), days(5)), presale(5, days(-1), days(5)), public(5, days(-1), days(5)),
			},
			status: SalePresale, min: int64(30000), max: int64(45000),
		},
		{
			// The reviewer's case: VIP held in its presale, Standard held in
			// its public sale. A fan waiting without a code can get only the
			// Standard ones.
			name:     "all_held: held tickets in public windows first",
			releases: []ReleaseStock{held(1, 45000, 2), held(2, 19900, 1), stock(3, 9900, 8)},
			windows:  []SaleWindow{presale(1, days(-1), days(5)), public(2, days(-1), days(5)), public(3, days(3), days(9))},
			status:   SaleAllHeld, min: int64(19900), max: int64(19900),
		},
		{
			// Held tickets in a release opening later are left out of the
			// fallback too (the third review, 2026-12-10).
			name:     "all_held: presale fallback, a later release's held tickets left out",
			releases: []ReleaseStock{held(1, 45000, 2), held(2, 12950, 3), held(3, 9900, 1)},
			windows:  []SaleWindow{presale(1, days(-1), days(5)), public(2, days(3), days(9)), presale(3, days(2), days(4))},
			status:   SaleAllHeld, min: int64(45000), max: int64(45000),
		},
		{
			name:     "all_held: held tickets in presale windows when no public window holds any",
			releases: []ReleaseStock{held(1, 45000, 2), held(2, 30000, 1), stock(3, 1000, 0), held(4, 500, 3)},
			windows: []SaleWindow{
				presale(1, days(-1), days(5)), presale(2, days(-1), days(5)), public(3, days(-1), days(5)), public(4, days(-9), days(-1)),
			},
			status: SaleAllHeld, min: int64(30000), max: int64(45000),
		},
		{
			// The reviewer's case: only held tickets, in a release opening
			// later. The price is still shown.
			name:     "not_yet_on_sale with only held tickets",
			releases: []ReleaseStock{held(1, 12950, 3)},
			windows:  []SaleWindow{public(1, days(2), days(5))},
			status:   SaleNotYetOnSale, min: int64(12950), max: int64(12950),
		},
		{
			name: "not_yet_on_sale: available and held tickets in windows opening later",
			releases: []ReleaseStock{
				stock(1, 12950, 3), // public later: counts
				held(2, 45000, 1),  // public later, held: counts
				stock(3, 1000, 0),  // open, empty: doesn't
				stock(4, 500, 3),   // closed: doesn't
				stock(5, 99900, 0), // later, no tickets yet: doesn't
			},
			windows: []SaleWindow{
				public(1, days(2), days(5)), public(2, days(1), days(2)), public(3, days(-1), days(5)),
				public(4, days(-9), days(-1)), public(5, days(2), days(5)),
			},
			status: SaleNotYetOnSale, min: int64(12950), max: int64(45000),
		},
		{
			// The releases the dates come from, public and presale (the third
			// review of build step 7, 2026-12-10, replacing public first).
			name: "not_yet_on_sale: tickets in public and presale windows opening later",
			releases: []ReleaseStock{
				stock(1, 45000, 3), // presale later: counts
				stock(2, 19900, 2), // public later: counts
				held(3, 24900, 1),  // presale and public later: counts
			},
			windows: []SaleWindow{
				presale(1, days(1), days(3)), public(2, days(5), days(9)), presale(3, days(1), days(3)), public(3, days(5), days(9)),
			},
			status: SaleNotYetOnSale, min: int64(19900), max: int64(45000),
		},
		{
			name:     "not_yet_on_sale: presale windows opening later, a release with no tickets yet left out",
			releases: []ReleaseStock{stock(1, 45000, 3), stock(2, 30000, 1), stock(3, 1000, 0)},
			windows:  []SaleWindow{presale(1, days(1), days(3)), presale(2, days(1), days(3)), public(3, days(5), days(9))},
			status:   SaleNotYetOnSale, min: int64(30000), max: int64(45000),
		},
		{
			name:     "not_yet_on_sale: a later release with no tickets yet has no price",
			releases: []ReleaseStock{stock(1, 1000, 0)},
			windows:  []SaleWindow{public(1, days(5), days(9))},
			status:   SaleNotYetOnSale, min: "nil", max: "nil",
		},
		{
			name:     "not_yet_on_sale with no windows at all",
			releases: []ReleaseStock{stock(1, 1000, 3)},
			status:   SaleNotYetOnSale, min: "nil", max: "nil",
		},
		{
			name:     "sold_out: none, not even a closed release's leftovers",
			releases: []ReleaseStock{soldStock(1, 2), stock(2, 500, 3)},
			windows:  []SaleWindow{public(1, days(-1), days(5)), public(2, days(-9), days(-1))},
			status:   SaleSoldOut, min: "nil", max: "nil",
		},
		{
			name:     "sales_ended: none",
			releases: []ReleaseStock{stock(1, 1000, 3), held(2, 500, 1)},
			windows:  []SaleWindow{public(1, days(-9), days(-1)), public(2, days(-9), days(-1))},
			status:   SaleEnded, min: "nil", max: "nil",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := saleStatus("published", tt.releases, tt.windows, now); got != tt.status {
				t.Fatalf("saleStatus = %q, want %q", got, tt.status)
			}
			lowest, highest := priceRange(tt.status, tt.releases, tt.windows, now)
			if deref(lowest) != tt.min || deref(highest) != tt.max {
				t.Errorf("range = %v to %v, want %v to %v", deref(lowest), deref(highest), tt.min, tt.max)
			}
		})
	}

	// A cancelled event has no price range, whatever is on sale.
	releases, windows := []ReleaseStock{stock(1, 1000, 3)}, []SaleWindow{public(1, days(-1), days(5))}
	for _, status := range []SaleStatus{SaleCancelled, SalePostponed} {
		if lowest, highest := priceRange(status, releases, windows, now); lowest != nil || highest != nil {
			t.Errorf("%s: range = %v to %v, want nil to nil", status, deref(lowest), deref(highest))
		}
		if onSale, presale := saleDates(status, releases, windows, now); onSale != nil || presale != nil {
			t.Errorf("%s: dates = %v, %v, want nil", status, onSale, presale)
		}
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

// An all_held event's price range is its held tickets' in releases with a
// public window open now (decided 2026-12-09, second review): not the held
// VIP tickets of a presale (a fan without the code can't get them), nor the
// available tickets of a release opening later, nor the held ones of a
// closed or later release. An on_sale event's range is its available
// tickets in public windows open now.
func TestEventPageAllHeldPriceRange(t *testing.T) {
	releases := []ReleaseStock{
		{ID: 1, PriceCents: 45000, HeldTickets: 2}, // VIP presale open now: doesn't (a public window holds some)
		{ID: 2, PriceCents: 19900, HeldTickets: 1}, // Standard, public open now: counts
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
	if page.SaleStatus != SaleAllHeld || deref(page.MinPriceCents) != int64(19900) || deref(page.MaxPriceCents) != int64(19900) {
		t.Errorf("all_held: %q, %v to %v; want all_held, 19900 to 19900", page.SaleStatus, deref(page.MinPriceCents), deref(page.MaxPriceCents))
	}

	// With a ticket available in a public window now: on_sale, priced by
	// that ticket alone (held ones and later releases left out).
	releases[6] = stock(7, 1000, 1)
	page, err = newTestService(fakeEvents{data: EventData{Event: Event{ID: 1, Status: "published"}, Releases: releases, Windows: windows}}).
		EventPage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if page.SaleStatus != SaleOnSale || deref(page.MinPriceCents) != int64(1000) || deref(page.MaxPriceCents) != int64(1000) {
		t.Errorf("on_sale: %q, %v to %v; want on_sale, 1000 to 1000", page.SaleStatus, deref(page.MinPriceCents), deref(page.MaxPriceCents))
	}
}

// A published event with no sale windows at all is not_yet_on_sale, with
// null sale dates and prices (decided 2026-12-09, second review): its sale
// isn't scheduled yet, not over.
func TestEventPageWithNoSaleWindows(t *testing.T) {
	page, err := newTestService(fakeEvents{data: EventData{
		Event:    Event{ID: 1, Status: "published"},
		Releases: []ReleaseStock{stock(1, 19900, 4)},
	}}).EventPage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if page.SaleStatus != SaleNotYetOnSale || page.OnSaleAt != nil || page.PresaleAt != nil ||
		page.MinPriceCents != nil || page.MaxPriceCents != nil {
		t.Errorf("no windows: %q, on sale %v, presale %v, prices %v to %v; want not_yet_on_sale and every date and price null",
			page.SaleStatus, page.OnSaleAt, page.PresaleAt, deref(page.MinPriceCents), deref(page.MaxPriceCents))
	}
}

// deref shows a *int64 in failure messages ("nil" or its value).
func deref(p *int64) any {
	if p == nil {
		return "nil"
	}
	return *p
}

// The event page's dates follow the status (decided 2026-12-10, the third
// review of build step 7): on_sale, the public window open now and no
// presale date; presale, the presale open now and the next public start of
// releases with tickets; all_held, as on_sale or presale for the held
// tickets (Claude's call); not_yet_on_sale, the next presale and public
// starts of releases with tickets (their price range too), or, only if
// none, of releases with no tickets yet (no price); sold_out, sales_ended
// and cancelled, none.
func TestEventPageDatesFollowTheStatus(t *testing.T) {
	held := func(id, price, n int64) ReleaseStock {
		return ReleaseStock{ID: id, PriceCents: price, HeldTickets: n, TotalTickets: n}
	}
	soon := now.Add(time.Hour)
	type want struct {
		status              SaleStatus
		onSaleAt, presaleAt *time.Time
		min, max            any // int64, or "nil"
	}
	tests := []struct {
		name      string
		cancelled bool
		releases  []ReleaseStock
		windows   []SaleWindow
		want      want
	}{
		{
			// The seed's concert: the presale opened before the public sale.
			name:     "on_sale: the public window open now, no presale date",
			releases: []ReleaseStock{stock(1, 45000, 2), stock(2, 19900, 4), stock(3, 9900, 4)},
			windows: []SaleWindow{
				presale(1, days(-2), days(5)), public(1, days(5), days(9)), public(2, days(-1), days(9)), public(3, days(7), days(9)),
			},
			want: want{SaleOnSale, ptr(days(-1)), nil, int64(19900), int64(19900)},
		},
		{
			name:     "on_sale: not a public window of a sold-out release that opened earlier",
			releases: []ReleaseStock{soldStock(1, 4), stock(2, 19900, 4)},
			windows:  []SaleWindow{public(1, days(-10), days(9)), public(2, days(-1), days(9))},
			want:     want{SaleOnSale, ptr(days(-1)), nil, int64(19900), int64(19900)},
		},
		{
			// The lead's case: presale_at was the earliest presale ever, one
			// that had closed, not the one open now.
			name:     "presale: the presale open now, not an earlier one; the next public start",
			releases: []ReleaseStock{stock(1, 45000, 2), stock(2, 19900, 4)},
			windows:  []SaleWindow{presale(1, days(-10), days(-5)), presale(1, days(-1), days(2)), public(2, days(3), days(9))},
			want:     want{SalePresale, ptr(days(3)), ptr(days(-1)), int64(45000), int64(45000)},
		},
		{
			name:     "presale: no next public start from a sold-out release",
			releases: []ReleaseStock{stock(1, 45000, 2), soldStock(2, 4)},
			windows:  []SaleWindow{presale(1, days(-1), days(2)), public(2, days(3), days(9))},
			want:     want{SalePresale, nil, ptr(days(-1)), int64(45000), int64(45000)},
		},
		{
			// The fourth review's case (2026-12-11): R2's public window is
			// open with every ticket held; R3's opens later. on_sale_at is
			// R2's, before R3's.
			name:     "presale: a public window open now with held tickets before a later one",
			releases: []ReleaseStock{stock(1, 45000, 2), held(2, 19900, 3), stock(3, 9900, 4)},
			windows:  []SaleWindow{presale(1, days(-1), days(2)), public(2, days(-2), days(9)), public(3, days(5), days(9))},
			want:     want{SalePresale, ptr(days(-2)), ptr(days(-1)), int64(45000), int64(45000)},
		},
		{
			name:     "all_held in a presale, a public window open with held tickets: like on_sale",
			releases: []ReleaseStock{held(1, 45000, 2), held(2, 19900, 3)},
			windows:  []SaleWindow{presale(1, days(-1), days(2)), public(2, days(-2), days(9))},
			want:     want{SaleAllHeld, ptr(days(-2)), nil, int64(19900), int64(19900)},
		},
		{
			name:     "all_held in a public window: like on_sale",
			releases: []ReleaseStock{held(1, 19900, 2)},
			windows:  []SaleWindow{presale(1, days(-3), days(-2)), public(1, days(-1), days(9))},
			want:     want{SaleAllHeld, ptr(days(-1)), nil, int64(19900), int64(19900)},
		},
		{
			name:     "all_held in a presale: like presale",
			releases: []ReleaseStock{held(1, 45000, 2), stock(2, 19900, 4)},
			windows:  []SaleWindow{presale(1, days(-1), days(2)), public(2, days(3), days(9))},
			want:     want{SaleAllHeld, ptr(days(3)), ptr(days(-1)), int64(45000), int64(45000)},
		},
		{
			// The reviewer's case: R1 has no tickets yet and opens in 2
			// days, R2 has tickets at $199 and opens in 5: dates and price
			// both from R2.
			name:     "not_yet_on_sale: R1 with no tickets yet, R2 with tickets",
			releases: []ReleaseStock{stock(1, 9900, 0), stock(2, 19900, 4)},
			windows:  []SaleWindow{public(1, days(2), days(9)), public(2, days(5), days(9))},
			want:     want{SaleNotYetOnSale, ptr(days(5)), nil, int64(19900), int64(19900)},
		},
		{
			name:     "not_yet_on_sale: the next presale and public starts of releases with tickets",
			releases: []ReleaseStock{stock(1, 45000, 2), held(2, 19900, 1), soldStock(3, 4)},
			windows: []SaleWindow{
				public(1, days(-10), days(-5)), presale(1, days(1), days(2)), public(2, days(3), days(9)), presale(3, soon, days(9)), public(3, days(2), days(9)),
			},
			want: want{SaleNotYetOnSale, ptr(days(3)), ptr(days(1)), int64(19900), int64(45000)},
		},
		{
			// The fourth review's case (2026-12-11): R1 has tickets and only a
			// presale to come; R2 has no tickets yet and a public window in 4
			// days. Each date falls back on its own: presale_at from R1,
			// on_sale_at from R2, the price from R1 only.
			name:     "not_yet_on_sale: each date falls back to releases with no tickets yet on its own",
			releases: []ReleaseStock{stock(1, 45000, 2), stock(2, 9900, 0)},
			windows:  []SaleWindow{presale(1, days(1), days(2)), public(2, days(4), days(9))},
			want:     want{SaleNotYetOnSale, ptr(days(4)), ptr(days(1)), int64(45000), int64(45000)},
		},
		{
			name:     "not_yet_on_sale: only releases with no tickets yet, their dates, no price",
			releases: []ReleaseStock{stock(1, 9900, 0), stock(2, 45000, 0), soldStock(3, 4)},
			windows:  []SaleWindow{public(1, days(4), days(9)), presale(2, days(2), days(3)), public(3, days(1), days(9))},
			want:     want{SaleNotYetOnSale, ptr(days(4)), ptr(days(2)), "nil", "nil"},
		},
		{
			name:     "not_yet_on_sale: no tickets yet in a window open now, no date",
			releases: []ReleaseStock{stock(1, 9900, 0)},
			windows:  []SaleWindow{public(1, days(-1), days(9))},
			want:     want{SaleNotYetOnSale, nil, nil, "nil", "nil"},
		},
		{
			// It showed the later public window; nothing is left to buy there.
			name:     "sold_out with a public window still to come: no dates",
			releases: []ReleaseStock{soldStock(1, 4)},
			windows:  []SaleWindow{presale(1, days(-1), days(2)), public(1, days(5), days(10))},
			want:     want{SaleSoldOut, nil, nil, "nil", "nil"},
		},
		{
			name:     "sales_ended: no dates",
			releases: []ReleaseStock{stock(1, 19900, 4)},
			windows:  []SaleWindow{presale(1, days(-10), days(-8)), public(1, days(-7), days(-1))},
			want:     want{SaleEnded, nil, nil, "nil", "nil"},
		},
		{
			name:      "cancelled: no dates",
			cancelled: true,
			releases:  []ReleaseStock{stock(1, 19900, 4)},
			windows:   []SaleWindow{public(1, days(-1), days(9)), presale(1, days(2), days(3))},
			want:      want{SaleCancelled, nil, nil, "nil", "nil"},
		},
		{
			name:     "no windows at all: no dates",
			releases: []ReleaseStock{stock(1, 19900, 4)},
			want:     want{SaleNotYetOnSale, nil, nil, "nil", "nil"},
		},
	}
	when := func(p *time.Time) string {
		if p == nil {
			return "nil"
		}
		return p.String()
	}
	same := func(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := "published"
			if tt.cancelled {
				status = "cancelled"
			}
			p, err := newTestService(fakeEvents{data: EventData{
				Event: Event{ID: 1, Status: status}, Releases: tt.releases, Windows: tt.windows,
			}}).EventPage(context.Background(), 1)
			if err != nil {
				t.Fatal(err)
			}
			if p.SaleStatus != tt.want.status || !same(p.OnSaleAt, tt.want.onSaleAt) || !same(p.PresaleAt, tt.want.presaleAt) ||
				deref(p.MinPriceCents) != tt.want.min || deref(p.MaxPriceCents) != tt.want.max {
				t.Errorf("%q, on_sale_at %s, presale_at %s, prices %v to %v; want %q, %s, %s, %v to %v",
					p.SaleStatus, when(p.OnSaleAt), when(p.PresaleAt), deref(p.MinPriceCents), deref(p.MaxPriceCents),
					tt.want.status, when(tt.want.onSaleAt), when(tt.want.presaleAt), tt.want.min, tt.want.max)
			}
		})
	}
}

// ptr returns a pointer to v.
func ptr[T any](v T) *T { return &v }
