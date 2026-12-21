// Package orders serves a fan's orders and tickets, read-only (step 5,
// build step 6; docs/api-design.md 5.5e). Orders are created by the
// payment webhook in checkout and never change; this package only reads
// them.
package orders

import "time"

// Ticket statuses as the API shows them (decision 4).
const (
	// TicketValid: the ticket is good for its event.
	TicketValid = "valid"
	// TicketEventCancelled: the organizer cancelled the event.
	TicketEventCancelled = "event_cancelled"
)

// eventCancelled is events.event_status for a cancelled event.
const eventCancelled = "cancelled"

// EventSummary is the event an order or ticket is for (decision 2).
type EventSummary struct {
	ID        int64
	Name      string
	Status    string // draft, published, postponed, cancelled
	StartsAt  time.Time
	EndsAt    time.Time
	VenueName string
}

// Order is one of the fan's orders. PaymentStatus is set only by GetOrder
// (decision 6): a payment the provider refunded after the order existed
// is "refunded" while the order stays "paid", with its tickets valid until
// Phase 4. That is an expected state, not a bug (5.5e).
type Order struct {
	ID            int64
	Status        string // paid (cancelled and refunded come with Phase 4)
	TotalCents    int64
	Currency      string
	TicketCount   int64
	CreatedAt     time.Time
	Event         EventSummary
	PaymentID     int64  // GetOrder only
	PaymentStatus string // GetOrder only
}

// OrderPage is one page of the fan's orders, the newest first.
// NextCursor is empty on the last page.
type OrderPage struct {
	Orders     []Order
	NextCursor string
}

// Seat is where a ticket sits.
type Seat struct {
	SectionID   int64
	SectionName string
	RowLabel    string
	SeatNumber  string
}

// Release is a ticket's price tier.
type Release struct {
	ID   int64
	Name string
	Type string // standard, vip
}

// ReceiptLine is one ticket of an order (decision 5, A): its price as
// bought, its seat and release as they are now (a sold ticket never
// changes release; a renamed release shows its new name), no ticket code,
// whoever owns the ticket now.
type ReceiptLine struct {
	TicketID       int64
	Seat           Seat
	Release        Release
	SalePriceCents int64
}

// Ticket is a ticket the fan owns now. Code is set only by GetTicket
// (D10: never in a list).
type Ticket struct {
	ID             int64
	Status         string // TicketValid or TicketEventCancelled
	Past           bool   // the event's end time has passed
	Event          EventSummary
	Seat           Seat
	Release        Release
	PricePaidCents int64
	Currency       string
	OrderID        int64
	Code           string // GetTicket only
}

// TicketPage is one page of the fan's tickets: the upcoming ones, the
// soonest first, then the past ones, the most recent first (decision 3).
// NextCursor is empty on the last page.
type TicketPage struct {
	Tickets    []Ticket
	NextCursor string
}

// ticketStatus derives a ticket's status from its event's (decision 4).
func ticketStatus(eventStatus string) string {
	if eventStatus == eventCancelled {
		return TicketEventCancelled
	}
	return TicketValid
}
