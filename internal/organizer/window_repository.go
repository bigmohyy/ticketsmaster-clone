package organizer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// pgCheckViolation is Postgres's check_violation.
const pgCheckViolation = "23514"

// pgExclusionViolation is Postgres's exclusion_violation: here the presale
// code another release of the event uses (release_windows_presale_code_one_release).
const pgExclusionViolation = "23P01"

// windowEvent is an event read under its FOR SHARE lock for a window
// change.
type windowEvent struct {
	status string
	endsAt time.Time
}

// lockOrgEventForWindow locks one of the organization's events FOR SHARE
// and reads its status and end; not theirs or missing → missing.
func (r *Repository) lockOrgEventForWindow(ctx context.Context, orgID, eventID int64, missing error) (windowEvent, error) {
	row, err := r.q.LockOrgEventForWindow(ctx, db.LockOrgEventForWindowParams{EventID: eventID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return windowEvent{}, missing
	}
	if err != nil {
		return windowEvent{}, fmt.Errorf("lock event: %w", err)
	}
	return windowEvent{status: row.EventStatus, endsAt: row.EndsAt}, nil
}

// lockReleaseForWindows locks a release of the event FOR NO KEY UPDATE;
// gone → missing.
func (r *Repository) lockReleaseForWindows(ctx context.Context, eventID, releaseID int64, missing error) error {
	_, err := r.q.LockReleaseForWindows(ctx, db.LockReleaseForWindowsParams{ReleaseID: releaseID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return missing
	}
	if err != nil {
		return fmt.Errorf("lock release: %w", err)
	}
	return nil
}

func (r *Repository) countReleaseWindows(ctx context.Context, releaseID int64) (int, error) {
	n, err := r.q.CountReleaseWindows(ctx, releaseID)
	if err != nil {
		return 0, fmt.Errorf("count windows: %w", err)
	}
	return int(n), nil
}

// windowFields is a new window, checked: a nil startsAt opens it now
// (Postgres's clock).
type windowFields struct {
	startsAt    *time.Time
	endsAt      time.Time
	presaleCode *string
}

// insertWindow adds a window to a release and returns it; a code another
// release of the event uses → errPresaleCodeTaken.
func (r *Repository) insertWindow(ctx context.Context, userID, eventID, releaseID int64, w windowFields) (ReleaseWindow, error) {
	row, err := r.q.InsertWindow(ctx, db.InsertWindowParams{
		ReleaseID: releaseID, EventID: eventID, StartsAt: w.startsAt, EndsAt: w.endsAt,
		PresaleCode: w.presaleCode, UserID: &userID,
	})
	if pgCode(err) == pgExclusionViolation {
		return ReleaseWindow{}, errPresaleCodeTaken
	}
	if pgCode(err) == pgCheckViolation {
		// ends_at > starts_at (release_windows_check). With only ends_at
		// sent, the window opens at the insert's time, and Postgres's clock
		// has passed the end the service checked against its own (a long
		// wait for the locks): the end is in the past.
		if w.startsAt == nil {
			return ReleaseWindow{}, apperr.InvalidFields(map[string]string{"ends_at": "must be in the future"})
		}
		return ReleaseWindow{}, apperr.InvalidFields(map[string]string{"ends_at": "must be after starts_at"})
	}
	if err != nil {
		return ReleaseWindow{}, fmt.Errorf("insert window: %w", err)
	}
	return ReleaseWindow{ID: row.WindowID, StartsAt: row.StartsAt.UTC(), EndsAt: row.EndsAt.UTC(),
		Presale: row.PresaleCode != nil, PresaleCode: row.PresaleCode}, nil
}

// orgWindow returns the release and event of one of the organization's
// windows, unlocked; missing → errWindowNotFound.
func (r *Repository) orgWindow(ctx context.Context, orgID, windowID int64) (releaseID, eventID int64, err error) {
	row, err := r.q.OrgWindow(ctx, db.OrgWindowParams{WindowID: windowID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, errWindowNotFound
	}
	if err != nil {
		return 0, 0, fmt.Errorf("find window: %w", err)
	}
	return row.ReleaseID, row.EventID, nil
}

// deleteWindow deletes a window of the release; already gone (deleted
// meanwhile, or with its release) → errWindowNotFound.
func (r *Repository) deleteWindow(ctx context.Context, releaseID, windowID int64) error {
	n, err := r.q.DeleteWindow(ctx, db.DeleteWindowParams{WindowID: windowID, ReleaseID: releaseID})
	if err != nil {
		return fmt.Errorf("delete window: %w", err)
	}
	if n == 0 {
		return errWindowNotFound
	}
	return nil
}

// releaseSections returns the sections of a release's tickets.
func (r *Repository) releaseSections(ctx context.Context, releaseID int64) ([]int64, error) {
	ids, err := r.q.ReleaseSectionIDs(ctx, releaseID)
	if err != nil {
		return nil, fmt.Errorf("list release sections: %w", err)
	}
	return ids, nil
}

// windowsEndingAfter returns the first 100 of the event's windows ending
// after endsAt, and how many there are (W3).
func (r *Repository) windowsEndingAfter(ctx context.Context, eventID int64, endsAt time.Time) ([]int64, int, error) {
	rows, err := r.q.WindowsEndingAfter(ctx, db.WindowsEndingAfterParams{EventID: eventID, EndsAt: endsAt})
	if err != nil {
		return nil, 0, fmt.Errorf("list windows ending after: %w", err)
	}
	if len(rows) == 0 {
		return nil, 0, nil
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.WindowID
	}
	return ids, int(rows[0].Total), nil
}
