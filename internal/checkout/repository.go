// Package checkout is the fan's way from seats to tickets: holds now;
// payments, the provider's webhook and order creation in step 5; and the
// hold expiry the worker runs. It is one package because one transaction
// changes all of these together (docs/api-design.md, Step 4 design).
package checkout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// Repository is the checkout package's data access: holds and the tickets
// they claim. It works on the pool or inside a transaction; the service
// opens the transactions (inTx), because which steps belong in one is a
// business rule (Step 4 design 4.4).
type Repository struct {
	q    *db.Queries
	conn Conn
}

// Conn is what a Repository runs on: the pool, or a transaction. Both run
// queries and can begin a transaction (inside a transaction, a savepoint).
type Conn interface {
	db.DBTX
	database.Beginner
}

// NewRepository returns a repository using conn, a pool or a transaction.
func NewRepository(conn Conn) *Repository {
	return &Repository{q: db.New(conn), conn: conn}
}

// inTx runs fn with a repository inside one transaction: committed if fn
// returns nil, rolled back otherwise.
func (r *Repository) inTx(ctx context.Context, fn func(tx *Repository) error) error {
	return database.WithTx(ctx, r.conn, func(tx pgx.Tx) error {
		return fn(NewRepository(tx))
	})
}

// inSnapshot runs fn's reads in one read-only snapshot, so a hold and its
// tickets are read as of the same moment.
func (r *Repository) inSnapshot(ctx context.Context, fn func(tx *Repository) error) error {
	return database.WithSnapshot(ctx, r.conn, func(tx pgx.Tx) error {
		return fn(NewRepository(tx))
	})
}

// errActiveHoldExists: creating a hold failed on the unique index
// holds_one_active_per_user_event_idx, because the fan already has an
// active hold for the event (a racing POST made it).
var errActiveHoldExists = errors.New("the fan already has an active hold for this event")

// Hold statuses (the holds.hold_status column).
const (
	statusActive    = "active"
	statusExpired   = "expired"
	statusReleased  = "released"
	statusConverted = "converted"
)

// eventForHold is what POST /holds checks about an event.
type eventForHold struct {
	Status      string
	TicketLimit int
}

// eventForHold returns the event, ok false when it doesn't exist.
func (r *Repository) eventForHold(ctx context.Context, eventID int64) (eventForHold, bool, error) {
	row, err := r.q.GetEventForHold(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventForHold{}, false, nil
	}
	if err != nil {
		return eventForHold{}, false, fmt.Errorf("get event for hold: %w", err)
	}
	return eventForHold{Status: row.EventStatus, TicketLimit: int(row.TicketLimit)}, true, nil
}

// requestedTicket is a ticket a fan asked to hold, as stored.
type requestedTicket struct {
	ID        int64
	EventID   int64
	ReleaseID int64
}

// requestedTickets returns the tickets that exist among ids, sorted by ID.
func (r *Repository) requestedTickets(ctx context.Context, ids []int64) ([]requestedTicket, error) {
	rows, err := r.q.GetTicketsForHold(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("get tickets for hold: %w", err)
	}
	tickets := make([]requestedTicket, len(rows))
	for i, row := range rows {
		tickets[i] = requestedTicket{ID: row.TicketID, EventID: row.EventID, ReleaseID: row.ReleaseID}
	}
	return tickets, nil
}

// openWindow is a sale window open now. PresaleCode is nil for a public
// window. The code never leaves the service.
type openWindow struct {
	ReleaseID   int64
	PresaleCode *string
}

// openWindows returns the windows open now (Postgres's clock) for the
// given releases.
func (r *Repository) openWindows(ctx context.Context, releaseIDs []int64) ([]openWindow, error) {
	rows, err := r.q.OpenWindowsForReleases(ctx, releaseIDs)
	if err != nil {
		return nil, fmt.Errorf("open windows for releases: %w", err)
	}
	windows := make([]openWindow, len(rows))
	for i, row := range rows {
		windows[i] = openWindow{ReleaseID: row.ReleaseID, PresaleCode: row.PresaleCode}
	}
	return windows, nil
}

// ticketsTowardLimit counts what the fan's ticket_limit for the event
// covers: the tickets they own for it plus those in their active hold.
func (r *Repository) ticketsTowardLimit(ctx context.Context, userID, eventID int64) (int, error) {
	n, err := r.q.CountTicketsTowardLimit(ctx, db.CountTicketsTowardLimitParams{EventID: eventID, UserID: userID})
	if err != nil {
		return 0, fmt.Errorf("count tickets toward limit: %w", err)
	}
	return int(n), nil
}

// activeHold is the fan's active hold for an event, locked.
type activeHold struct {
	ID         int64
	PastExpiry bool // by Postgres's clock
}

