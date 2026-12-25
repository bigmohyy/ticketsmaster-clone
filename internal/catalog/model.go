// Package catalog serves the public reads a fan does before buying: the
// event page, the seat map, sections and tickets. No login is needed.
//
// The layers, outermost first:
//
//	Handler    (handler.go)    HTTP: reads the URL, writes JSON
//	Service    (service.go)    business rules: who may see what, sale status
//	Repository (repository.go) data: runs the sqlc queries, converts rows
package catalog

import "time"

// Currency is the currency of every price on the platform. The schema stores
// prices without a currency, so the whole platform is single-currency for
// now; supporting several would need a migration.
const Currency = "USD"

// ---- Data as stored (returned by the repository) ----

// EventData is everything stored about one event that its page needs,
// before any business rule is applied.
type EventData struct {
	Event      Event
	Performers []Performer
	Matches    []Match
	Releases   []ReleaseStock
	Windows    []SaleWindow
	// HoldTerms is added by WithHoldTerms, not read by the repository; nil
	// when unknown (the lookup failed).
	HoldTerms *HoldTerms
}

// Event is the event row with its venue and categories.
type Event struct {
	ID          int64
	Name        string
	Status      string // draft, published, postponed, cancelled
	TicketLimit int
	StartsAt    time.Time
	EndsAt      time.Time
	LayoutID    int64
	Venue       Venue
	Category    Category
	Subcategory Category
}

// Venue is where an event takes place.
type Venue struct {
	ID      int64
	Name    string
	City    string
	Country string
}

// Category is a category or a subcategory: an ID and a name.
type Category struct {
	ID   int64
	Name string
}

// Performer is an artist playing at the event.
type Performer struct {
	ID   int64
	Name string
}

// Match is one game of a sports event.
type Match struct {
	ID       int64
	StartsAt time.Time
	EndsAt   time.Time
	Team1    Team
	Team2    Team
}

// Team is one side of a match.
type Team struct {
	ID   int64
	Name string
}

// ReleaseStock is one price tier and how many of its tickets are left.
type ReleaseStock struct {
	ID               int64
	PriceCents       int64
	AvailableTickets int64
	// HeldTickets are in fans' holds: they become available again if a hold
	// ends unpaid (all_held, Step 4 design 4.6). Never shown as a number.
	HeldTickets int64
	// TotalTickets counts every ticket of the release, sold ones included:
	// 0 means none has been created yet (the release's sale is still being
	// set up), which saleStatus reads as not_yet_on_sale, not sold_out.
	TotalTickets int64
}

// SaleWindow is a period when a release is on sale. A presale window needs
// a code; the code itself is never loaded here.
type SaleWindow struct {
	ReleaseID int64
	StartsAt  time.Time
	EndsAt    time.Time
	IsPresale bool
}

// ---- Layouts: the seat map drawing ----
//
// A layout is the same for every event that uses it, so it holds no
// statuses or prices: those come from the event's tickets.
//
// These types are also stored in the cache as JSON (see cache.go): the
// whole Layout, and each LayoutSection on its own. A change to their fields
// changes the cached format: bump layoutCacheVersion and
// layoutSectionCacheVersion.

// Layout is a seating configuration of a venue, with every section, row and
// seat, in map order.
type Layout struct {
	ID        int64
	VenueID   int64
	Name      string
	ImagePath string // object-storage key of the map image
	Sections  []LayoutSection
	// Public says whether fans may see the layout: an event fans can see
	// (not a draft) uses it. Organizers read their own whatever it says.
	Public bool
}

// LayoutSection is one section of a layout and its rows.
type LayoutSection struct {
	ID   int64
	Name string
	Rows []LayoutRow
}

// LayoutRow is one row of a section and its seats.
type LayoutRow struct {
	Label string
	Seats []LayoutSeat
}

// LayoutSeat is one seat. Rating (1 to 5) is nil when the seat has none.
type LayoutSeat struct {
	ID     int64
	Number string
	Rating *int
}

