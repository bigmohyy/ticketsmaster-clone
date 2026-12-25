package organizer

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// pgDeadlock is Postgres's deadlock_detected: the transaction was rolled
// back, and running it again is safe.
const pgDeadlock = "40P01"

// releaseEvent is an event read under its FOR SHARE lock.
type releaseEvent struct {
	status      string
	layoutID    int64
	ticketLimit int // a release's per_fan_limit is at most this (6.8 L2)
}

// lockOrgEventShare locks one of the organization's events FOR SHARE and
// reads what release writes check; not theirs or missing → missing.
func (r *Repository) lockOrgEventShare(ctx context.Context, orgID, eventID int64, missing error) (releaseEvent, error) {
	row, err := r.q.LockOrgEventShare(ctx, db.LockOrgEventShareParams{EventID: eventID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return releaseEvent{}, missing
	}
	if err != nil {
		return releaseEvent{}, fmt.Errorf("lock event: %w", err)
	}
	return releaseEvent{status: row.EventStatus, layoutID: row.LayoutID, ticketLimit: int(row.TicketLimit)}, nil
}

// lockOrgEventForReleaseCreate locks one of the organization's events FOR
// NO KEY UPDATE, so two release creates run one after the other; not
// theirs or missing → errEventNotFound.
func (r *Repository) lockOrgEventForReleaseCreate(ctx context.Context, orgID, eventID int64) (releaseEvent, error) {
	row, err := r.q.LockOrgEventForReleaseCreate(ctx, db.LockOrgEventForReleaseCreateParams{EventID: eventID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return releaseEvent{}, errEventNotFound
	}
	if err != nil {
		return releaseEvent{}, fmt.Errorf("lock event: %w", err)
	}
	return releaseEvent{status: row.EventStatus, layoutID: row.LayoutID, ticketLimit: int(row.TicketLimit)}, nil
}

func (r *Repository) orgEventExists(ctx context.Context, orgID, eventID int64) (bool, error) {
	ok, err := r.q.OrgEventExists(ctx, db.OrgEventExistsParams{EventID: eventID, OrgID: orgID})
	if err != nil {
		return false, fmt.Errorf("check event: %w", err)
	}
	return ok, nil
}

// orgReleaseEvent returns the event of one of the organization's releases,
// unlocked; not theirs or missing → errReleaseNotFound.
func (r *Repository) orgReleaseEvent(ctx context.Context, orgID, releaseID int64) (int64, error) {
	eventID, err := r.q.OrgReleaseEvent(ctx, db.OrgReleaseEventParams{ReleaseID: releaseID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errReleaseNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("find release: %w", err)
	}
	return eventID, nil
}

// lockLayoutShare locks the event's layout FOR SHARE. The event's own lock
// keeps its layout_id, and a layout in use can't be deleted, so it is
// there.
func (r *Repository) lockLayoutShare(ctx context.Context, layoutID int64) error {
	if _, err := r.q.LockLayoutShare(ctx, layoutID); err != nil {
		return fmt.Errorf("lock layout: %w", err)
	}
	return nil
}

// lockReleaseShare locks a release of the event FOR SHARE; gone (deleted
// while this waited) → errReleaseNotFound.
func (r *Repository) lockReleaseShare(ctx context.Context, eventID, releaseID int64) error {
	_, err := r.q.LockReleaseShare(ctx, db.LockReleaseShareParams{ReleaseID: releaseID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errReleaseNotFound
	}
	if err != nil {
		return fmt.Errorf("lock release: %w", err)
	}
	return nil
}

// releaseFields is a release's own, changeable fields.
type releaseFields struct {
	name, releaseType string
	priceCents        int64
	perFanLimit       int // 0: none (NULL)
}

// limitParam is perFanLimit as the column takes it: 0 → NULL.
func (f releaseFields) limitParam() *int32 {
	if f.perFanLimit == 0 {
		return nil
	}
	return new(int32(f.perFanLimit))
}

// limitValue is a per_fan_limit column's value as releaseFields keeps it.
func limitValue(v *int32) int {
	if v == nil {
		return 0
	}
	return int(*v)
}

// lockReleaseUpdate locks a release of the event FOR UPDATE and reads it;
// gone → errReleaseNotFound.
func (r *Repository) lockReleaseUpdate(ctx context.Context, eventID, releaseID int64) (releaseFields, error) {
	row, err := r.q.LockReleaseUpdate(ctx, db.LockReleaseUpdateParams{ReleaseID: releaseID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return releaseFields{}, errReleaseNotFound
	}
	if err != nil {
		return releaseFields{}, fmt.Errorf("lock release: %w", err)
	}
	return releaseFields{name: row.ReleaseName, releaseType: row.ReleaseType, priceCents: row.PriceCents,
		perFanLimit: limitValue(row.PerFanLimit)}, nil
}

func (r *Repository) countEventReleases(ctx context.Context, eventID int64) (int, error) {
	n, err := r.q.CountEventReleases(ctx, eventID)
	if err != nil {
		return 0, fmt.Errorf("count releases: %w", err)
	}
	return int(n), nil
}

// insertRelease adds a release; a name the event already has (compared
// lower-cased and trimmed) → errReleaseNameTaken.
func (r *Repository) insertRelease(ctx context.Context, eventID, userID int64, f releaseFields) (int64, error) {
	id, err := r.q.InsertRelease(ctx, db.InsertReleaseParams{EventID: eventID, ReleaseName: f.name,
		ReleaseType: f.releaseType, PriceCents: f.priceCents, PerFanLimit: f.limitParam(), UserID: &userID})
	if pgCode(err) == pgUniqueViolation {
		return 0, errReleaseNameTaken
	}
	if err != nil {
		return 0, fmt.Errorf("insert release: %w", err)
	}
	return id, nil
}

// updateRelease writes a release's fields; a name taken → errReleaseNameTaken.
func (r *Repository) updateRelease(ctx context.Context, userID, releaseID int64, f releaseFields) error {
	err := r.q.UpdateRelease(ctx, db.UpdateReleaseParams{ReleaseName: f.name, ReleaseType: f.releaseType,
		PriceCents: f.priceCents, PerFanLimit: f.limitParam(), UserID: &userID, ReleaseID: releaseID})
	if pgCode(err) == pgUniqueViolation {
		return errReleaseNameTaken
	}
	if err != nil {
		return fmt.Errorf("update release: %w", err)
	}
	return nil
}

// orgReleases returns releases in the organizer's shape: the event's
// (eventID set) or one (releaseID set), always of the organization.
// Presale codes are left out unless showCodes (R9).
func (r *Repository) orgReleases(ctx context.Context, orgID int64, eventID, releaseID *int64, showCodes bool) ([]Release, error) {
	rows, err := r.q.ListOrgReleases(ctx, db.ListOrgReleasesParams{OrgID: orgID, EventID: eventID, ReleaseID: releaseID})
	if err != nil {
		return nil, fmt.Errorf("list releases: %w", err)
	}
	releases := make([]Release, 0, len(rows))
	if len(rows) == 0 {
		return releases, nil
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.ReleaseID
	}
	windows, err := r.q.ListReleasesWindows(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list release windows: %w", err)
	}
	byRelease := make(map[int64][]ReleaseWindow, len(rows))
	for _, w := range windows {
		rw := ReleaseWindow{ID: w.WindowID, StartsAt: w.StartsAt.UTC(), EndsAt: w.EndsAt.UTC(), Presale: w.PresaleCode != nil}
		if showCodes {
			rw.PresaleCode = w.PresaleCode
		}
		byRelease[w.ReleaseID] = append(byRelease[w.ReleaseID], rw)
	}
	for _, row := range rows {
		list := byRelease[row.ReleaseID]
		if list == nil {
			list = []ReleaseWindow{} // sent as [], not null
		}
		releases = append(releases, Release{
			ID: row.ReleaseID, EventID: row.EventID, Name: row.ReleaseName, Type: row.ReleaseType,
			PriceCents: row.PriceCents, Currency: releaseCurrency, PerFanLimit: intPtr(row.PerFanLimit),
			Tickets: ReleaseTickets{Available: row.Available, Held: row.Held, Sold: row.Sold},
			Windows: list, CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
		})
	}
	return releases, nil
}

// orgRelease returns one of the organization's releases; missing →
// errReleaseNotFound.
func (r *Repository) orgRelease(ctx context.Context, orgID, releaseID int64, showCodes bool) (Release, error) {
	list, err := r.orgReleases(ctx, orgID, nil, &releaseID, showCodes)
	if err != nil {
		return Release{}, err
	}
	if len(list) == 0 {
		return Release{}, errReleaseNotFound
	}
	return list[0], nil
}

// lockedTicket is a ticket read under its lock.
type lockedTicket struct {
	id, seatID, releaseID int64
	status                string
}

// lockReleaseTickets locks every ticket of the release, by ticket ID.
func (r *Repository) lockReleaseTickets(ctx context.Context, releaseID int64) ([]lockedTicket, error) {
	rows, err := r.q.LockReleaseTickets(ctx, releaseID)
	if err != nil {
		return nil, fmt.Errorf("lock release tickets: %w", err)
	}
	out := make([]lockedTicket, len(rows))
	for i, row := range rows {
		out[i] = lockedTicket{id: row.TicketID, releaseID: releaseID, status: row.TicketStatus}
	}
	return out, nil
}

// deleteRelease deletes the release's available tickets, then the release
// (its windows by cascade), and returns the deleted tickets' sections. A
// ticket left in it (held or sold: the caller refuses those first, under
// their locks) or any other reference refuses it → errReleaseHasSales,
// never a 500.
func (r *Repository) deleteRelease(ctx context.Context, releaseID int64) ([]int64, error) {
	sections, err := r.q.DeleteAvailableReleaseTickets(ctx, releaseID)
	if err == nil {
		err = r.q.DeleteRelease(ctx, releaseID)
	}
	if pgCode(err) == pgForeignKeyViolation {
		return nil, errReleaseHasSales
	}
	if err != nil {
		return nil, fmt.Errorf("delete release: %w", err)
	}
	return sections, nil
}

// assignmentCount is CountAssignmentSeats' answer.
type assignmentCount struct {
	inLayout, total int
}

func (r *Repository) countAssignmentSeats(ctx context.Context, layoutID int64, a Assignment) (assignmentCount, error) {
	row, err := r.q.CountAssignmentSeats(ctx, db.CountAssignmentSeatsParams{LayoutID: layoutID,
		SeatIds: nonNil(a.SeatIDs), SectionIds: nonNil(a.SectionIDs)})
	if err != nil {
		return assignmentCount{}, fmt.Errorf("count assignment seats: %w", err)
	}
	return assignmentCount{inLayout: int(row.InLayout), total: int(row.Total)}, nil
}

func (r *Repository) countLayoutSections(ctx context.Context, layoutID int64, sectionIDs []int64) (int, error) {
	n, err := r.q.CountLayoutSections(ctx, db.CountLayoutSectionsParams{LayoutID: layoutID, SectionIds: sectionIDs})
	if err != nil {
		return 0, fmt.Errorf("count layout sections: %w", err)
	}
	return int(n), nil
}

// assignmentSeats returns the layout's seats the assignment names, by seat
// ID, with each seat's section.
func (r *Repository) assignmentSeats(ctx context.Context, layoutID int64, a Assignment) ([]int64, map[int64]int64, error) {
	rows, err := r.q.ListAssignmentSeats(ctx, db.ListAssignmentSeatsParams{LayoutID: layoutID,
		SeatIds: nonNil(a.SeatIDs), SectionIds: nonNil(a.SectionIDs)})
	if err != nil {
		return nil, nil, fmt.Errorf("list assignment seats: %w", err)
	}
	seats := make([]int64, len(rows))
	sectionOf := make(map[int64]int64, len(rows))
	for i, row := range rows {
		seats[i] = row.SeatID
		sectionOf[row.SeatID] = row.SectionID
	}
	return seats, sectionOf, nil
}

// lockSeatTickets locks the event's tickets of seatIDs, by ticket ID.
func (r *Repository) lockSeatTickets(ctx context.Context, eventID int64, seatIDs []int64) ([]lockedTicket, error) {
	rows, err := r.q.LockSeatTickets(ctx, db.LockSeatTicketsParams{EventID: eventID, SeatIds: seatIDs})
	if err != nil {
		return nil, fmt.Errorf("lock seat tickets: %w", err)
	}
	out := make([]lockedTicket, len(rows))
	for i, row := range rows {
		out[i] = lockedTicket{id: row.TicketID, seatID: row.SeatID, releaseID: row.ReleaseID, status: row.TicketStatus}
	}
	return out, nil
}

// insertSeatTickets creates the release's tickets for seatIDs (sorted),
// in seat ID order, and returns how many it created: fewer than asked
// means another assignment created some meanwhile.
func (r *Repository) insertSeatTickets(ctx context.Context, eventID, releaseID int64, seatIDs []int64) (int, error) {
	if len(seatIDs) == 0 {
		return 0, nil
	}
	created, err := r.q.InsertSeatTickets(ctx, db.InsertSeatTicketsParams{EventID: eventID, ReleaseID: releaseID, SeatIds: seatIDs})
	if err != nil {
		return 0, fmt.Errorf("insert tickets: %w", err)
	}
	return len(created), nil
}

// moveTickets moves locked, available tickets to the release and returns
// how many moved.
func (r *Repository) moveTickets(ctx context.Context, releaseID int64, ticketIDs []int64) (int, error) {
	if len(ticketIDs) == 0 {
		return 0, nil
	}
	n, err := r.q.MoveTickets(ctx, db.MoveTicketsParams{ReleaseID: releaseID, TicketIds: ticketIDs})
	if err != nil {
		return 0, fmt.Errorf("move tickets: %w", err)
	}
	return int(n), nil
}

// nonNil is ids, or an empty slice for nil: a nil slice is sent as NULL,
// and "= ANY (NULL)" matches nothing but reads as unknown.
func nonNil(ids []int64) []int64 {
	if ids == nil {
		return []int64{}
	}
	return ids
}

// intPtr is a nullable int column as an *int (nil stays nil).
func intPtr(v *int32) *int {
	if v == nil {
		return nil
	}
	return new(int(*v))
}

// releasesAboveTicketLimit lists the event's releases whose per_fan_limit
// is above ticketLimit, by ID (6.8 F2).
func (r *Repository) releasesAboveTicketLimit(ctx context.Context, eventID int64, ticketLimit int) ([]int64, error) {
	ids, err := r.q.ReleasesAboveTicketLimit(ctx, db.ReleasesAboveTicketLimitParams{EventID: eventID, TicketLimit: int32(ticketLimit)})
	if err != nil {
		return nil, fmt.Errorf("list releases above the ticket limit: %w", err)
	}
	return ids, nil
}
