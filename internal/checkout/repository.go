// Package checkout is the fan's way from seats to tickets: holds now;
// payments, the provider's webhook and order creation in step 5; and the
// hold expiry the worker runs. It is one package because one transaction
// changes all of these together (docs/api-design.md, Step 4 design).
package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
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

// lockEventForHold reads the event in the same statement that takes FOR
// KEY SHARE on it (6.8 P1): the read a claim decides on. ok false when it
// doesn't exist.
func (r *Repository) lockEventForHold(ctx context.Context, eventID int64) (eventForHold, bool, error) {
	row, err := r.q.LockEventForHold(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventForHold{}, false, nil
	}
	if err != nil {
		return eventForHold{}, false, fmt.Errorf("lock event for hold: %w", err)
	}
	return eventForHold{Status: row.EventStatus, TicketLimit: int(row.TicketLimit)}, true, nil
}

// eventForHold returns the event, ok false when it doesn't exist; unlocked,
// for the checks before a claim (the claim reads it again, locked).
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

// requestedTicket is a ticket a fan asked to hold or to remove, as
// stored.
type requestedTicket struct {
	ID        int64
	EventID   int64
	ReleaseID int64
	SectionID int64
	Status    string // available, held or sold
	HoldID    *int64 // the hold that has it, if any
	// SeatInLayout: the seat is in the event's layout. One that isn't
	// can't be sold (decided 2026-12-03).
	SeatInLayout bool
}

// requestedTickets returns the tickets that exist among ids, sorted by ID.
func (r *Repository) requestedTickets(ctx context.Context, ids []int64) ([]requestedTicket, error) {
	rows, err := r.q.GetTicketsForHold(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("get tickets for hold: %w", err)
	}
	tickets := make([]requestedTicket, len(rows))
	for i, row := range rows {
		tickets[i] = requestedTicket{
			ID:           row.TicketID,
			EventID:      row.EventID,
			ReleaseID:    row.ReleaseID,
			SectionID:    row.SectionID,
			Status:       row.TicketStatus,
			HoldID:       row.HoldID,
			SeatInLayout: row.SeatInLayout,
		}
	}
	return tickets, nil
}

