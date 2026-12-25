package organizer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// maxEventMatches is a safety limit, not a business rule (6.9 G8): it
// bounds the event's unpaged matches list and the team_busy check. Each
// league game is normally its own event; an event's matches are for one
// ticket covering several games.
const maxEventMatches = 500

// maxTeamNameLen bounds a team's name (cmd/orgadmin create-team).
const maxTeamNameLen = 200

// The matches endpoints' answers (6.9).
var (
	errMatchNotFound  = apperr.NotFound("match_not_found", "No match of your organization has that ID.")
	errTeamNotFound   = apperr.NotFound("team_not_found", "One or both of those teams don't exist.")
	errTooManyMatches = apperr.Conflict("too_many_matches",
		fmt.Sprintf("An event has at most %d matches. Each league game is normally its own event.", maxEventMatches))
	errMatchEventStarted = apperr.Conflict("event_already_started",
		"This event has started, so its matches can't change.")
	errEventHasMatches = apperr.Conflict("event_has_matches",
		"This event has matches of its subcategory's teams: remove the matches first.")
)

// errTeamBusy refuses a match whose team already plays another match of
// the event at an overlapping time (G3), naming those matches.
func errTeamBusy(ids []int64) error {
	return apperr.Conflict("team_busy",
		"A team of this match already plays another match of the event at that time.").
		WithDetails(map[string]any{"match_ids": ids})
}

// EventMatch is one match of an event, in the event page's shape (G7).
type EventMatch struct {
	ID       int64     `json:"match_id"`
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
	Team1    MatchTeam `json:"team1"`
	Team2    MatchTeam `json:"team2"`
}

// MatchTeam is one team of a match.
type MatchTeam struct {
	ID   int64  `json:"team_id"`
	Name string `json:"name"`
}

// MatchInput is a new match.
type MatchInput struct {
	Team1ID, Team2ID int64
	StartsAt, EndsAt time.Time
}

// MatchPatch is a change to a match; nil stays as it is.
type MatchPatch struct {
	Team1ID, Team2ID *int64
	StartsAt, EndsAt *time.Time
}

// matchSent says which fields a request named, so that a problem is
// reported on a field the client sent (AddMatch sends every field).
type matchSent struct{ team1, team2, startsAt, endsAt bool }

// allMatchFields is AddMatch's matchSent: every field is required.
var allMatchFields = matchSent{team1: true, team2: true, startsAt: true, endsAt: true}

// sentFields is a PATCH's matchSent.
func (p MatchPatch) sentFields() matchSent {
	return matchSent{team1: p.Team1ID != nil, team2: p.Team2ID != nil, startsAt: p.StartsAt != nil, endsAt: p.EndsAt != nil}
}

// checkMatchShape checks what needs no lock: the teams differ and the
// times are in order (times already to microseconds). A PATCH that sent
// only one side of a pair gets the problem on that side.
func checkMatchShape(m matchFields, sent matchSent) error {
	bad := problems{}
	if m.team1ID == m.team2ID {
		if sent.team1 && !sent.team2 {
			bad.add("team1_id", "must differ from team2_id")
		} else {
			bad.add("team2_id", "must differ from team1_id")
		}
	}
	if !m.endsAt.After(m.startsAt) {
		if sent.startsAt && !sent.endsAt {
			bad.add("starts_at", "must be before the match's end ("+m.endsAt.UTC().Format(time.RFC3339)+")")
		} else {
			bad.add("ends_at", "must be after starts_at")
		}
	}
	if len(bad) > 0 {
		return apperr.InvalidFields(bad)
	}
	return nil
}

// checkMatchStatus refuses a match change the event's status doesn't allow
// (G4): a published event that has started, by Postgres's clock. Cancelled
// is refused before, as for events.
func checkMatchStatus(ev matchEvent) error {
	if ev.status == eventStatusPublished && !ev.startsAt.After(ev.now) {
		return errMatchEventStarted
	}
	return nil
}

