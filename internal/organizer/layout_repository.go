package organizer

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// Postgres's error codes this file maps.
const (
	pgUniqueViolation     = "23505"
	pgForeignKeyViolation = "23503"
)

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func (r *Repository) venueExists(ctx context.Context, venueID int64) (bool, error) {
	ok, err := r.q.VenueExists(ctx, venueID)
	if err != nil {
		return false, fmt.Errorf("check venue: %w", err)
	}
	return ok, nil
}

func (r *Repository) listOrgVenueLayouts(ctx context.Context, orgID, venueID int64) ([]LayoutSummary, error) {
	rows, err := r.q.ListOrgVenueLayouts(ctx, db.ListOrgVenueLayoutsParams{OrgID: orgID, VenueID: venueID})
	if err != nil {
		return nil, fmt.Errorf("list layouts: %w", err)
	}
	out := make([]LayoutSummary, len(rows))
	for i, row := range rows {
		out[i] = LayoutSummary{ID: row.LayoutID, Name: row.LayoutName, ImagePath: row.ImagePath,
			SectionCount: row.SectionCount, SeatCount: row.SeatCount, InUse: row.InUse, Editable: row.Editable,
			CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC()}
	}
	return out, nil
}

func (r *Repository) orgLayoutExists(ctx context.Context, orgID, layoutID int64) (bool, error) {
	ok, err := r.q.OrgLayoutExists(ctx, db.OrgLayoutExistsParams{LayoutID: layoutID, OrgID: orgID})
	if err != nil {
		return false, fmt.Errorf("check layout: %w", err)
	}
	return ok, nil
}

// orgLayoutFields is a layout's own fields.
type orgLayoutFields struct {
	name, imagePath string
}

