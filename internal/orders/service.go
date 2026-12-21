package orders

import (
	"context"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// DefaultPageSize is a list's page size when the request gives no limit
// (decision 7: the catalog's ticket list's).
const DefaultPageSize = 20

// MaxPageSize is the largest limit a list accepts (decision 7).
const MaxPageSize = 100

var (
	errOrderNotFound  = apperr.NotFound("order_not_found", "No such order.")
	errTicketNotFound = apperr.NotFound("ticket_not_found", "No such ticket.")
)

// Service reads a fan's orders and tickets.
type Service struct {
	repo *Repository
}

// NewService returns a service on repo.
func NewService(repo *Repository) *Service {
	return &Service{repo: repo}
}

// ListParams is one page request: limit 1 to MaxPageSize (0: the default),
// and the cursor from the previous page (empty: the first page).
type ListParams struct {
	Limit  int
	Cursor string
}

// limit returns the page size to use.
func (p ListParams) limit() int {
	if p.Limit <= 0 {
		return DefaultPageSize
	}
	return min(p.Limit, MaxPageSize)
}

// keysetFrom decodes the cursor of a list of the given kind.
func keysetFrom(p ListParams, kind string) (keyset, error) {
	if p.Cursor == "" {
		return keyset{}, nil
	}
	c, err := decodeCursor(p.Cursor, kind)
	if err != nil {
		return keyset{}, errInvalidCursor
	}
	return keyset{set: true, c: c}, nil
}

// ListOrders returns one page of the fan's orders, the newest first.
func (s *Service) ListOrders(ctx context.Context, userID int64, p ListParams) (OrderPage, error) {
	after, err := keysetFrom(p, kindOrders)
	if err != nil {
		return OrderPage{}, err
	}
	limit := p.limit()
	orders, err := s.repo.listOrders(ctx, userID, after, limit+1)
	if err != nil {
		return OrderPage{}, err
	}
	page := OrderPage{Orders: orders}
	if len(orders) > limit {
		page.Orders = orders[:limit]
		last := page.Orders[limit-1]
		page.NextCursor = cursor{Kind: kindOrders, At: last.CreatedAt.UnixMicro(), ID: last.ID}.encode()
	}
	return page, nil
}

// GetOrder returns one of the fan's orders, with its payment's status;
// 404 order_not_found for another fan's.
func (s *Service) GetOrder(ctx context.Context, userID, orderID int64) (Order, error) {
	o, ok, err := s.repo.getOrder(ctx, userID, orderID)
	if err != nil {
		return Order{}, err
	}
	if !ok {
		return Order{}, errOrderNotFound
	}
	return o, nil
}

// ListOrderTickets returns an order's receipt (decision 5): every ticket
// it bought, as bought, without codes; 404 order_not_found for another
// fan's order. Not paged: an order holds at most its event's ticket limit.
func (s *Service) ListOrderTickets(ctx context.Context, userID, orderID int64) ([]ReceiptLine, error) {
	if _, err := s.GetOrder(ctx, userID, orderID); err != nil {
		return nil, err
	}
	return s.repo.listOrderTickets(ctx, orderID)
}

// ListTickets returns one page of the tickets the fan owns: upcoming, the
// soonest first, then past, the most recent first (decision 3).
func (s *Service) ListTickets(ctx context.Context, userID int64, p ListParams) (TicketPage, error) {
	after, err := keysetFrom(p, kindTickets)
	if err != nil {
		return TicketPage{}, err
	}
	limit := p.limit()
	tickets, err := s.repo.listTickets(ctx, userID, after, limit+1)
	if err != nil {
		return TicketPage{}, err
	}
	page := TicketPage{Tickets: tickets}
	if len(tickets) > limit {
		page.Tickets = tickets[:limit]
		last := page.Tickets[limit-1]
		page.NextCursor = cursor{Kind: kindTickets, Past: last.Past, At: last.Event.StartsAt.UnixMicro(), ID: last.ID}.encode()
	}
	return page, nil
}

// GetTicket returns one ticket the fan owns, with its code; 404
// ticket_not_found for a ticket the fan doesn't own.
func (s *Service) GetTicket(ctx context.Context, userID, ticketID int64) (Ticket, error) {
	t, ok, err := s.repo.getTicket(ctx, userID, ticketID)
	if err != nil {
		return Ticket{}, err
	}
	if !ok {
		return Ticket{}, errTicketNotFound
	}
	return t, nil
}