// checkMatchTimes checks a match's times against the event (D9) and the
// clock read after the event's lock: inside the event's times, starting in
// the future. A PATCH that sent only ends_at for a match whose start has
// passed (a draft or postponed event whose date passed) is asked for a new
// starts_at, as the event PATCH does.
func checkMatchTimes(ev matchEvent, m matchFields, sent matchSent) error {
	bad := problems{}
	within := "must be within the event's times (" + ev.startsAt.UTC().Format(time.RFC3339) +
		" to " + ev.endsAt.UTC().Format(time.RFC3339) + ")"
	switch {
	case m.startsAt.Before(ev.startsAt):
		bad.add("starts_at", within)
	case !m.startsAt.After(ev.now) && !sent.startsAt:
		bad.add("starts_at", "the match's start has passed: send a new starts_at with ends_at")
	case !m.startsAt.After(ev.now):
		bad.add("starts_at", "must be in the future")
	}
	if m.endsAt.After(ev.endsAt) {
		bad.add("ends_at", within)
	}
	if len(bad) > 0 {
		return apperr.InvalidFields(bad)
	}
	return nil
}

// checkMatchTeams reads the teams of ids (the ones that changed) and
// checks they exist and belong to the event's subcategory (G1). field maps
// a team ID to the body field naming it.
func checkMatchTeams(ctx context.Context, tx *Repository, ev matchEvent, field map[int64]string) error {
	if len(field) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(field))
	for id := range field {
		ids = append(ids, id)
	}
	subcats, err := tx.teamSubcategories(ctx, ids)
	if err != nil {
		return err
	}
	bad := problems{}
	for id, name := range field {
		sub, ok := subcats[id]
		if !ok {
			return errTeamNotFound
		}
		if sub != ev.subcategoryID {
			bad.add(name, "must be a team of the event's subcategory")
		}
	}
	if len(bad) > 0 {
		return apperr.InvalidFields(bad)
	}
	return nil
}

// checkTeamBusy refuses a match whose team plays another of the event's
// matches at an overlapping time (G3); excludeID is the match itself on
// PATCH.
func checkTeamBusy(ctx context.Context, tx *Repository, eventID, excludeID int64, m matchFields) error {
	ids, err := tx.teamBusyMatches(ctx, eventID, excludeID, m)
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		return errTeamBusy(ids)
	}
	return nil
}

// AddMatch adds a match to one of the organization's events (6.9), under
// the event's FOR NO KEY UPDATE lock (match changes of one event run one
// after the other; an event PATCH waits; fans' claims don't). The checks
// run in 6.9's order.
func (e *Events) AddMatch(ctx context.Context, orgID, userID, eventID int64, in MatchInput) (EventMatch, error) {
	m := matchFields{team1ID: in.Team1ID, team2ID: in.Team2ID,
		startsAt: toMicros(in.StartsAt), endsAt: toMicros(in.EndsAt)}
	if err := checkMatchShape(m, allMatchFields); err != nil {
		return EventMatch{}, err
	}
	var created EventMatch
	err := e.repo.inTx(ctx, func(tx *Repository) error {
		ev, err := tx.lockOrgEventForMatch(ctx, orgID, eventID, errEventNotFound)
		if err != nil {
			return err
		}
		e.hook(e.hooks.afterMatchLock)
		if ev.status == eventStatusCancel {
			return errEventCancelled
		}
		if err := checkMatchStatus(ev); err != nil {
			return err
		}
		if err := checkMatchTimes(ev, m, allMatchFields); err != nil {
			return err
		}
		if err := checkMatchTeams(ctx, tx, ev, map[int64]string{m.team1ID: "team1_id", m.team2ID: "team2_id"}); err != nil {
			return err
		}
		n, err := tx.countEventMatches(ctx, eventID)
		if err != nil {
			return err
		}
		if n >= maxEventMatches {
			return errTooManyMatches
		}
		if err := checkTeamBusy(ctx, tx, eventID, 0, m); err != nil {
			return err
		}
		id, err := tx.insertMatch(ctx, userID, eventID, m)
		if err != nil {
			return err
		}
		created, err = tx.orgEventMatch(ctx, orgID, eventID, id) // in the transaction, as events do
		return err
	})
	if err != nil {
		return EventMatch{}, err
	}
	return created, nil
}