// lockActiveHold locks the fan's active hold for the event, ok false when
// there is none.
func (r *Repository) lockActiveHold(ctx context.Context, userID, eventID int64) (activeHold, bool, error) {
	row, err := r.q.LockActiveHold(ctx, db.LockActiveHoldParams{UserID: userID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return activeHold{}, false, nil
	}
	if err != nil {
		return activeHold{}, false, fmt.Errorf("lock active hold: %w", err)
	}
	return activeHold{ID: row.HoldID, PastExpiry: row.PastExpiry}, true, nil
}

// activeHoldID returns the ID of the fan's active hold for the event, ok
// false when there is none. It locks nothing.
func (r *Repository) activeHoldID(ctx context.Context, userID, eventID int64) (int64, bool, error) {
	id, err := r.q.GetActiveHoldID(ctx, db.GetActiveHoldIDParams{UserID: userID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("get active hold ID: %w", err)
	}
	return id, true, nil
}

// createHold starts an active hold lasting d from Postgres's now(). A fan
// who already has an active hold for the event gets errActiveHoldExists;
// the transaction is then aborted and must be rolled back.
func (r *Repository) createHold(ctx context.Context, userID, eventID int64, d time.Duration) (id int64, expiresAt time.Time, err error) {
	row, err := r.q.CreateHold(ctx, db.CreateHoldParams{UserID: userID, EventID: eventID, DurationMs: d.Milliseconds()})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "holds_one_active_per_user_event_idx" {
		return 0, time.Time{}, errActiveHoldExists
	}
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("create hold: %w", err)
	}
	return row.HoldID, row.ExpiresAt, nil
}

// claimTickets holds the tickets among ids that are still available for
// holdID (locked in ID order) and returns the IDs it claimed. The caller
// rolls back when that is fewer than asked for.
func (r *Repository) claimTickets(ctx context.Context, eventID, holdID int64, ids []int64) ([]int64, error) {
	rows, err := r.q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: eventID, TicketIds: ids, HoldID: holdID})
	if err != nil {
		return nil, fmt.Errorf("claim tickets: %w", err)
	}
	claimed := make([]int64, len(rows))
	for i, row := range rows {
		claimed[i] = row.TicketID
	}
	return claimed, nil
}

// endHold ends an active hold with status (expired, released, converted).
// Call it with the hold locked. A hold that has already ended is left
// alone.
func (r *Repository) endHold(ctx context.Context, holdID int64, status string) error {
	if _, err := r.q.EndHold(ctx, db.EndHoldParams{Status: status, HoldID: holdID}); err != nil {
		return fmt.Errorf("end hold: %w", err)
	}
	return nil
}

// freeHoldTickets makes every ticket of the hold available again (locked
// in ID order). Call it with the hold locked.
func (r *Repository) freeHoldTickets(ctx context.Context, holdID int64) error {
	if _, err := r.q.FreeHoldTickets(ctx, db.FreeHoldTicketsParams{HoldID: holdID}); err != nil {
		return fmt.Errorf("free hold tickets: %w", err)
	}
	return nil
}

// holdState is one of the fan's holds, without its tickets.
type holdState struct {
	ID         int64
	EventID    int64
	Status     string
	ExpiresAt  time.Time
	PastExpiry bool // active and past expires_at, by Postgres's clock
}

// lockHold locks one of the fan's holds, ok false when it doesn't exist or
// is another fan's.
func (r *Repository) lockHold(ctx context.Context, holdID, userID int64) (holdState, bool, error) {
	row, err := r.q.LockHold(ctx, db.LockHoldParams{HoldID: holdID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return holdState{}, false, nil
	}
	if err != nil {
		return holdState{}, false, fmt.Errorf("lock hold: %w", err)
	}
	return holdState{ID: row.HoldID, EventID: row.EventID, Status: row.HoldStatus, ExpiresAt: row.ExpiresAt, PastExpiry: row.PastExpiry}, true, nil
}

// hold reads one of the fan's holds without a lock, ok false when it
// doesn't exist or is another fan's.
func (r *Repository) hold(ctx context.Context, holdID, userID int64) (holdState, bool, error) {
	row, err := r.q.GetHold(ctx, db.GetHoldParams{HoldID: holdID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return holdState{}, false, nil
	}
	if err != nil {
		return holdState{}, false, fmt.Errorf("get hold: %w", err)
	}
	return holdState{ID: row.HoldID, EventID: row.EventID, Status: row.HoldStatus, ExpiresAt: row.ExpiresAt, PastExpiry: row.PastExpiry}, true, nil
}

// holdTickets returns the hold's tickets, sorted by ID.
func (r *Repository) holdTickets(ctx context.Context, holdID int64) ([]HoldTicket, error) {
	rows, err := r.q.ListHoldTickets(ctx, holdID)
	if err != nil {
		return nil, fmt.Errorf("list hold tickets: %w", err)
	}
	tickets := make([]HoldTicket, len(rows))
	for i, row := range rows {
		tickets[i] = HoldTicket{
			TicketID:    row.TicketID,
			SectionID:   row.SectionID,
			SectionName: row.SectionName,
			Row:         row.RowLabel,
			Number:      row.SeatNumber,
			ReleaseID:   row.ReleaseID,
			ReleaseName: row.ReleaseName,
			ReleaseType: row.ReleaseType,
			PriceCents:  row.PriceCents,
		}
	}
	return tickets, nil
}
