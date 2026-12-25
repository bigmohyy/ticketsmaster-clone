package catalog

import (
	"context"
	"fmt"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// errSectionNotFound is returned for a section that doesn't exist, and for
// one that isn't in the event's layout.
var errSectionNotFound = apperr.NotFound("section_not_found", "This section doesn't exist for this event")

// The service's readers. *Repository implements all of them; *CachedStore
// implements the seat map ones in front of it. Tests pass fakes, so the
// business rules can be tested without a database.

// EventReader loads everything the event page needs.
type EventReader interface {
	EventData(ctx context.Context, eventID int64) (EventData, error)
}

// LayoutReader loads layouts: with their seats when fans may see them
// (Layout.Public), possibly without when they may not.
type LayoutReader interface {
	Layout(ctx context.Context, layoutID int64) (Layout, error)
}

// LayoutSectionReader loads one section of a layout. A section that isn't
// in the layout returns errSectionNotFound.
type LayoutSectionReader interface {
	LayoutSection(ctx context.Context, layoutID, sectionID int64) (LayoutSection, error)
}

// EventSalesReader loads an event's sale setup (releases and windows).
type EventSalesReader interface {
	EventSales(ctx context.Context, eventID int64) (EventSales, error)
}

// SectionTicketsReader loads an event's tickets in one section.
type SectionTicketsReader interface {
	SectionTickets(ctx context.Context, eventID, sectionID int64) ([]SectionTicket, error)
}

// AvailabilityReader counts and lists the tickets buyable now, with
// filters. These need counting and paging over many tickets, so they run in
// SQL and are not cached (decision 13).
type AvailabilityReader interface {
	SectionAvailability(ctx context.Context, q AvailabilityQuery) ([]SectionAvailability, error)
	BuyableTickets(ctx context.Context, q TicketPageQuery) ([]BuyableTicket, error)
}

// Sources is where the service reads from. main fills the seat map readers
// with the cache (or the repository when there is no Redis); the service
// can't tell which one it was given.
type Sources struct {
	Events       EventReader
	Layouts      LayoutReader
	Sections     LayoutSectionReader
	Sales        EventSalesReader
	Tickets      SectionTicketsReader
	Availability AvailabilityReader
}

// Service applies the catalog's business rules. It knows nothing about HTTP
// or SQL: plain values in, results or apperr errors out.
type Service struct {
	src Sources
	now func() time.Time
}

// NewService returns a Service reading from src. now tells the current
// time; main passes time.Now, tests pass a fixed time.
func NewService(src Sources, now func() time.Time) *Service {
	return &Service{src: src, now: now}
}

// Layout returns a layout with all its sections and seats, the same for
// every event using it. Only a layout an event fans can see uses is
// returned; any other answers not found (6.5, decision 5).
func (s *Service) Layout(ctx context.Context, layoutID int64) (Layout, error) {
	layout, err := s.src.Layouts.Layout(ctx, layoutID)
	if err != nil {
		return Layout{}, err
	}
	if !layout.Public {
		// No event fans can see uses it (a draft's, or not used yet): the
		// same answer as a layout that doesn't exist (6.5, decision 5).
		return Layout{}, errLayoutNotFound
	}
	return layout, nil
}

// SectionPage returns every seat of one section of an event, in map order,
// each with its status as a fan sees it (see SeatView). Drafts return the
// same not-found error as a missing event; a section outside the event's
// layout returns errSectionNotFound.
func (s *Service) SectionPage(ctx context.Context, eventID, sectionID int64) (SectionPage, error) {
	sales, err := s.visibleEventSales(ctx, eventID)
	if err != nil {
		return SectionPage{}, err
	}

	// Only this section is loaded, never the whole layout: a stadium layout
	// is megabytes, a section a few kilobytes. Asking within the event's
	// layout also stops a fan asking for event 1 with a section from
	// another venue: that returns errSectionNotFound.
	section, err := s.src.Sections.LayoutSection(ctx, sales.LayoutID, sectionID)
	if err != nil {
		return SectionPage{}, err
	}

	tickets, err := s.src.Tickets.SectionTickets(ctx, eventID, sectionID)
	if err != nil {
		return SectionPage{}, err
	}

	page := SectionPage{EventID: eventID, SectionID: section.ID, Name: section.Name, Seats: []SeatView{}}
	seatViews(&page, section, sales, tickets, s.now())
	return page, nil
}

// SectionsSummary returns every section of the event's layout with how many
// tickets matching the filters are buyable now, for coloring the map.
// Sections with none are included, with 0.
func (s *Service) SectionsSummary(ctx context.Context, eventID int64, f TicketFilters) (SectionsSummary, error) {
	sales, err := s.visibleEventSales(ctx, eventID)
	if err != nil {
		return SectionsSummary{}, err
	}
	if err := checkQuantity(f.Quantity, sales.TicketLimit); err != nil {
		return SectionsSummary{}, err
	}

	sections, err := s.src.Availability.SectionAvailability(ctx, AvailabilityQuery{
		EventID: eventID,
		Now:     s.now(),
		Filters: f,
	})
	if err != nil {
		return SectionsSummary{}, err
	}
	return SectionsSummary{EventID: eventID, Sections: sections}, nil
}

// TicketList returns one page of the tickets buyable now that match the
// filters, in the requested order. NextCursor is set when there may be more.
func (s *Service) TicketList(ctx context.Context, eventID int64, q TicketListQuery) (TicketList, error) {
	// The handler never sends a limit below 1. If a caller ever did, the
	// page logic below would index tickets[-1] and panic, so it is refused
	// as our bug (a 500) instead.
	if q.Limit < 1 {
		return TicketList{}, fmt.Errorf("ticket list of event %d: limit %d, want at least 1", eventID, q.Limit)
	}

	sales, err := s.visibleEventSales(ctx, eventID)
	if err != nil {
		return TicketList{}, err
	}
	if err := checkQuantity(q.Filters.Quantity, sales.TicketLimit); err != nil {
		return TicketList{}, err
	}

	var after *ticketCursor
	if q.Cursor != "" {
		c, err := decodeCursor(q.Cursor)
		// A cursor from another event or another sort would start the page
		// at a meaningless place, so it is refused rather than guessed at.
		if err != nil || c.EventID != eventID || c.Sort != q.Sort {
			return TicketList{}, errInvalidCursor
		}
		after = &c
	}

	// Ask for one ticket more than the page holds: if it comes back, there
	// is a next page. This avoids a separate count query.
	tickets, err := s.src.Availability.BuyableTickets(ctx, TicketPageQuery{
		EventID: eventID,
		Now:     s.now(),
		Filters: q.Filters,
		Sort:    q.Sort,
		After:   after,
		Limit:   q.Limit + 1,
	})
	if err != nil {
		return TicketList{}, err
	}

	list := TicketList{EventID: eventID, Tickets: tickets}
	if len(tickets) > q.Limit {
		list.Tickets = tickets[:q.Limit]
		last := list.Tickets[q.Limit-1]
		list.NextCursor = ticketCursor{
			EventID:    eventID,
			Sort:       q.Sort,
			PriceCents: last.PriceCents,
			RatingKey:  ratingKey(last.Rating),
			TicketID:   last.TicketID,
		}.encode()
	}
	return list, nil
}

// visibleEventSales loads an event's sale setup, hiding drafts behind the
// same not-found error as a missing event.
func (s *Service) visibleEventSales(ctx context.Context, eventID int64) (EventSales, error) {
	sales, err := s.src.Sales.EventSales(ctx, eventID)
	if err != nil {
		return EventSales{}, err
	}
	if sales.Status == "draft" {
		return EventSales{}, errEventNotFound
	}
	return sales, nil
}

// checkQuantity refuses a quantity no fan could ever buy (decision 12).
func checkQuantity(quantity, ticketLimit int) error {
	if quantity <= ticketLimit {
		return nil
	}
	e := apperr.Invalid("quantity_above_limit",
		fmt.Sprintf("You can buy at most %d tickets for this event.", ticketLimit))
	e.Fields = map[string]string{"quantity": fmt.Sprintf("must be at most %d", ticketLimit)}
	return e
}

// seatViews fills page.Seats: one SeatView per seat of the section, in map
// order (row by row), combining the layout, the event's releases and windows
// at time now, and the tickets.
func seatViews(page *SectionPage, section LayoutSection, sales EventSales, tickets []SectionTicket, now time.Time) {
	bySeat := make(map[int64]SectionTicket, len(tickets))
	for _, t := range tickets {
		bySeat[t.SeatID] = t
	}
	releases := make(map[int64]Release, len(sales.Releases))
	for _, r := range sales.Releases {
		releases[r.ID] = r
	}
	states := windowsByRelease(sales.Windows, now)

	for _, row := range section.Rows {
		for _, seat := range row.Seats {
			view := SeatView{SeatID: seat.ID, Row: row.Label, Number: seat.Number, Rating: seat.Rating}

			ticket, hasTicket := bySeat[seat.ID]
			var st windowState
			if hasTicket {
				st = states[ticket.ReleaseID]
			}
			view.Status = seatStatus(sales.Status, hasTicket, ticket.Status, st)

			// Fill in only what the status allows (see SeatView).
			if view.Status != SeatUnavailable {
				release := releases[ticket.ReleaseID]
				price := release.PriceCents
				view.Release = &release
				view.PriceCents = &price
			}
			switch view.Status {
			case SeatAvailable, SeatPresale:
				id := ticket.TicketID
				view.TicketID = &id
			case SeatNotYetOnSale:
				opens := st.nextStart
				view.OnSaleAt = &opens
			}
			page.Seats = append(page.Seats, view)
		}
	}
}

// seatStatus decides what a fan sees for one seat. The first rule that
// applies wins:
//
//  1. the event is cancelled or postponed (6.8: a postponed event sells
//     nothing), the seat has no ticket, or its ticket is held or sold:
//     unavailable;
//  2. a public window of its release is open: available;
//  3. only a presale window is open: presale;
//  4. a window opens later: not_yet_on_sale;
//  5. otherwise (no window at all, i.e. held back, or every window has
//     closed): unavailable.
func seatStatus(eventStatus string, hasTicket bool, ticketStatus string, st windowState) SeatStatus {
	switch {
	case eventStatus == eventCancelled || eventStatus == eventPostponed || !hasTicket || ticketStatus != "available":
		return SeatUnavailable
	case st.publicOpen:
		return SeatAvailable
	case st.presaleOpen:
		return SeatPresale
	case st.later:
		return SeatNotYetOnSale
	default:
		return SeatUnavailable
	}
}

// EventPage returns the event as a fan sees it. Drafts are private to their
// organizer, so a draft returns the same not-found error as a missing event:
// a fan can't even tell that it exists.
func (s *Service) EventPage(ctx context.Context, eventID int64) (EventPage, error) {
	data, err := s.src.Events.EventData(ctx, eventID)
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
		HoldTerms:  data.HoldTerms,
	}
	page.SaleStatus = saleStatus(data.Event.Status, data.Releases, data.Windows, now)
	page.OnSaleAt, page.PresaleAt = saleDates(page.SaleStatus, data.Releases, data.Windows, now)
	page.MinPriceCents, page.MaxPriceCents = priceRange(page.SaleStatus, data.Releases, data.Windows, now)
	return page, nil
}

