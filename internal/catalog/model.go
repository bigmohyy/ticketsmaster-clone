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
}

// SaleWindow is a period when a release is on sale. A presale window needs
// a code; the code itself is never loaded here.
type SaleWindow struct {
	ReleaseID int64
	StartsAt  time.Time
	EndsAt    time.Time
	IsPresale bool
}

// ---- The event page (returned by the service) ----

// SaleStatus says whether a fan can buy tickets for an event right now.
type SaleStatus string

// The sale statuses, in order of precedence: the first that applies wins.
const (
	SaleCancelled    SaleStatus = "cancelled"       // the event is cancelled
	SaleSoldOut      SaleStatus = "sold_out"        // no ticket that was ever for sale is left
	SaleOnSale       SaleStatus = "on_sale"         // a public window is open, with tickets left
	SalePresale      SaleStatus = "presale"         // only presale (code) windows are open, with tickets left
	SaleNotYetOnSale SaleStatus = "not_yet_on_sale" // tickets left, and a window opens later
	SaleEnded        SaleStatus = "sales_ended"     // tickets left, but every window has closed
)

// EventPage is the event as a fan sees it: the stored data plus the values
// computed from releases and windows.
type EventPage struct {
	Event      Event
	Performers []Performer
	Matches    []Match

	SaleStatus SaleStatus
	// OnSaleAt is when the public sale opens (or opened): the earliest
	// public window. Nil if the event has no public window.
	OnSaleAt *time.Time
	// PresaleAt is the earliest presale window. Nil if there is none.
	PresaleAt *time.Time

	// MinPriceCents and MaxPriceCents cover tickets a fan can still buy:
	// available tickets in releases with a window open now or later. Nil
	// when there are none (sold out, or sales ended).
	MinPriceCents *int64
	MaxPriceCents *int64
}
