package orders

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// Repository reads orders and tickets. Every method filters by the fan:
// another fan's order or ticket is "not found".
type Repository struct {
	q *db.Queries
}

// NewRepository returns a repository on conn (the pool, or a transaction).
func NewRepository(conn db.DBTX) *Repository {
	return &Repository{q: db.New(conn)}
}

// keyset is where a page starts; the zero value for the first page.
type keyset struct {
	set bool
	c   cursor
}

// listOrders returns up to limit of the fan's orders after the keyset,
// the newest first.
func (r *Repository) listOrders(ctx context.Context, userID int64, after keyset, limit int) ([]Order, error) {
	rows, err := r.q.ListUserOrders(ctx, db.ListUserOrdersParams{
		UserID: userID, HasCursor: after.set, AfterCreatedAt: after.c.at(), AfterOrderID: after.c.ID, PageSize: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list orders: %w", err)
	}
	orders := make([]Order, 0, len(rows))
	for _, row := range rows {
		orders = append(orders, Order{
			ID: row.OrderID, Status: row.OrderStatus, TotalCents: row.TotalCents, Currency: row.Currency,
			TicketCount: row.TicketCount, CreatedAt: row.CreatedAt,
			Event: EventSummary{ID: row.EventID, Name: row.EventName, Status: row.EventStatus,
				StartsAt: row.StartsAt, EndsAt: row.EndsAt, VenueName: row.VenueName},
		})
	}
	return orders, nil
}

// getOrder returns one of the fan's orders with its payment's status; ok
// false when the fan has no such order.
func (r *Repository) getOrder(ctx context.Context, userID, orderID int64) (Order, bool, error) {
	row, err := r.q.GetUserOrder(ctx, db.GetUserOrderParams{OrderID: orderID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, false, nil
	}
	if err != nil {
		return Order{}, false, fmt.Errorf("get order: %w", err)
	}
	return Order{
		ID: row.OrderID, Status: row.OrderStatus, TotalCents: row.TotalCents, Currency: row.Currency,
		TicketCount: row.TicketCount, CreatedAt: row.CreatedAt, PaymentID: row.PaymentID, PaymentStatus: row.PaymentStatus,
		Event: EventSummary{ID: row.EventID, Name: row.EventName, Status: row.EventStatus,
			StartsAt: row.StartsAt, EndsAt: row.EndsAt, VenueName: row.VenueName},
	}, true, nil
}

// listOrderTickets returns an order's receipt. The caller checks first
// that the order is the fan's.
func (r *Repository) listOrderTickets(ctx context.Context, orderID int64) ([]ReceiptLine, error) {
	rows, err := r.q.ListOrderTickets(ctx, orderID)
	if err != nil {
		return nil, fmt.Errorf("list order tickets: %w", err)
	}
	lines := make([]ReceiptLine, 0, len(rows))
	for _, row := range rows {
		lines = append(lines, ReceiptLine{
			TicketID:       row.TicketID,
			Seat:           Seat{SectionID: row.SectionID, SectionName: row.SectionName, RowLabel: row.RowLabel, SeatNumber: row.SeatNumber},
			Release:        Release{ID: row.ReleaseID, Name: row.ReleaseName, Type: row.ReleaseType},
			SalePriceCents: row.SalePriceCents,
		})
	}
	return lines, nil
}

// listTickets returns up to limit tickets the fan owns after the keyset:
// upcoming, the soonest first, then past, the most recent first.
func (r *Repository) listTickets(ctx context.Context, userID int64, after keyset, limit int) ([]Ticket, error) {
	rows, err := r.q.ListUserTickets(ctx, db.ListUserTicketsParams{
		UserID: userID, HasCursor: after.set, AfterPast: after.c.Past, AfterStartsAt: after.c.at(),
		AfterTicketID: after.c.ID, PageSize: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list tickets: %w", err)
	}
	tickets := make([]Ticket, 0, len(rows))
	for _, row := range rows {
		tickets = append(tickets, Ticket{
			ID: row.TicketID, Status: ticketStatus(row.EventStatus), Past: row.Past,
			Event: EventSummary{ID: row.EventID, Name: row.EventName, Status: row.EventStatus,
				StartsAt: row.StartsAt, EndsAt: row.EndsAt, VenueName: row.VenueName},
			Seat:           Seat{SectionID: row.SectionID, SectionName: row.SectionName, RowLabel: row.RowLabel, SeatNumber: row.SeatNumber},
			Release:        Release{ID: row.ReleaseID, Name: row.ReleaseName, Type: row.ReleaseType},
			PricePaidCents: row.SalePriceCents, Currency: row.Currency, OrderID: row.OrderID,
		})
	}
	return tickets, nil
}

// getTicket returns one ticket the fan owns, with its code; ok false when
// the fan doesn't own it.
func (r *Repository) getTicket(ctx context.Context, userID, ticketID int64) (Ticket, bool, error) {
	row, err := r.q.GetUserTicket(ctx, db.GetUserTicketParams{TicketID: ticketID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Ticket{}, false, nil
	}
	if err != nil {
		return Ticket{}, false, fmt.Errorf("get ticket: %w", err)
	}
	if row.Barcode == nil {
		// A sold ticket always has its code (a CHECK on tickets).
		return Ticket{}, false, fmt.Errorf("get ticket: sold ticket %d has no code", ticketID)
	}
	return Ticket{
		ID: row.TicketID, Status: ticketStatus(row.EventStatus), Past: row.Past,
		Event: EventSummary{ID: row.EventID, Name: row.EventName, Status: row.EventStatus,
			StartsAt: row.StartsAt, EndsAt: row.EndsAt, VenueName: row.VenueName},
		Seat:           Seat{SectionID: row.SectionID, SectionName: row.SectionName, RowLabel: row.RowLabel, SeatNumber: row.SeatNumber},
		Release:        Release{ID: row.ReleaseID, Name: row.ReleaseName, Type: row.ReleaseType},
		PricePaidCents: row.SalePriceCents, Currency: row.Currency, OrderID: row.OrderID, Code: *row.Barcode,
	}, true, nil
}
