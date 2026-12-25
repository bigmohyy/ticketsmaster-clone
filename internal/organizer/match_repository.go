package organizer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// matchEvent is an event read under its FOR NO KEY UPDATE lock for a match
// change, with Postgres's clock read once the lock is held.
type matchEvent struct {
	status           string
	subcategoryID    int64
	startsAt, endsAt time.Time
	now              time.Time
}

// lockOrgEventForMatch locks one of the organization's events FOR NO KEY
// UPDATE and reads what the match checks need; not theirs or missing →
// missing. The clock is read by a statement of its own after the lock
// (statement_timestamp()): the lock statement's now() is the
// transaction's start, before any wait for the lock.
func (r *Repository) lockOrgEventForMatch(ctx context.Context, orgID, eventID int64, missing error) (matchEvent, error) {
	row, err := r.q.LockOrgEventForMatch(ctx, db.LockOrgEventForMatchParams{EventID: eventID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return matchEvent{}, missing
	}
	if err != nil {
		return matchEvent{}, fmt.Errorf("lock event: %w", err)
	}
	now, err := r.statementTime(ctx)
	if err != nil {
		return matchEvent{}, err
	}
	return matchEvent{status: row.EventStatus, subcategoryID: row.SubcategoryID,
		startsAt: row.StartsAt, endsAt: row.EndsAt, now: now}, nil
}

// statementTime is Postgres's clock when this statement starts: read right
// after a lock, the time the lock was taken (StatementTime).
func (r *Repository) statementTime(ctx context.Context) (time.Time, error) {
	now, err := r.q.StatementTime(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("read the clock: %w", err)
	}
	return now, nil
}

// orgMatchEvent returns the event of one of the organization's matches,
// unlocked; missing → errMatchNotFound.
func (r *Repository) orgMatchEvent(ctx context.Context, orgID, matchID int64) (int64, error) {
	eventID, err := r.q.OrgMatchEvent(ctx, db.OrgMatchEventParams{MatchID: matchID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errMatchNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("find match: %w", err)
	}
	return eventID, nil
}

// matchFields is a match's own, changeable fields.
type matchFields struct {
	team1ID, team2ID int64
	startsAt, endsAt time.Time
}

// eventMatch reads a match of the event; gone → errMatchNotFound.
func (r *Repository) eventMatch(ctx context.Context, eventID, matchID int64) (matchFields, error) {
	row, err := r.q.GetEventMatch(ctx, db.GetEventMatchParams{MatchID: matchID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return matchFields{}, errMatchNotFound
	}
	if err != nil {
		return matchFields{}, fmt.Errorf("get match: %w", err)
	}
	return matchFields{team1ID: row.Team1ID, team2ID: row.Team2ID, startsAt: row.StartsAt, endsAt: row.EndsAt}, nil
}

// teamSubcategories reads the teams of ids FOR KEY SHARE and returns each
// one's subcategory; a team missing from the answer doesn't exist.
func (r *Repository) teamSubcategories(ctx context.Context, ids []int64) (map[int64]int64, error) {
	rows, err := r.q.LockTeams(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("read teams: %w", err)
	}
	out := make(map[int64]int64, len(rows))
	for _, row := range rows {
		out[row.TeamID] = row.SubcategoryID
	}
	return out, nil
}

func (r *Repository) countEventMatches(ctx context.Context, eventID int64) (int, error) {
	n, err := r.q.CountEventMatches(ctx, eventID)
	if err != nil {
		return 0, fmt.Errorf("count matches: %w", err)
	}
	return int(n), nil
}

// teamBusyMatches returns up to 100 of the event's matches, excludeID left
// out (0 = none), where one of the match's teams plays at an overlapping
// time (G3).
func (r *Repository) teamBusyMatches(ctx context.Context, eventID, excludeID int64, m matchFields) ([]int64, error) {
	ids, err := r.q.TeamBusyMatches(ctx, db.TeamBusyMatchesParams{
		EventID: eventID, ExcludeID: excludeID, TeamIds: []int64{m.team1ID, m.team2ID},
		StartsAt: m.startsAt, EndsAt: m.endsAt,
	})
	if err != nil {
		return nil, fmt.Errorf("list clashing matches: %w", err)
	}
	return ids, nil
}

func (r *Repository) insertMatch(ctx context.Context, userID, eventID int64, m matchFields) (int64, error) {
	id, err := r.q.InsertMatch(ctx, db.InsertMatchParams{
		EventID: eventID, Team1ID: m.team1ID, Team2ID: m.team2ID,
		StartsAt: m.startsAt, EndsAt: m.endsAt, UserID: &userID,
	})
	if err != nil {
		return 0, fmt.Errorf("insert match: %w", err)
	}
	return id, nil
}

func (r *Repository) updateMatch(ctx context.Context, userID, matchID int64, m matchFields) error {
	err := r.q.UpdateMatch(ctx, db.UpdateMatchParams{
		MatchID: matchID, Team1ID: m.team1ID, Team2ID: m.team2ID,
		StartsAt: m.startsAt, EndsAt: m.endsAt, UserID: &userID,
	})
	if err != nil {
		return fmt.Errorf("update match: %w", err)
	}
	return nil
}

// deleteMatch deletes a match of the event; already gone →
// errMatchNotFound.
func (r *Repository) deleteMatch(ctx context.Context, eventID, matchID int64) error {
	n, err := r.q.DeleteMatch(ctx, db.DeleteMatchParams{MatchID: matchID, EventID: eventID})
	if err != nil {
		return fmt.Errorf("delete match: %w", err)
	}
	if n == 0 {
		return errMatchNotFound
	}
	return nil
}

// eventsMatches returns the matches of the organization's events of ids,
// by event (G7).
func (r *Repository) eventsMatches(ctx context.Context, orgID int64, ids []int64) (map[int64][]EventMatch, error) {
	rows, err := r.q.ListEventsMatches(ctx, db.ListEventsMatchesParams{OrgID: orgID, EventIds: ids})
	if err != nil {
		return nil, fmt.Errorf("list event matches: %w", err)
	}
	out := make(map[int64][]EventMatch, len(ids))
	for _, row := range rows {
		out[row.EventID] = append(out[row.EventID], EventMatch{
			ID: row.MatchID, StartsAt: row.StartsAt.UTC(), EndsAt: row.EndsAt.UTC(),
			Team1: MatchTeam{ID: row.Team1ID, Name: row.Team1Name},
			Team2: MatchTeam{ID: row.Team2ID, Name: row.Team2Name},
		})
	}
	return out, nil
}

// orgEventMatch returns one match of one of the organization's events in
// the organizer's shape; missing → errMatchNotFound.
func (r *Repository) orgEventMatch(ctx context.Context, orgID, eventID, matchID int64) (EventMatch, error) {
	row, err := r.q.GetOrgEventMatch(ctx, db.GetOrgEventMatchParams{MatchID: matchID, EventID: eventID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return EventMatch{}, errMatchNotFound
	}
	if err != nil {
		return EventMatch{}, fmt.Errorf("get match: %w", err)
	}
	return EventMatch{
		ID: row.MatchID, StartsAt: row.StartsAt.UTC(), EndsAt: row.EndsAt.UTC(),
		Team1: MatchTeam{ID: row.Team1ID, Name: row.Team1Name},
		Team2: MatchTeam{ID: row.Team2ID, Name: row.Team2Name},
	}, nil
}

// shiftEventMatches moves every match of the event by shift (whole
// microseconds: both times are already truncated) and returns how many
// moved.
func (r *Repository) shiftEventMatches(ctx context.Context, userID, eventID int64, shift time.Duration) (int64, error) {
	n, err := r.q.ShiftEventMatches(ctx, db.ShiftEventMatchesParams{
		ShiftUs: shift.Microseconds(), UserID: &userID, EventID: eventID,
	})
	if err != nil {
		return 0, fmt.Errorf("shift matches: %w", err)
	}
	return n, nil
}

func (r *Repository) eventHasMatches(ctx context.Context, eventID int64) (bool, error) {
	has, err := r.q.EventHasMatches(ctx, eventID)
	if err != nil {
		return false, fmt.Errorf("check event matches: %w", err)
	}
	return has, nil
}

// listTeams is listArtists for teams, optionally of one subcategory (0 =
// any).
func (r *Repository) listTeams(ctx context.Context, q TeamQuery) ([]TeamItem, *nameCursor, error) {
	like, afterKey, afterID := nameParams(q.NameQuery)
	var subcategory *int64
	if q.SubcategoryID > 0 {
		subcategory = &q.SubcategoryID
	}
	rows, err := r.q.ListTeams(ctx, db.ListTeamsParams{Q: like, SubcategoryID: subcategory,
		AfterKey: afterKey, AfterID: afterID, RowLimit: int32(q.Limit + 1)})
	if err != nil {
		return nil, nil, fmt.Errorf("list teams: %w", err)
	}
	var next *nameCursor
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[len(rows)-1]
		next = &nameCursor{Key: last.SortKey, ID: last.TeamID}
	}
	out := make([]TeamItem, len(rows))
	for i, row := range rows {
		out[i] = TeamItem{ID: row.TeamID, Name: row.TeamName, SubcategoryID: row.SubcategoryID}
	}
	return out, next, nil
}

// insertTeam adds a team; a name its subcategory has, ignoring case and
// outer spaces → errNameTaken; an unknown subcategory or venue → errNoRow.
func (r *Repository) insertTeam(ctx context.Context, name string, subcategoryID, venueID int64) (int64, error) {
	id, err := r.q.InsertTeam(ctx, db.InsertTeamParams{TeamName: name, SubcategoryID: subcategoryID, VenueID: venueID})
	switch pgCode(err) {
	case pgUniqueViolation:
		return 0, errNameTaken
	case pgForeignKeyViolation:
		return 0, errNoRow
	}
	if err != nil {
		return 0, fmt.Errorf("insert team: %w", err)
	}
	return id, nil
}