// ---- Event sales and tickets: what changes per event ----
//
// Like Layout, EventSales and SectionTicket are stored in the cache as JSON:
// a change to their fields needs a new cache version (see cache.go).

// EventSales is an event's sale setup: its status, its layout, its releases
// and their windows. It changes only when the organizer edits the event, so
// it can be cached for long. It holds the raw window times, never a computed
// status, so a window opening doesn't make a cached copy wrong: every
// request compares the windows with the current time.
type EventSales struct {
	EventID     int64
	Status      string // draft, published, postponed, cancelled
	LayoutID    int64
	TicketLimit int // the most tickets one fan may buy
	Releases    []Release
	Windows     []SaleWindow
}

// Release is a price tier of an event.
type Release struct {
	ID         int64
	Name       string
	Type       string // standard or vip
	PriceCents int64
}

// SectionTicket is one ticket of an event in one section, with its status
// as stored: available, held or sold. It changes with every hold and sale.
type SectionTicket struct {
	TicketID  int64
	SeatID    int64
	ReleaseID int64
	Status    string
}

// ---- Section detail (returned by the service) ----

// SeatStatus is a seat's status as a fan sees it. Fans never see "held" or
// "sold": both are "unavailable", so how many seats are held or sold doesn't
// leak.
type SeatStatus string

// The seat statuses.
const (
	SeatAvailable    SeatStatus = "available"       // a public window is open: anyone can hold it
	SeatPresale      SeatStatus = "presale"         // only a presale window is open: holding needs the code
	SeatNotYetOnSale SeatStatus = "not_yet_on_sale" // its sale opens later (see OnSaleAt)
	SeatUnavailable  SeatStatus = "unavailable"     // sold, held, held back, no ticket, sale ended, or event cancelled or postponed
)

// SectionPage is one section of an event, seat by seat, in map order.
type SectionPage struct {
	EventID   int64
	SectionID int64
	Name      string
	Seats     []SeatView
}

// SeatView is one seat as a fan sees it. Which fields are set depends on
// Status:
//
//	available, presale: TicketID, PriceCents, Release
//	not_yet_on_sale:    PriceCents, Release, OnSaleAt
//	unavailable:        none of them (so the reason doesn't leak)
type SeatView struct {
	SeatID     int64
	Row        string
	Number     string
	Rating     *int
	Status     SeatStatus
	TicketID   *int64
	PriceCents *int64
	Release    *Release
	OnSaleAt   *time.Time
}

// ---- Availability: sections summary and ticket list ----

// TicketFilters narrow the tickets counted (sections summary) or listed
// (ticket list). The zero value filters nothing.
type TicketFilters struct {
	MinPriceCents *int64 // nil: no lower bound
	MaxPriceCents *int64 // nil: no upper bound
	Quantity      int    // 0 or 1: no filter; N: only sections with at least N matching tickets
	ReleaseType   string // "", "standard" or "vip"
}

// AvailabilityQuery is what the repository needs for the summary: the
// filters, plus the event's layout and the moment "buyable now" refers to.
type AvailabilityQuery struct {
	EventID int64
	Now     time.Time
	Filters TicketFilters
}

// SectionAvailability is one section in the sections summary.
type SectionAvailability struct {
	SectionID        int64
	Name             string
	AvailableTickets int64  // buyable now (public or presale) and matching the filters
	PresaleTickets   int64  // how many of those need a presale code
	MinPriceCents    *int64 // nil when AvailableTickets is 0
	MaxPriceCents    *int64
}

// SectionsSummary is the sections summary of an event: every section of
// its layout, with or without tickets, so a map can grey out the empty ones.
type SectionsSummary struct {
	EventID  int64
	Sections []SectionAvailability
}

// TicketSort is the order of the ticket list.
type TicketSort string