func (r *Repository) orgLayout(ctx context.Context, orgID, layoutID int64) (orgLayoutFields, error) {
	row, err := r.q.GetOrgLayout(ctx, db.GetOrgLayoutParams{LayoutID: layoutID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return orgLayoutFields{}, errNoRow
	}
	if err != nil {
		return orgLayoutFields{}, fmt.Errorf("get layout: %w", err)
	}
	return orgLayoutFields{name: row.LayoutName, imagePath: row.ImagePath}, nil
}

// insertLayout creates a layout; taken is true (nothing created) when the
// organization already has one with that name at the venue. It runs in a
// savepoint so the caller's transaction survives the refusal.
func (r *Repository) insertLayout(ctx context.Context, orgID, userID, venueID int64, name, imagePath string) (id int64, taken bool, err error) {
	err = r.inTx(ctx, func(tx *Repository) error {
		var err error
		id, err = tx.q.InsertLayout(ctx, db.InsertLayoutParams{OrgID: orgID, VenueID: venueID,
			LayoutName: name, ImagePath: imagePath, UserID: &userID})
		return err
	})
	if pgCode(err) == pgUniqueViolation {
		return 0, true, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("insert layout: %w", err)
	}
	return id, false, nil
}

// insertSeats creates a layout's sections in one statement, then all their
// seats in one COPY.
func (r *Repository) insertSeats(ctx context.Context, layoutID int64, plan []plannedSection) error {
	names := make([]string, len(plan))
	total := 0
	for i, s := range plan {
		names[i] = s.Name
		total += len(s.Seats)
	}
	rows, err := r.q.InsertSections(ctx, db.InsertSectionsParams{LayoutID: layoutID, Names: names})
	if err != nil {
		return fmt.Errorf("insert sections: %w", err)
	}
	ids := make(map[string]int64, len(rows))
	for _, row := range rows {
		ids[row.SectionName] = row.SectionID
	}
	seats := make([]db.InsertSeatsParams, 0, total)
	for _, s := range plan {
		id, ok := ids[s.Name]
		if !ok {
			return fmt.Errorf("insert sections: no ID returned for %q", s.Name)
		}
		for _, st := range s.Seats {
			seats = append(seats, db.InsertSeatsParams{SectionID: id, RowLabel: st.Row, SeatNumber: st.Number, SeatRating: st.Rating})
		}
	}
	n, err := r.q.InsertSeats(ctx, seats)
	if err != nil {
		return fmt.Errorf("insert seats: %w", err)
	}
	if int(n) != len(seats) {
		return fmt.Errorf("insert seats: %d of %d inserted", n, len(seats))
	}
	return nil
}

// lockOrgLayout locks one of the organization's layouts (FOR UPDATE); not
// theirs or missing → errLayoutNotFound.
func (r *Repository) lockOrgLayout(ctx context.Context, orgID, layoutID int64) error {
	_, err := r.q.LockOrgLayout(ctx, db.LockOrgLayoutParams{LayoutID: layoutID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errLayoutNotFound
	}
	if err != nil {
		return fmt.Errorf("lock layout: %w", err)
	}
	return nil
}

func (r *Repository) layoutHasTickets(ctx context.Context, layoutID int64) (bool, error) {
	has, err := r.q.LayoutHasTickets(ctx, layoutID)
	if err != nil {
		return false, fmt.Errorf("check layout tickets: %w", err)
	}
	return has, nil
}

func (r *Repository) layoutPublished(ctx context.Context, layoutID int64) (bool, error) {
	pub, err := r.q.LayoutPublished(ctx, layoutID)
	if err != nil {
		return false, fmt.Errorf("check layout published: %w", err)
	}
	return pub, nil
}

func (r *Repository) layoutInUse(ctx context.Context, layoutID int64) (bool, error) {
	used, err := r.q.LayoutInUse(ctx, layoutID)
	if err != nil {
		return false, fmt.Errorf("check layout events: %w", err)
	}
	return used, nil
}

// deleteLayoutSections deletes a layout's sections and seats and returns
// the sections' IDs. A ticket on one of the seats (tickets.seat_id is ON
// DELETE RESTRICT) refuses it → errLayoutHasTickets.
func (r *Repository) deleteLayoutSections(ctx context.Context, layoutID int64) ([]int64, error) {
	ids, err := r.q.DeleteLayoutSections(ctx, layoutID)
	if pgCode(err) == pgForeignKeyViolation {
		return nil, errLayoutHasTickets
	}
	if err != nil {
		return nil, fmt.Errorf("delete sections: %w", err)
	}
	return ids, nil
}

// deleteLayout deletes a layout with its sections and seats and returns the
// sections' IDs. An event on it (events' foreign key is ON DELETE
// RESTRICT) refuses it → errLayoutInUse; so does a ticket on a seat,
// which only an event on it can have.
func (r *Repository) deleteLayout(ctx context.Context, layoutID int64) ([]int64, error) {
	ids, err := r.q.DeleteLayoutSections(ctx, layoutID)
	if err == nil {
		err = r.q.DeleteLayout(ctx, layoutID)
	}
	if pgCode(err) == pgForeignKeyViolation {
		return nil, errLayoutInUse
	}
	if err != nil {
		return nil, fmt.Errorf("delete layout: %w", err)
	}
	return ids, nil
}

// updateLayout saves a layout's name and image; found is false when it
// isn't the organization's, taken true when the name is another of their
// layouts' at the venue. It runs in a savepoint (inside a transaction) so
// the refusal leaves that transaction usable.
func (r *Repository) updateLayout(ctx context.Context, orgID, userID, layoutID int64, name, imagePath string) (found, taken bool, err error) {
	err = r.inTx(ctx, func(tx *Repository) error {
		_, err := tx.q.UpdateLayout(ctx, db.UpdateLayoutParams{LayoutName: name, ImagePath: imagePath, UserID: &userID,
			LayoutID: layoutID, OrgID: orgID})
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, false, nil
	case pgCode(err) == pgUniqueViolation:
		return true, true, nil
	case err != nil:
		return false, false, fmt.Errorf("update layout: %w", err)
	}
	return true, false, nil
}

func (r *Repository) touchLayout(ctx context.Context, userID, layoutID int64) error {
	if err := r.q.TouchLayout(ctx, db.TouchLayoutParams{UserID: &userID, LayoutID: layoutID}); err != nil {
		return fmt.Errorf("touch layout: %w", err)
	}
	return nil
}