// saleDates returns the event page's on_sale_at and presale_at, which
// follow the sale status like the price range (decided 2026-12-10, the
// third review of build step 7; Step 4 design 4.6), so the dates describe
// the sale the status is about:
//   - on_sale: on_sale_at is the start of the public window open now (of a
//     release with available tickets; the earliest if several);
//     presale_at is null;
//   - presale: presale_at is the start of the presale window open now (of a
//     release with available tickets); on_sale_at is the start of a public
//     window open now whose tickets are all held, else the next public
//     start of releases with tickets (available or held), or null;
//   - all_held: like on_sale when a public window open now has held
//     tickets, else like presale, for the held tickets (Claude's call: the
//     review's list left it out; it mirrors all_held's price range, public
//     first);
//   - not_yet_on_sale: the next presale and the next public start of
//     releases with tickets (available or held); each date that none of
//     those gives comes from releases with no tickets yet, on its own
//     (their price stays null);
//     a window already open never gives a "next" start (Claude's call: a
//     release with no tickets yet in an open window has no date to show);
//   - sold_out, sales_ended, cancelled, postponed: both null.
//
// The earliest start wins where several windows qualify.
func saleDates(status SaleStatus, releases []ReleaseStock, windows []SaleWindow, now time.Time) (onSaleAt, presaleAt *time.Time) {
	stock := make(map[int64]ReleaseStock, len(releases))
	for _, r := range releases {
		stock[r.ID] = r
	}
	// earliest is the earliest start of the windows of kind (presale or
	// public) whose window and release pass keep.
	earliest := func(presale bool, keep func(r ReleaseStock, w SaleWindow) bool) *time.Time {
		var first *time.Time
		for _, w := range windows {
			r, ok := stock[w.ReleaseID]
			if w.IsPresale != presale || !ok || !keep(r, w) {
				continue
			}
			start := w.StartsAt // a new variable each time round, so &start is safe to keep
			if first == nil || start.Before(*first) {
				first = &start
			}
		}
		return first
	}
	isOpen := func(w SaleWindow) bool { return !now.Before(w.StartsAt) && now.Before(w.EndsAt) }
	isLater := func(w SaleWindow) bool { return now.Before(w.StartsAt) }
	nextWithTickets := func(presale bool) *time.Time {
		return earliest(presale, func(r ReleaseStock, w SaleWindow) bool { return hasTickets(r) && isLater(w) })
	}
	openWith := func(presale bool, count func(r ReleaseStock) int64) *time.Time {
		return earliest(presale, func(r ReleaseStock, w SaleWindow) bool { return count(r) > 0 && isOpen(w) })
	}
	available := func(r ReleaseStock) int64 { return r.AvailableTickets }
	held := func(r ReleaseStock) int64 { return r.HeldTickets }

	// publicSale is on_sale_at beside a presale: a public window open now
	// whose tickets are all held (they come back if a hold ends unpaid)
	// before one opening later (decided 2026-12-11, the fourth review).
	publicSale := func() *time.Time {
		if open := openWith(false, held); open != nil {
			return open
		}
		return nextWithTickets(false)
	}
	switch status {
	case SaleOnSale:
		return openWith(false, available), nil
	case SalePresale:
		return publicSale(), openWith(true, available)
	case SaleAllHeld:
		if public := openWith(false, held); public != nil {
			return public, nil
		}
		return publicSale(), openWith(true, held)
	case SaleNotYetOnSale:
		// Each date falls back on its own (decided 2026-12-11, the fourth
		// review): a date no release with tickets gives comes from the
		// releases with no tickets yet.
		noneYet := func(r ReleaseStock, w SaleWindow) bool { return r.TotalTickets == 0 && isLater(w) }
		if onSaleAt = nextWithTickets(false); onSaleAt == nil {
			onSaleAt = earliest(false, noneYet)
		}
		if presaleAt = nextWithTickets(true); presaleAt == nil {
			presaleAt = earliest(true, noneYet)
		}
		return onSaleAt, presaleAt
	default:
		return nil, nil
	}
}