// The allowed sorts. Every sort ends with ticket_id, so the order is total.
const (
	SortPrice     TicketSort = "price"  // cheapest first (the default)
	SortPriceDesc TicketSort = "-price" // most expensive first
	SortBest      TicketSort = "best"   // highest seat rating first, then cheapest
)

// TicketListQuery is one request for a page of the ticket list.
type TicketListQuery struct {
	Filters TicketFilters
	Sort    TicketSort
	Limit   int    // page size
	Cursor  string // "" for the first page, else a previous page's NextCursor
}

// TicketPageQuery is what the repository needs for one page: the
// filters, the sort, where the page starts and its size.
type TicketPageQuery struct {
	EventID int64
	Now     time.Time
	Filters TicketFilters
	Sort    TicketSort
	After   *ticketCursor // nil: the first page
	Limit   int
}

// BuyableTicket is one ticket in the ticket list: buyable now, with its
// seat, section and release.
type BuyableTicket struct {
	TicketID    int64
	SectionID   int64
	SectionName string
	Row         string
	Number      string
	Rating      *int
	PriceCents  int64
	Presale     bool // only a presale window is open: holding it needs the code
	Release     Release
}

// TicketList is one page of the ticket list. NextCursor is "" on the last
// page.
type TicketList struct {
	EventID    int64
	Tickets    []BuyableTicket
	NextCursor string
}

// ---- The event page (returned by the service) ----

// SaleStatus says whether a fan can buy tickets for an event right now.
type SaleStatus string

// The event statuses the catalog decides on (events.event_status): a
// cancelled or postponed event's page is shown, but it sells nothing (its
// sale status says which; its seats are unavailable; postponed since 6.8
// P3/P4, an unpublish after sales). Drafts never reach the catalog's rules.
const (
	eventCancelled = "cancelled"
	eventPostponed = "postponed"
)

// The sale statuses, in order of precedence: the first that applies wins
// (saleStatus; decided 2026-12-10, the third review). not_yet_on_sale is
// also the status of an event with no windows at all (rule 7).
const (
	SaleCancelled    SaleStatus = "cancelled"       // the event is cancelled
	SalePostponed    SaleStatus = "postponed"       // the event is postponed (unpublished after sales, 6.8): no sales until it is published again
	SaleOnSale       SaleStatus = "on_sale"         // a public window open now has available tickets
	SalePresale      SaleStatus = "presale"         // only presale (code) windows open now have available tickets
	SaleAllHeld      SaleStatus = "all_held"        // a window open now has held tickets, none available: they come back if a hold ends unpaid
	SaleNotYetOnSale SaleStatus = "not_yet_on_sale" // a window opening later has available or held tickets, or a window open now or later has a release with none yet; or no window at all
	SaleSoldOut      SaleStatus = "sold_out"        // a window is open now or opens later, and its releases' tickets are all sold
	SaleEnded        SaleStatus = "sales_ended"     // every window has closed
)

// EventPage is the event as a fan sees it: the stored data plus the values
// computed from releases and windows.
type EventPage struct {
	Event      Event
	Performers []Performer
	Matches    []Match

	SaleStatus SaleStatus
	// OnSaleAt and PresaleAt follow SaleStatus (saleDates, decided
	// 2026-12-10): the public sale and the presale the status is about,
	// open now or next; both nil for sold_out, sales_ended and cancelled,
	// and wherever no window qualifies.
	OnSaleAt  *time.Time
	PresaleAt *time.Time

	// MinPriceCents and MaxPriceCents cover the tickets SaleStatus is about
	// (priceRange): on_sale, the available tickets in public windows open
	// now; presale, those in releases with presale windows open; all_held,
	// the held tickets in open windows (public first); not_yet_on_sale, the
	// tickets in windows opening later, public or presale. Nil when there are
	// none, and always for sold_out, sales_ended and cancelled.
	MinPriceCents *int64
	MaxPriceCents *int64

	// HoldTerms says whether the event is in rush and how long a hold
	// created now would last; nil when unknown.
	HoldTerms *HoldTerms
}