// openWindow is a sale window open now. PresaleCode is nil for a public
// window. The code never leaves the service.
type openWindow struct {
	ReleaseID int64
	// StartsAt is when the window opened. Unused until build step 4: the
	// rush rule's time fallback turns rush on for a window opened within
	// HOLD_RUSH_PERIOD.
	StartsAt    time.Time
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
		windows[i] = openWindow{ReleaseID: row.ReleaseID, StartsAt: row.StartsAt, PresaleCode: row.PresaleCode}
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

// holdSpinRetryIn applies the anti-spinning limit (Step 4 design 4.5):
// limited reports whether the fan has at least limit.Limit holds for the
// event that ended unpaid (expired or released) within limit.Per, by
// Postgres's clock, and retryIn how long until one more may start.
func (r *Repository) holdSpinRetryIn(ctx context.Context, userID, eventID int64, limit ratelimit.Rule) (retryIn time.Duration, limited bool, err error) {
	ms, err := r.q.HoldSpinRetryIn(ctx, db.HoldSpinRetryInParams{
		UserID: userID, EventID: eventID, WindowMs: limit.Per.Milliseconds(), SpinLimit: int32(limit.Limit),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("count unpaid holds: %w", err)
	}
	return time.Duration(ms) * time.Millisecond, true, nil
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

// createHold starts an active hold lasting d from Postgres's now(), a rush
// hold when rush, and returns its ID, expires_at and created_at. A fan who
// already has an active hold for the event gets errActiveHoldExists; the
// transaction is then aborted and must be rolled back.
func (r *Repository) createHold(ctx context.Context, userID, eventID int64, d time.Duration, rush bool) (id int64, expiresAt, createdAt time.Time, err error) {
	row, err := r.q.CreateHold(ctx, db.CreateHoldParams{UserID: userID, EventID: eventID, DurationMs: d.Milliseconds(), Rush: rush})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "holds_one_active_per_user_event_idx" {
		return 0, time.Time{}, time.Time{}, errActiveHoldExists
	}
	if err != nil {
		return 0, time.Time{}, time.Time{}, fmt.Errorf("create hold: %w", err)
	}
	return row.HoldID, row.ExpiresAt, row.CreatedAt, nil
}

// ticketInSection is a ticket a hold claimed or freed, with its section:
// what the seat cache forgets after the commit (seatcache.go).
type ticketInSection struct {
	TicketID  int64
	SectionID int64
}

// ticketIDs returns the tickets' IDs, sorted.
func ticketIDs(tickets []ticketInSection) []int64 {
	ids := make([]int64, len(tickets))
	for i, t := range tickets {
		ids[i] = t.TicketID
	}
	slices.Sort(ids)
	return ids
}

// claimTickets holds, for holdID, the tickets that are still available,
// with a seat in the event's layout, and still in the release they were
// read with (whose windows were checked), locked in ID order, and returns
// those it claimed. The caller rolls back when that is fewer than asked
// for. Nothing is claimed for a hold that isn't active.
func (r *Repository) claimTickets(ctx context.Context, eventID, holdID int64, tickets []requestedTicket) ([]ticketInSection, error) {
	ids := make([]int64, len(tickets))
	releaseIDs := make([]int64, len(tickets))
	for i, t := range tickets {
		ids[i], releaseIDs[i] = t.ID, t.ReleaseID
	}
	rows, err := r.q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: eventID, TicketIds: ids, ReleaseIds: releaseIDs, HoldID: holdID})
	if err != nil {
		return nil, fmt.Errorf("claim tickets: %w", err)
	}
	claimed := make([]ticketInSection, len(rows))
	for i, row := range rows {
		claimed[i] = ticketInSection{TicketID: row.TicketID, SectionID: row.SectionID}
	}
	return claimed, nil
}

// lockTickets locks the event's tickets among ids, in ID order. Call it
// with the hold locked, before changing any of them.
func (r *Repository) lockTickets(ctx context.Context, eventID int64, ids []int64) error {
	if _, err := r.q.LockTickets(ctx, db.LockTicketsParams{EventID: eventID, TicketIds: ids}); err != nil {
		return fmt.Errorf("lock tickets: %w", err)
	}
	return nil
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

// freeAllHoldTickets makes every ticket of the hold available again
// (locked in ID order), and returns them. Call it with the hold locked,
// when ending it.
func (r *Repository) freeAllHoldTickets(ctx context.Context, holdID int64) ([]ticketInSection, error) {
	rows, err := r.q.FreeAllHoldTickets(ctx, holdID)
	if err != nil {
		return nil, fmt.Errorf("free all hold tickets: %w", err)
	}
	freed := make([]ticketInSection, len(rows))
	for i, row := range rows {
		freed[i] = ticketInSection{TicketID: row.TicketID, SectionID: row.SectionID}
	}
	return freed, nil
}

// freeHoldTickets makes the tickets among ids that the hold has available
// again (locked in ID order), and returns them. An empty ids frees nothing
// and runs no query. Call it with the hold locked.
func (r *Repository) freeHoldTickets(ctx context.Context, holdID int64, ids []int64) ([]ticketInSection, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := r.q.FreeHoldTickets(ctx, db.FreeHoldTicketsParams{HoldID: holdID, TicketIds: ids})
	if err != nil {
		return nil, fmt.Errorf("free hold tickets: %w", err)
	}
	freed := make([]ticketInSection, len(rows))
	for i, row := range rows {
		freed[i] = ticketInSection{TicketID: row.TicketID, SectionID: row.SectionID}
	}
	return freed, nil
}

// nextHoldExpiry returns how long until the earliest active hold is due
// (negative when one already is), by Postgres's clock: at its expiry, or,
// while its payment is in progress, once that session ended grace ago
// (step 5, build step 5); ok is false when no hold is active. The expiry
// worker sleeps that long.
func (r *Repository) nextHoldExpiry(ctx context.Context, grace time.Duration) (wait time.Duration, ok bool, err error) {
	ms, err := r.q.NextHoldExpiry(ctx, grace.Milliseconds())
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("next hold expiry: %w", err)
	}
	return time.Duration(ms) * time.Millisecond, true, nil
}

// holdState is one of the fan's holds, without its tickets.
type holdState struct {
	ID         int64
	EventID    int64
	Status     string
	ExpiresAt  time.Time
	Rush       bool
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
	return holdState{ID: row.HoldID, EventID: row.EventID, Status: row.HoldStatus, ExpiresAt: row.ExpiresAt, Rush: row.Rush, PastExpiry: row.PastExpiry}, true, nil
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
	return holdState{ID: row.HoldID, EventID: row.EventID, Status: row.HoldStatus, ExpiresAt: row.ExpiresAt, Rush: row.Rush, PastExpiry: row.PastExpiry}, true, nil
}

// eventInRushPeriod is rush's time rule: whether a sale window of the
// event opened less than period ago, by Postgres's clock.
func (r *Repository) eventInRushPeriod(ctx context.Context, eventID int64, period time.Duration) (bool, error) {
	in, err := r.q.EventInRushPeriod(ctx, db.EventInRushPeriodParams{EventID: eventID, PeriodMs: period.Milliseconds()})
	if err != nil {
		return false, fmt.Errorf("rush time rule: %w", err)
	}
	return in, nil
}

// holdTicketIDs returns the IDs of the hold's tickets, sorted.
func (r *Repository) holdTicketIDs(ctx context.Context, holdID int64) ([]int64, error) {
	tickets, err := r.holdTickets(ctx, holdID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(tickets))
	for i, t := range tickets {
		ids[i] = t.TicketID
	}
	return ids, nil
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