// UpdateMatch changes one of the organization's matches (6.9): the fields
// merge with the match's; a value equal to the current one is no change,
// and nothing changed answers the match without a write. Times are checked
// only when they change, a team only when it changes, team_busy when
// either does.
func (e *Events) UpdateMatch(ctx context.Context, orgID, userID, matchID int64, p MatchPatch) (EventMatch, error) {
	eventID, err := e.repo.orgMatchEvent(ctx, orgID, matchID)
	if err != nil {
		return EventMatch{}, err
	}
	var updated EventMatch
	err = e.repo.inTx(ctx, func(tx *Repository) error {
		ev, err := tx.lockOrgEventForMatch(ctx, orgID, eventID, errMatchNotFound)
		if err != nil {
			return err
		}
		e.hook(e.hooks.afterMatchLock)
		if ev.status == eventStatusCancel {
			return errEventCancelled
		}
		cur, err := tx.eventMatch(ctx, eventID, matchID)
		if err != nil {
			return err
		}
		next := cur
		if p.Team1ID != nil {
			next.team1ID = *p.Team1ID
		}
		if p.Team2ID != nil {
			next.team2ID = *p.Team2ID
		}
		if p.StartsAt != nil {
			next.startsAt = toMicros(*p.StartsAt)
		}
		if p.EndsAt != nil {
			next.endsAt = toMicros(*p.EndsAt)
		}
		timesChanged := !next.startsAt.Equal(cur.startsAt) || !next.endsAt.Equal(cur.endsAt)
		changedTeams := map[int64]string{}
		if next.team1ID != cur.team1ID {
			changedTeams[next.team1ID] = "team1_id"
		}
		if next.team2ID != cur.team2ID {
			changedTeams[next.team2ID] = "team2_id"
		}
		if timesChanged || len(changedTeams) > 0 {
			sent := p.sentFields()
			if err := checkMatchShape(next, sent); err != nil {
				return err
			}
			if err := checkMatchStatus(ev); err != nil {
				return err
			}
			if timesChanged {
				if err := checkMatchTimes(ev, next, sent); err != nil {
					return err
				}
			}
			if err := checkMatchTeams(ctx, tx, ev, changedTeams); err != nil {
				return err
			}
			if err := checkTeamBusy(ctx, tx, eventID, matchID, next); err != nil {
				return err
			}
			if err := tx.updateMatch(ctx, userID, matchID, next); err != nil {
				return err
			}
		}
		updated, err = tx.orgEventMatch(ctx, orgID, eventID, matchID)
		return err
	})
	if err != nil {
		return EventMatch{}, err
	}
	return updated, nil
}

// DeleteMatch deletes one of the organization's matches (6.9), under the
// event's lock: a cancelled event or a published one that has started
// keeps its matches (G4).
func (e *Events) DeleteMatch(ctx context.Context, orgID, matchID int64) error {
	eventID, err := e.repo.orgMatchEvent(ctx, orgID, matchID)
	if err != nil {
		return err
	}
	return e.repo.inTx(ctx, func(tx *Repository) error {
		ev, err := tx.lockOrgEventForMatch(ctx, orgID, eventID, errMatchNotFound)
		if err != nil {
			return err
		}
		e.hook(e.hooks.afterMatchLock)
		if ev.status == eventStatusCancel {
			return errEventCancelled
		}
		if err := checkMatchStatus(ev); err != nil {
			return err
		}
		return tx.deleteMatch(ctx, eventID, matchID)
	})
}

// CreateTeam adds a team (cmd/orgadmin create-team, 6.9 G6): its name
// trimmed, 1 to 200 characters without control characters, unique in its
// subcategory; the subcategory and the home venue must exist.
func CreateTeam(ctx context.Context, repo *Repository, name string, subcategoryID, venueID int64) (int64, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "" || utf8.RuneCountInString(name) > maxTeamNameLen:
		return 0, fmt.Errorf("the team's name must be 1 to %d characters", maxTeamNameLen)
	case !utf8.ValidString(name) || hasControl(name):
		return 0, errors.New("the team's name must be valid UTF-8 without control characters")
	case subcategoryID <= 0 || venueID <= 0:
		return 0, errors.New("the subcategory and venue IDs must be positive")
	}
	id, err := repo.insertTeam(ctx, name, subcategoryID, venueID)
	switch {
	case errors.Is(err, errNameTaken):
		return 0, fmt.Errorf("subcategory %d already has a team named %q", subcategoryID, name)
	case errors.Is(err, errNoRow):
		return 0, fmt.Errorf("no subcategory %d or no venue %d", subcategoryID, venueID)
	}
	return id, err
}