// windowState says where a set of windows stands at one moment.
type windowState struct {
	publicOpen  bool      // a public window is open now
	presaleOpen bool      // a presale window is open now
	later       bool      // a window opens later
	nextStart   time.Time // when the earliest later window opens (if later)
	any         bool      // the release has at least one window, at any time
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
			if !st.later || w.StartsAt.Before(st.nextStart) {
				st.nextStart = w.StartsAt
			}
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
// the event's sale status is about (decided 2026-12-09, second review, and
// 2026-12-10, the third; Step 4 design 4.6), so the range always describes
// what the status says:
//   - on_sale: available tickets in releases with a public window open now;
//   - presale: available tickets in releases with a presale window open now
//     (none with a public window open now has any: that would be on_sale);
//   - all_held: held tickets in releases with a public window open now, or,
//     if there are none, held tickets in releases with a presale window open
//     now;
//   - not_yet_on_sale: available and held tickets in releases with a window
//     opening later, public or presale: the releases its dates come from
//     (decided 2026-12-10, the third review of build step 7, replacing
//     public first); releases with no tickets yet have no price;
//   - sold_out, sales_ended, cancelled, postponed: none.
//
// Both are nil if there are none (a not_yet_on_sale event whose releases
// have no tickets yet, or no windows at all).
func priceRange(status SaleStatus, releases []ReleaseStock, windows []SaleWindow, now time.Time) (lowest, highest *int64) {
	states := windowsByRelease(windows, now)
	span := func(counts func(r ReleaseStock, st windowState) bool) (lowest, highest *int64) {
		for _, r := range releases {
			if counts(r, states[r.ID]) {
				lowest, highest = widen(lowest, highest, r.PriceCents)
			}
		}
		return lowest, highest
	}
	// publicFirst is the range of the releases public says count, or, if
	// they have none, of those presale says count.
	publicFirst := func(public, presale func(r ReleaseStock, st windowState) bool) (lowest, highest *int64) {
		if lowest, highest = span(public); lowest == nil {
			lowest, highest = span(presale)
		}
		return lowest, highest
	}
	switch status {
	case SaleOnSale:
		return span(func(r ReleaseStock, st windowState) bool { return r.AvailableTickets > 0 && st.publicOpen })
	case SalePresale:
		return span(func(r ReleaseStock, st windowState) bool { return r.AvailableTickets > 0 && st.presaleOpen })
	case SaleAllHeld:
		return publicFirst(
			func(r ReleaseStock, st windowState) bool { return r.HeldTickets > 0 && st.publicOpen },
			func(r ReleaseStock, st windowState) bool { return r.HeldTickets > 0 && st.presaleOpen },
		)
	case SaleNotYetOnSale:
		return span(func(r ReleaseStock, st windowState) bool { return hasTickets(r) && st.later })
	default:
		return nil, nil
	}
}

// hasTickets says whether a release has tickets left to sell: available
// or held ones (a hold ending unpaid frees them).
func hasTickets(r ReleaseStock) bool {
	return r.AvailableTickets+r.HeldTickets > 0
}

// widen returns the range lowest..highest stretched to include price.
func widen(lowest, highest *int64, price int64) (*int64, *int64) {
	if lowest == nil || price < *lowest {
		lowest = &price
	}
	if highest == nil || price > *highest {
		highest = &price
	}
	return lowest, highest
}

// saleStatus decides the event's sale status at time now (decided
// 2026-12-10, the third review; Step 4 design 4.6). The first rule that
// holds wins, in the order of the SaleStatus constants:
//  1. the event is cancelled → cancelled; postponed → postponed (6.8:
//     unpublished after sales, it sells nothing until published again);
//  2. a public window open now has available tickets → on_sale;
//  3. only presale windows open now have available tickets → presale;
//  4. a window open now has held tickets → all_held (a hold ending unpaid
//     frees them while they can be bought);
//  5. a window opening later has available or held tickets, or a window
//     open now or later belongs to a release with no tickets at all yet
//     (decided 2026-12-10, the third review of build step 7: open now
//     too, no longer sold_out) → not_yet_on_sale;
//  6. a window is open now or opens later, and its releases' tickets are all
//     sold → sold_out;
//  7. no windows at all → not_yet_on_sale (published before its sale was
//     scheduled; its sale dates are null);
//  8. every window has closed → sales_ended.
//
// Rule 6 needs no count of sold tickets: a release with a window open now
// or later that reaches it has nothing available or held (rules 2 to 5)
// and has tickets (rule 5), so all its tickets are sold.
//
// Tickets in releases whose windows have all closed never decide the
// status, and neither do releases with no windows at all (seats held back,
// like a production hold). Publishing needs a release with a window that
// hasn't ended and a ticket (6.8 P2), but rule 7 stays: a published event
// can lose its windows later (W4: deleting the last one pauses sales).
func saleStatus(eventStatus string, releases []ReleaseStock, windows []SaleWindow, now time.Time) SaleStatus {
	switch eventStatus {
	case eventCancelled:
		return SaleCancelled
	case eventPostponed:
		return SalePostponed
	}

	states := windowsByRelease(windows, now)
	var publicAvailable, presaleAvailable, openHeld, laterUnsold, openOrLater bool
	for _, r := range releases {
		st := states[r.ID]
		open := st.publicOpen || st.presaleOpen
		openOrLater = openOrLater || open || st.later
		if r.AvailableTickets > 0 {
			publicAvailable = publicAvailable || st.publicOpen
			presaleAvailable = presaleAvailable || st.presaleOpen
		}
		if r.HeldTickets > 0 && open {
			openHeld = true
		}
		if (st.later && hasTickets(r)) || ((open || st.later) && r.TotalTickets == 0) {
			laterUnsold = true
		}
	}

	switch {
	case publicAvailable:
		return SaleOnSale
	case presaleAvailable:
		return SalePresale
	case openHeld:
		return SaleAllHeld
	case laterUnsold:
		return SaleNotYetOnSale
	case openOrLater:
		return SaleSoldOut
	case len(windows) == 0:
		return SaleNotYetOnSale
	default:
		return SaleEnded
	}
}
